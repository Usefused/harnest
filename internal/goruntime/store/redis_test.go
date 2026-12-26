//go:build harnest_Redis || harnest_redis

// Package store tests opt-in Redis SessionStore key formatting, cluster hash tags, TTL, and ownership reassignment.
package store

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// Compile-time check that RedisStore implements contract.SessionStore when Redis is linked.
var _ contract.SessionStore = (*RedisStore)(nil)

// TestRedisHelpersAndClusterHashTag verifies Redis key namespacing, JSON round-tripping, hash tags, and TTL calculation.
func TestRedisHelpersAndClusterHashTag(t *testing.T) {
	rc := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6379"})
	rs := NewRedisStoreWithClient(rc, "fused:")
	defer rs.Close()

	if rs.sessionKey("s1") != "fused:session:s1" || rs.journalKey("s1") != "fused:journal:s1" || rs.indexKey("u1") != "fused:sessions:user:u1" {
		t.Fatalf("unexpected redis keys")
	}
	raw, err := encodeSessionJSON(&contract.SessionRecord{ID: "s1", UserID: "u1"})
	if err != nil {
		t.Fatalf("encodeSessionJSON: %v", err)
	}
	dec, err := decodeSessionJSON(raw)
	if err != nil || dec.ID != "s1" || dec.State == nil {
		t.Fatalf("decodeSessionJSON: %+v err=%v", dec, err)
	}
	assertRedisClusterTagAndTTL(t, rc)
}

// assertRedisClusterTagAndTTL verifies cluster slot hash tags and remaining TTL calculation bounds.
func assertRedisClusterTagAndTTL(t *testing.T, rc *redis.Client) {
	t.Helper()
	rs := NewRedisStoreWithClient(rc, "fused").WithClusterHashTag("tenant-a")
	if !strings.Contains(rs.sessionKey("s1"), "{tenant-a}") || !strings.Contains(rs.expiryKey(), "{tenant-a}") || !strings.Contains(rs.leaseKey("s1"), "{tenant-a}") {
		t.Fatalf("expected cluster hash tag in redis keys: %s %s %s", rs.sessionKey("s1"), rs.expiryKey(), rs.leaseKey("s1"))
	}
	if ClusterHashTag("abc") != "{abc}" || ClusterHashTag("") != "" {
		t.Fatalf("unexpected ClusterHashTag outputs")
	}
	now := time.Now().UTC()
	future := now.Add(5 * time.Second)
	past := now.Add(-1 * time.Second)
	if computeRedisTTL(&contract.SessionRecord{}, now) != 0 {
		t.Fatalf("expected zero TTL when ExpiresAt is nil")
	}
	if got := computeRedisTTL(&contract.SessionRecord{ExpiresAt: &future}, now); got < 4*time.Second {
		t.Fatalf("expected positive remaining TTL, got %v", got)
	}
	if got := computeRedisTTL(&contract.SessionRecord{ExpiresAt: &past}, now); got != time.Millisecond {
		t.Fatalf("expected past TTL clamped to 1ms, got %v", got)
	}
}

// TestRedisStoreOwnershipReassignment uses a minimal in-memory RESP mock server to verify index cleanup on owner change.
func TestRedisStoreOwnershipReassignment(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go serveMiniRedis(ln)

	rc := redis.NewClient(&redis.Options{Addr: ln.Addr().String(), Protocol: 2})
	rs := NewRedisStoreWithClient(rc, "test")
	defer rs.Close()
	assertSessionRevisions(t, rs, rs)
	ctx := context.Background()

	if err := rs.PutSession(ctx, &contract.SessionRecord{ID: "s1", UserID: "alice", State: map[string]any{}}); err != nil {
		t.Fatalf("PutSession alice: %v", err)
	}
	if err := rs.PutSession(ctx, &contract.SessionRecord{ID: "s1", UserID: "bob", State: map[string]any{}}); err != nil {
		t.Fatalf("PutSession bob: %v", err)
	}
	aliceList, err := rs.ListSessions(ctx, "alice")
	if err != nil || len(aliceList) != 0 {
		t.Fatalf("expected alice sessions empty after reassignment, got %+v err=%v", aliceList, err)
	}
	bobList, err := rs.ListSessions(ctx, "bob")
	if err != nil || len(bobList) != 1 || bobList[0].ID != "s1" {
		t.Fatalf("expected bob to own s1, got %+v err=%v", bobList, err)
	}
}

