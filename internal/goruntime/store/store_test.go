// Package store implements contract.SessionStore backends for memory, PostgreSQL, and Redis.
package store

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/redis/go-redis/v9"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// Compile-time interface assertions for all store implementations.
var (
	_ contract.SessionStore = (*MemoryStore)(nil)
	_ contract.SessionStore = (*SQLiteStore)(nil)
	_ contract.SessionStore = (*PostgresStore)(nil)
	_ contract.SessionStore = (*RedisStore)(nil)
	_ contract.MemoryStore  = (*MemoryKVStore)(nil)
	_ contract.MemoryStore  = (*SQLiteMemoryKVStore)(nil)
)

// TestMemoryStoreCRUDJournalAndConcurrency verifies session CRUD, journal ops, isolation, and concurrency.
func TestMemoryStoreCRUDJournalAndConcurrency(t *testing.T) {
	ctx := context.Background()
	ms := NewMemoryStore()

	rec := &contract.SessionRecord{
		ID:       "s1",
		UserID:   "u1",
		Messages: []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "hi"}}}},
		State:    map[string]any{"k": "v"},
	}
	if err := ms.PutSession(ctx, rec); err != nil {
		t.Fatalf("PutSession: %v", err)
	}
	// Mutating caller map must not affect stored state.
	rec.State["k"] = "mutated"

	got, err := ms.GetSession(ctx, "s1")
	if err != nil || got == nil || got.State["k"] != "v" {
		t.Fatalf("unexpected GetSession result: %+v err=%v", got, err)
	}
	assertMemoryStoreListAndJournal(t, ctx, ms)
	assertMemoryStoreConcurrency(t, ctx, ms)
}

// assertMemoryStoreListAndJournal checks user filtering, journal persistence, and delete cleanup.
func assertMemoryStoreListAndJournal(t *testing.T, ctx context.Context, ms *MemoryStore) {
	t.Helper()
	_ = ms.PutSession(ctx, &contract.SessionRecord{ID: "s2", UserID: "u2", State: map[string]any{}})
	list, err := ms.ListSessions(ctx, "u1")
	if err != nil || len(list) != 1 || list[0].ID != "s1" {
		t.Fatalf("unexpected ListSessions: %+v err=%v", list, err)
	}
	if err := ms.PutJournal(ctx, "s1", "tool:1", map[string]any{"ok": true}); err != nil {
		t.Fatalf("PutJournal: %v", err)
	}
	val, ok, err := ms.GetJournal(ctx, "s1", "tool:1")
	if err != nil || !ok || val.(map[string]any)["ok"] != true {
		t.Fatalf("unexpected GetJournal: %v ok=%v err=%v", val, ok, err)
	}
	if err := ms.DeleteSession(ctx, "s1"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, ok, _ := ms.GetJournal(ctx, "s1", "tool:1"); ok {
		t.Fatalf("expected journal cleared on DeleteSession")
	}
}

// assertMemoryStoreConcurrency exercises parallel reads and writes under -race.
func assertMemoryStoreConcurrency(t *testing.T, ctx context.Context, ms *MemoryStore) {
	t.Helper()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_ = ms.PutSession(ctx, &contract.SessionRecord{ID: "c1", State: map[string]any{"n": idx}})
			_, _ = ms.GetSession(ctx, "c1")
			_ = ms.PutJournal(ctx, "c1", "k", idx)
			_, _, _ = ms.GetJournal(ctx, "c1", "k")
		}(i)
	}
	wg.Wait()
}

// TestPostgresBuildersAndOptionalLive verifies parameterized SQL builders and optionally tests a live Postgres instance.
func TestPostgresBuildersAndOptionalLive(t *testing.T) {
	q, err := buildPostgresQueries("app_")
	if err != nil {
		t.Fatalf("buildPostgresQueries: %v", err)
	}
	if !strings.Contains(q.getSession, "WHERE id = $1") || !strings.Contains(q.createSQL, "app_sessions") {
		t.Fatalf("unexpected postgres queries: %+v", q)
	}
	if _, err := buildPostgresQueries("bad;drop"); err == nil {
		t.Fatalf("expected invalid prefix rejection")
	}
	cols := &contract.SessionRecord{ID: "s", State: map[string]any{"a": 1}}
	msgs, st, cp, err := encodeSessionColumns(cols)
	if err != nil || string(msgs) != "[]" || string(st) != `{"a":1}` || cp != nil {
		t.Fatalf("unexpected encoded columns: %s %s %v err=%v", msgs, st, cp, err)
	}

	if dsn := os.Getenv("TEST_POSTGRES_URL"); dsn != "" {
		runLivePostgresRoundTrip(t, dsn)
	}
}

// runLivePostgresRoundTrip executes real SQL CRUD against TEST_POSTGRES_URL when provided.
func runLivePostgresRoundTrip(t *testing.T, dsn string) {
	t.Helper()
	ctx := context.Background()
	ps, err := NewPostgresStore(ctx, PostgresConfig{DSN: dsn, CreateSchema: true})
	if err != nil {
		t.Fatalf("NewPostgresStore live: %v", err)
	}
	defer ps.Close()
	_ = ps.PutSession(ctx, &contract.SessionRecord{ID: "pg-test-1", UserID: "u1", State: map[string]any{"ok": true}})
	got, err := ps.GetSession(ctx, "pg-test-1")
	if err != nil || got == nil || got.State["ok"] != true {
		t.Fatalf("live Postgres GetSession failed: %+v err=%v", got, err)
	}
	_ = ps.DeleteSession(ctx, "pg-test-1")
}

// TestRedisHelpersAndFactoryFallback verifies Redis key/JSON helpers, client construction, and factory MemoryStore fallback.
func TestRedisHelpersAndFactoryFallback(t *testing.T) {
	rc := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6379"})
	rs := NewRedisStoreWithClient(rc, "fused:")
	defer rs.Close()

	assertRedisKeysAndJSON(t, rs)
	assertFactoryFallbacks(t)
}

// assertRedisKeysAndJSON checks Redis key namespacing and JSON round-tripping.
func assertRedisKeysAndJSON(t *testing.T, rs *RedisStore) {
	t.Helper()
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
}

// assertFactoryFallbacks verifies NewSessionStore defaults nil to MemoryStore and fails closed on invalid backends.
func assertFactoryFallbacks(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	s1, err := NewSessionStore(ctx, nil)
	if err != nil {
		t.Fatalf("NewSessionStore nil: %v", err)
	}
	if _, ok := s1.(*MemoryStore); !ok {
		t.Fatalf("expected MemoryStore for nil spec")
	}
	assertFactoryRejects(t, ctx, "postgres", "UNSET_POSTGRES_DSN")
	assertFactoryRejects(t, ctx, "redis", "UNSET_REDIS_DSN")
	if _, err := NewSessionStore(ctx, &agentir.StorageBackendSpec{Kind: "cassandra"}); err == nil {
		t.Fatalf("expected explicit error for unknown storage kind")
	}
	if _, err := NewSessionStore(ctx, &agentir.StorageBackendSpec{Kind: "postgres"}); err == nil {
		t.Fatalf("expected explicit error when postgres omits urlEnv")
	}
}

// assertFactoryRejects ensures remote storage backends fail closed when their DSN env var is empty.
func assertFactoryRejects(t *testing.T, ctx context.Context, kind, envName string) {
	t.Helper()
	t.Setenv(envName, "")
	if _, err := NewSessionStore(ctx, &agentir.StorageBackendSpec{Kind: kind, URLEnv: &envName}); err == nil {
		t.Fatalf("expected fail-closed error for %s with unset %s", kind, envName)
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
