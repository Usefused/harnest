// Package redis provides an opt-in Redis harnest.SessionStore backed by go-redis/v9.
package redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/usefused/harnest/sdk/go/harnest"
)

// Store implements harnest.SessionStore backed by Redis.
type Store struct {
	client *goredis.Client
	prefix string
}

// Compile-time check ensuring Store satisfies harnest.SessionStore.
var _ harnest.SessionStore = (*Store)(nil)

// New parses a Redis URL/DSN and constructs a Store with optional key prefix.
func New(dsn, prefix string) (*Store, error) {
	opts, err := goredis.ParseURL(strings.TrimSpace(dsn))
	if err != nil {
		return nil, fmt.Errorf("parse redis url: %w", err)
	}
	return NewWithClient(goredis.NewClient(opts), prefix), nil
}

// NewWithClient wraps an existing go-redis Client with consistent key namespacing.
func NewWithClient(client *goredis.Client, prefix string) *Store {
	p := strings.TrimSuffix(strings.TrimSpace(prefix), ":")
	if p == "" {
		p = "harnest"
	}
	return &Store{client: client, prefix: p}
}

// Close closes the underlying Redis client.
func (s *Store) Close() error {
	if s.client == nil {
		return nil
	}
	return s.client.Close()
}

func (s *Store) sessionKey(id string) string { return s.prefix + ":session:" + id }
func (s *Store) journalKey(id string) string { return s.prefix + ":journal:" + id }
func (s *Store) indexKey(uid string) string  { return s.prefix + ":sessions:user:" + uid }

// GetSession retrieves a session record from Redis, returning (nil, nil) on cache miss.
func (s *Store) GetSession(ctx context.Context, sessionID string) (*harnest.SessionRecord, error) {
	raw, err := s.client.Get(ctx, s.sessionKey(sessionID)).Bytes()
	if errors.Is(err, goredis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rec harnest.SessionRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

// PutSession writes a session record, optional TTL, and user index membership to Redis.
func (s *Store) PutSession(ctx context.Context, rec *harnest.SessionRecord) error {
	if rec == nil || strings.TrimSpace(rec.ID) == "" {
		return fmt.Errorf("session record requires non-empty id")
	}
	cp := *rec
	if cp.UpdatedAt.IsZero() {
		cp.UpdatedAt = time.Now().UTC()
	}
	raw, err := json.Marshal(&cp)
	if err != nil {
		return err
	}
	var ttl time.Duration
	if cp.ExpiresAt != nil {
		ttl = time.Until(*cp.ExpiresAt)
		if ttl <= 0 {
			ttl = time.Millisecond
		}
	}
	if err := s.client.Set(ctx, s.sessionKey(cp.ID), raw, ttl).Err(); err != nil {
		return err
	}
	if cp.UserID != "" {
		if err := s.client.SAdd(ctx, s.indexKey(cp.UserID), cp.ID).Err(); err != nil {
			return err
		}
	}
	return nil
}

// DeleteSession deletes the session payload, journal hash, and user index membership.
func (s *Store) DeleteSession(ctx context.Context, sessionID string) error {
	existing, _ := s.GetSession(ctx, sessionID)
	if existing != nil && existing.UserID != "" {
		_ = s.client.SRem(ctx, s.indexKey(existing.UserID), sessionID).Err()
	}
	return s.client.Del(ctx, s.sessionKey(sessionID), s.journalKey(sessionID)).Err()
}

// ListSessions returns all active sessions indexed under userID.
func (s *Store) ListSessions(ctx context.Context, userID string) ([]*harnest.SessionRecord, error) {
	ids, err := s.client.SMembers(ctx, s.indexKey(userID)).Result()
	if err != nil {
		return nil, err
	}
	out := make([]*harnest.SessionRecord, 0, len(ids))
	for _, id := range ids {
		rec, err := s.GetSession(ctx, id)
		if err != nil {
			return nil, err
		}
		if rec != nil {
			out = append(out, rec)
		}
	}
	return out, nil
}

// GetJournal reads a single JSON-encoded journal entry from the session hash.
func (s *Store) GetJournal(ctx context.Context, sessionID string, key string) (any, bool, error) {
	raw, err := s.client.HGet(ctx, s.journalKey(sessionID), key).Bytes()
	if errors.Is(err, goredis.Nil) {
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

// PutJournal writes a JSON-encoded durable journal entry to the session hash.
func (s *Store) PutJournal(ctx context.Context, sessionID string, key string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return s.client.HSet(ctx, s.journalKey(sessionID), key, raw).Err()
}
