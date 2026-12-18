// Package store implements contract.SessionStore backends for memory, PostgreSQL, and Redis.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/redis/go-redis/v9"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// RedisStore implements contract.SessionStore backed by go-redis/v9 with namespaced JSON keys.
type RedisStore struct {
	client *redis.Client
	prefix string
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
	return fmt.Sprintf("%s:session:%s", s.prefix, sessionID)
}

// journalKey builds the Redis hash key storing durable journal entries for a session.
func (s *RedisStore) journalKey(sessionID string) string {
	return fmt.Sprintf("%s:journal:%s", s.prefix, sessionID)
}

// indexKey builds the Redis set key tracking active session IDs for listing.
func (s *RedisStore) indexKey(userID string) string {
	// Maintain a dedicated per-user index alongside the global index for O(1) user scoping.
	if userID == "" {
		return fmt.Sprintf("%s:sessions:all", s.prefix)
	}
	return fmt.Sprintf("%s:sessions:user:%s", s.prefix, userID)
}

// GetSession retrieves and decodes a SessionRecord from Redis.
func (s *RedisStore) GetSession(ctx context.Context, sessionID string) (*contract.SessionRecord, error) {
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
	return decodeSessionJSON(raw)
}

// PutSession encodes and stores a SessionRecord in Redis and updates listing indexes on ownership changes.
func (s *RedisStore) PutSession(ctx context.Context, rec *contract.SessionRecord) error {
	if rec == nil || rec.ID == "" {
		return fmt.Errorf("session record and id must be non-empty")
	}
	existing, err := s.GetSession(ctx, rec.ID)
	if err != nil {
		return err
	}
	raw, err := encodeSessionJSON(rec)
	if err != nil {
		return err
	}
	pipe := s.client.TxPipeline()
	pipe.Set(ctx, s.sessionKey(rec.ID), raw, 0)
	pipe.SAdd(ctx, s.indexKey(""), rec.ID)
	// Remove session ID from the previous owner's index when UserID changes.
	if existing != nil && existing.UserID != "" && existing.UserID != rec.UserID {
		pipe.SRem(ctx, s.indexKey(existing.UserID), rec.ID)
	}
	// Index by UserID when present so ListSessions(userID) avoids full keyspace scans.
	if rec.UserID != "" {
		pipe.SAdd(ctx, s.indexKey(rec.UserID), rec.ID)
	}
	_, err = pipe.Exec(ctx)
	return err
}

// DeleteSession removes the session record, its journal hash, and its index memberships.
func (s *RedisStore) DeleteSession(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return fmt.Errorf("session_id must be non-empty")
	}
	existing, _ := s.GetSession(ctx, sessionID)
	pipe := s.client.TxPipeline()
	pipe.Del(ctx, s.sessionKey(sessionID), s.journalKey(sessionID))
	pipe.SRem(ctx, s.indexKey(""), sessionID)
	// Remove from user index when previous owner is known.
	if existing != nil && existing.UserID != "" {
		pipe.SRem(ctx, s.indexKey(existing.UserID), sessionID)
	}
	_, err := pipe.Exec(ctx)
	return err
}

// ListSessions fetches sorted SessionRecords for userID (or all sessions if userID is empty).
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
	if sessionID == "" || key == "" {
		return fmt.Errorf("session_id and journal key must be non-empty")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode journal value: %w", err)
	}
	return s.client.HSet(ctx, s.journalKey(sessionID), key, raw).Err()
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
