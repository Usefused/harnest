//go:build !harnest_slim || harnest_Redis

// Package store implements contract.SessionStore backends for memory, PostgreSQL, and Redis.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// Lua scripts keep Redis CAS and lease transitions atomic across replicas.
var (
	// redisCASScript compares the stored payload against expected (empty string means must not exist) before setting.
	redisCASScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if ARGV[1] == '' then
	if cur ~= false then return 0 end
else
	if cur ~= ARGV[1] then return 0 end
end
local ttlMs = tonumber(ARGV[3])
if ttlMs and ttlMs > 0 then
	redis.call('SET', KEYS[1], ARGV[2], 'PX', ttlMs)
else
	redis.call('SET', KEYS[1], ARGV[2])
end
return 1
`)

	// redisRenewLeaseScript extends TTL only when the lease key is currently held by owner.
	redisRenewLeaseScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
	return redis.call('PEXPIRE', KEYS[1], tonumber(ARGV[2]))
end
return 0
`)

	// redisReleaseLeaseScript deletes the lease key only when currently held by owner.
	redisReleaseLeaseScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
	return redis.call('DEL', KEYS[1])
end
return 0
`)
)

// RedisStore implements contract.SessionStore backed by go-redis/v9 with TTL, expiry ZSET, leases, Lua CAS, and cluster hash-tag support.
type RedisStore struct {
	client  *redis.Client
	prefix  string
	hashTag string
}

// NewRedisStore parses a Redis URL/DSN and creates a RedisStore without requiring immediate traffic.
func NewRedisStore(dsn string, prefix string) (*RedisStore, error) {
	// Reject blank DSN before attempting option parsing.
	if strings.TrimSpace(dsn) == "" {
		return nil, fmt.Errorf("redis DSN must be non-empty")
	}
	opts, err := redis.ParseURL(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse redis URL: %w", err)
	}
	return NewRedisStoreWithClient(redis.NewClient(opts), prefix), nil
}

// NewRedisStoreWithClient wraps an existing redis.Client with consistent key namespacing.
func NewRedisStoreWithClient(client *redis.Client, prefix string) *RedisStore {
	// Default namespace prefix keeps keys isolated in shared Redis instances.
	if prefix == "" {
		prefix = "harnest"
	}
	prefix = strings.TrimRight(prefix, ":")
	return &RedisStore{
		client: client,
		prefix: prefix,
	}
}

// WithClusterHashTag configures a Redis Cluster {hash-tag} slot so multi-key pipelines and Lua scripts stay colocated.
func (s *RedisStore) WithClusterHashTag(tag string) *RedisStore {
	s.hashTag = strings.Trim(strings.TrimSpace(tag), "{}")
	return s
}

// slotPrefix returns the namespace prefix, embedding {hashTag} when cluster slot colocation is enabled.
func (s *RedisStore) slotPrefix() string {
	// Embed braces only when an explicit cluster hash tag is configured.
	if s.hashTag != "" {
		return fmt.Sprintf("%s:{%s}", s.prefix, s.hashTag)
	}
	return s.prefix
}

// ClusterHashTag wraps keySegment in Redis Cluster hash-tag braces so related keys share one hash slot.
func ClusterHashTag(keySegment string) string {
	trimmed := strings.Trim(strings.TrimSpace(keySegment), "{}")
	// Avoid emitting empty braces when no segment is provided.
	if trimmed == "" {
		return ""
	}
	return "{" + trimmed + "}"
}

// Close closes the underlying Redis client connection pool.
func (s *RedisStore) Close() error {
	// Allow safe Close calls on nil receivers.
	if s == nil || s.client == nil {
		return nil
	}
	return s.client.Close()
}

// sessionKey builds the Redis key storing a serialized SessionRecord.
func (s *RedisStore) sessionKey(sessionID string) string {
	return fmt.Sprintf("%s:session:%s", s.slotPrefix(), sessionID)
}

// journalKey builds the Redis hash key storing durable journal entries for a session.
func (s *RedisStore) journalKey(sessionID string) string {
	return fmt.Sprintf("%s:journal:%s", s.slotPrefix(), sessionID)
}

// leaseKey builds the Redis string key storing an exclusive session ownership lease.
func (s *RedisStore) leaseKey(sessionID string) string {
	return fmt.Sprintf("%s:lease:%s", s.slotPrefix(), sessionID)
}

// expiryKey builds the Redis ZSET key indexing session IDs by UTC expiry Unix milliseconds.
func (s *RedisStore) expiryKey() string {
	return fmt.Sprintf("%s:sessions:expiry", s.slotPrefix())
}

// indexKey builds the Redis set key tracking active session IDs for listing.
func (s *RedisStore) indexKey(userID string) string {
	// Maintain a dedicated per-user index alongside the global index for O(1) user scoping.
	if userID == "" {
		return fmt.Sprintf("%s:sessions:all", s.slotPrefix())
	}
	return fmt.Sprintf("%s:sessions:user:%s", s.slotPrefix(), userID)
}

// GetSession retrieves and decodes a non-expired SessionRecord from Redis.
func (s *RedisStore) GetSession(ctx context.Context, sessionID string) (*contract.SessionRecord, error) {
	// Reject blank session IDs consistently across store backends.
	if sessionID == "" {
		return nil, fmt.Errorf("session_id must be non-empty")
	}
	raw, err := s.client.Get(ctx, s.sessionKey(sessionID)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rec, err := decodeSessionJSON(raw)
	if err != nil {
		return nil, err
	}
	// Guard against logical expiry even before Redis active expiration removes the key.
	if isSessionExpired(rec, time.Now().UTC()) {
		_ = s.DeleteSession(ctx, sessionID)
		return nil, nil
	}
	return rec, nil
}

// PutSession encodes and stores a SessionRecord in Redis with real TTL, expiry ZSET tracking, and index updates.
func (s *RedisStore) PutSession(ctx context.Context, rec *contract.SessionRecord) error {
	// Validate record identity before performing Redis writes.
	if rec == nil || rec.ID == "" {
		return fmt.Errorf("session record and id must be non-empty")
	}
	existing, err := s.GetSession(ctx, rec.ID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	var prevCreated time.Time
	// Preserve original CreatedAt when updating an active session.
	if existing != nil {
		prevCreated = existing.CreatedAt
	}
	prepared := prepareSessionForSave(rec, prevCreated, now)
	raw, err := encodeSessionJSON(prepared)
	if err != nil {
		return err
	}
	ttl := computeRedisTTL(prepared, now)
	pipe := s.client.TxPipeline()
	pipe.Set(ctx, s.sessionKey(prepared.ID), raw, ttl)
	pipe.SAdd(ctx, s.indexKey(""), prepared.ID)
	s.queueExpiryUpdate(ctx, pipe, prepared)
	// Remove session ID from the previous owner's index when UserID changes.
	if existing != nil && existing.UserID != "" && existing.UserID != prepared.UserID {
		pipe.SRem(ctx, s.indexKey(existing.UserID), prepared.ID)
	}
	// Index by UserID when present so ListSessions(userID) avoids full keyspace scans.
	if prepared.UserID != "" {
		pipe.SAdd(ctx, s.indexKey(prepared.UserID), prepared.ID)
	}
	_, err = pipe.Exec(ctx)
	return err
}

// CompareAndSwapSession atomically replaces a session payload only if it matches expected (nil expects absence).
func (s *RedisStore) CompareAndSwapSession(ctx context.Context, expected, next *contract.SessionRecord) (bool, error) {
	// Require a valid replacement record and ID.
	if next == nil || next.ID == "" {
		return false, fmt.Errorf("next session record and id must be non-empty")
	}
	now := time.Now().UTC()
	var expectedRaw string
	var prevCreated time.Time
	if expected != nil {
		raw, err := encodeSessionJSON(expected)
		if err != nil {
			return false, err
		}
		expectedRaw = string(raw)
		prevCreated = expected.CreatedAt
	}
	prepared := prepareSessionForSave(next, prevCreated, now)
	nextRaw, err := encodeSessionJSON(prepared)
	if err != nil {
		return false, err
	}
	ttlMs := computeRedisTTL(prepared, now).Milliseconds()
	res, err := redisCASScript.Run(ctx, s.client, []string{s.sessionKey(prepared.ID)}, expectedRaw, string(nextRaw), ttlMs).Int64()
	if err != nil {
		return false, err
	}
	return res == 1, nil
}

// AcquireLease attempts to claim an exclusive Redis lease for sessionID using SET NX PX.
func (s *RedisStore) AcquireLease(ctx context.Context, sessionID, owner string, ttl time.Duration) (bool, error) {
	// Require explicit lease parameters so locks cannot linger indefinitely.
	if sessionID == "" || owner == "" || ttl <= 0 {
		return false, fmt.Errorf("session_id, owner, and positive ttl are required")
	}
	return s.client.SetNX(ctx, s.leaseKey(sessionID), owner, ttl).Result()
}

// RenewLease extends an active Redis lease only when currently held by owner via Lua script.
func (s *RedisStore) RenewLease(ctx context.Context, sessionID, owner string, ttl time.Duration) (bool, error) {
	// Require explicit lease parameters before invoking Lua renewal.
	if sessionID == "" || owner == "" || ttl <= 0 {
		return false, fmt.Errorf("session_id, owner, and positive ttl are required")
	}
	res, err := redisRenewLeaseScript.Run(ctx, s.client, []string{s.leaseKey(sessionID)}, owner, ttl.Milliseconds()).Int64()
	if err != nil {
		return false, err
	}
	return res == 1, nil
}

// ReleaseLease releases a Redis lease only when currently held by owner via Lua script.
func (s *RedisStore) ReleaseLease(ctx context.Context, sessionID, owner string) (bool, error) {
	// Reject blank lease identifiers.
	if sessionID == "" || owner == "" {
		return false, fmt.Errorf("session_id and owner must be non-empty")
	}
	res, err := redisReleaseLeaseScript.Run(ctx, s.client, []string{s.leaseKey(sessionID)}, owner).Int64()
	if err != nil {
		return false, err
	}
	return res == 1, nil
}

// ReapExpired removes up to limit expired sessions recorded in the expiry ZSET.
func (s *RedisStore) ReapExpired(ctx context.Context, now time.Time, limit int64) (int, error) {
	// Default to current UTC time when caller passes zero value.
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if limit <= 0 {
		limit = 100
	}
	ids, err := s.client.ZRangeByScore(ctx, s.expiryKey(), &redis.ZRangeBy{
		Min:   "-inf",
		Max:   fmt.Sprintf("%d", now.UnixMilli()),
		Count: limit,
	}).Result()
	if err != nil {
		return 0, err
	}
	reaped := 0
	for _, id := range ids {
		if err := s.DeleteSession(ctx, id); err != nil {
			return reaped, err
		}
		reaped++
	}
	return reaped, nil
}

// DeleteSession removes the session record, its journal hash, its expiry ZSET member, and index memberships.
func (s *RedisStore) DeleteSession(ctx context.Context, sessionID string) error {
	// Reject blank session IDs.
	if sessionID == "" {
		return fmt.Errorf("session_id must be non-empty")
	}
	existing, _ := s.readRawSession(ctx, sessionID)
	pipe := s.client.TxPipeline()
	pipe.Del(ctx, s.sessionKey(sessionID), s.journalKey(sessionID))
	pipe.SRem(ctx, s.indexKey(""), sessionID)
	pipe.ZRem(ctx, s.expiryKey(), sessionID)
	// Remove from user index when previous owner is known.
	if existing != nil && existing.UserID != "" {
		pipe.SRem(ctx, s.indexKey(existing.UserID), sessionID)
	}
	_, err := pipe.Exec(ctx)
	return err
}

// ListSessions fetches sorted non-expired SessionRecords for userID (or all sessions if userID is empty).
func (s *RedisStore) ListSessions(ctx context.Context, userID string) ([]*contract.SessionRecord, error) {
	ids, err := s.client.SMembers(ctx, s.indexKey(userID)).Result()
	if err != nil {
		return nil, err
	}
	sort.Strings(ids)
	out := make([]*contract.SessionRecord, 0, len(ids))
	for _, id := range ids {
		rec, err := s.GetSession(ctx, id)
		if err != nil {
			return nil, err
		}
		// Skip stale index members or records whose current owner no longer matches userID.
		if rec != nil && (userID == "" || rec.UserID == userID) {
			out = append(out, rec)
		}
	}
	return out, nil
}

// GetJournal retrieves a JSON-encoded journal entry from the session's Redis hash.
func (s *RedisStore) GetJournal(ctx context.Context, sessionID string, key string) (any, bool, error) {
	// Reject empty keys before issuing HGET.
	if sessionID == "" || key == "" {
		return nil, false, fmt.Errorf("session_id and journal key must be non-empty")
	}
	raw, err := s.client.HGet(ctx, s.journalKey(sessionID), key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var val any
	if err := json.Unmarshal(raw, &val); err != nil {
		return nil, false, err
	}
	return val, true, nil
}

// PutJournal stores a JSON-encoded journal entry in the session's Redis hash.
func (s *RedisStore) PutJournal(ctx context.Context, sessionID string, key string, value any) error {
	// Reject empty identifiers so durable entries stay unambiguously scoped.
	if sessionID == "" || key == "" {
		return fmt.Errorf("session_id and journal key must be non-empty")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode journal value: %w", err)
	}
	return s.client.HSet(ctx, s.journalKey(sessionID), key, raw).Err()
}

// readRawSession reads and decodes a session record without triggering recursive delete cleanup.
func (s *RedisStore) readRawSession(ctx context.Context, sessionID string) (*contract.SessionRecord, error) {
	raw, err := s.client.Get(ctx, s.sessionKey(sessionID)).Bytes()
	if errors.Is(err, redis.Nil) || err != nil {
		return nil, err
	}
	return decodeSessionJSON(raw)
}

// queueExpiryUpdate updates or removes sessionID from the expiry ZSET inside a pipeline.
func (s *RedisStore) queueExpiryUpdate(ctx context.Context, pipe redis.Pipeliner, rec *contract.SessionRecord) {
	// Track expiring sessions in a sorted set scored by UTC Unix milliseconds for bounded reaping.
	if rec.ExpiresAt != nil {
		pipe.ZAdd(ctx, s.expiryKey(), redis.Z{
			Score:  float64(rec.ExpiresAt.UTC().UnixMilli()),
			Member: rec.ID,
		})
		return
	}
	pipe.ZRem(ctx, s.expiryKey(), rec.ID)
}

// computeRedisTTL returns a positive Redis key TTL derived from rec.ExpiresAt, or 0 when non-expiring.
func computeRedisTTL(rec *contract.SessionRecord, now time.Time) time.Duration {
	// Leave TTL unset (0) for sessions without an expiry deadline.
	if rec.ExpiresAt == nil {
		return 0
	}
	remaining := rec.ExpiresAt.Sub(now)
	// Clamp already-elapsed deadlines to 1ms so Redis expires the key immediately instead of persisting forever.
	if remaining <= 0 {
		return time.Millisecond
	}
	return remaining
}

// encodeSessionJSON serializes a SessionRecord with normalized empty state/messages.
func encodeSessionJSON(rec *contract.SessionRecord) ([]byte, error) {
	cp := *rec
	if cp.State == nil {
		cp.State = map[string]any{}
	}
	if cp.Messages == nil {
		cp.Messages = []contract.Message{}
	}
	return json.Marshal(&cp)
}

// decodeSessionJSON deserializes JSON bytes into a normalized SessionRecord.
func decodeSessionJSON(raw []byte) (*contract.SessionRecord, error) {
	var rec contract.SessionRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("decode session json: %w", err)
	}
	if rec.State == nil {
		rec.State = map[string]any{}
	}
	return &rec, nil
}

// init registers the session driver only when selected at link time.
func init() {
	remoteStores["redis"] = func(_ context.Context, dsn string) (contract.SessionStore, error) {
		return NewRedisStore(dsn, "harnest")
	}
}