// serveMiniRedis implements just enough RESP2 commands (GET, SET, SADD, SREM, SMEMBERS, MULTI/EXEC) for RedisStore unit tests.
func serveMiniRedis(ln net.Listener) {
	var mu sync.Mutex
	kv := make(map[string]string)
	sets := make(map[string]map[string]struct{})
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go handleMiniRedisConn(conn, &mu, kv, sets)
	}
}

// handleMiniRedisConn processes RESP2 command arrays on one TCP connection.
func handleMiniRedisConn(conn net.Conn, mu *sync.Mutex, kv map[string]string, sets map[string]map[string]struct{}) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	inMulti := false
	var queued [][]string
	for {
		args, err := readRESPArray(r)
		if err != nil || len(args) == 0 {
			return
		}
		cmd := strings.ToUpper(args[0])
		if cmd == "MULTI" {
			inMulti = true
			queued = nil
			_, _ = fmt.Fprint(conn, "+OK\r\n")
			continue
		}
		if cmd == "EXEC" {
			inMulti = false
			_, _ = fmt.Fprintf(conn, "*%d\r\n", len(queued))
			for _, q := range queued {
				writeMiniRedisReply(conn, q, mu, kv, sets)
			}
			queued = nil
			continue
		}
		if inMulti {
			queued = append(queued, args)
			_, _ = fmt.Fprint(conn, "+QUEUED\r\n")
			continue
		}
		writeMiniRedisReply(conn, args, mu, kv, sets)
	}
}

// writeMiniRedisReply executes one simplified RESP2 command and writes its wire reply.
func writeMiniRedisReply(conn net.Conn, args []string, mu *sync.Mutex, kv map[string]string, sets map[string]map[string]struct{}) {
	mu.Lock()
	defer mu.Unlock()
	switch strings.ToUpper(args[0]) {
	// Remove the stored value before the stale writer retries.
	case "DEL":
		delete(kv, args[1])
		_, _ = fmt.Fprint(conn, ":1\r\n")
	case "HELLO", "CLIENT":
		_, _ = fmt.Fprint(conn, "-ERR unsupported\r\n")
	case "PING":
		_, _ = fmt.Fprint(conn, "+PONG\r\n")
	case "SET":
		kv[args[1]] = args[2]
		_, _ = fmt.Fprint(conn, "+OK\r\n")
	case "GET":
		writeMiniRedisGet(conn, kv, args[1])
	case "SADD":
		addMiniRedisSetMember(sets, args[1], args[2])
		_, _ = fmt.Fprint(conn, ":1\r\n")
	case "SREM":
		delete(sets[args[1]], args[2])
		_, _ = fmt.Fprint(conn, ":1\r\n")
	case "ZADD", "ZREM":
		_, _ = fmt.Fprint(conn, ":1\r\n")
	case "SMEMBERS":
		writeMiniRedisMembers(conn, sets[args[1]])
	default:
		_, _ = fmt.Fprint(conn, "+OK\r\n")
	}
}

// writeMiniRedisGet emits a RESP2 bulk string or null reply for GET.
func writeMiniRedisGet(conn net.Conn, kv map[string]string, key string) {
	v, ok := kv[key]
	if !ok {
		_, _ = fmt.Fprint(conn, "$-1\r\n")
		return
	}
	_, _ = fmt.Fprintf(conn, "$%d\r\n%s\r\n", len(v), v)
}

// addMiniRedisSetMember inserts member into the in-memory mock Redis set.
func addMiniRedisSetMember(sets map[string]map[string]struct{}, key, member string) {
	if sets[key] == nil {
		sets[key] = make(map[string]struct{})
	}
	sets[key][member] = struct{}{}
}

// writeMiniRedisMembers emits a RESP2 array of set members.
func writeMiniRedisMembers(conn net.Conn, members map[string]struct{}) {
	_, _ = fmt.Fprintf(conn, "*%d\r\n", len(members))
	for m := range members {
		_, _ = fmt.Fprintf(conn, "$%d\r\n%s\r\n", len(m), m)
	}
}

// readRESPArray parses a single RESP2 array of bulk strings.
func readRESPArray(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("expected array")
	}
	var count int
	_, _ = fmt.Sscanf(line[1:], "%d", &count)
	out := make([]string, 0, count)
	for i := 0; i < count; i++ {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		var n int
		_, _ = fmt.Sscanf(strings.TrimSpace(hdr[1:]), "%d", &n)
		buf := make([]byte, n+2)
		if _, err := readFull(r, buf); err != nil {
			return nil, err
		}
		out = append(out, string(buf[:n]))
	}
	return out, nil
}

// readFull reads exactly len(buf) bytes from r.
func readFull(r *bufio.Reader, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := r.Read(buf[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}
