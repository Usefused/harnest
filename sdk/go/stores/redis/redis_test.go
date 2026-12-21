// Package redis tests URL validation and key formatting for the opt-in Redis SDK store.
package redis

import (
	"testing"

	goredis "github.com/redis/go-redis/v9"
)

// TestNewAndKeyFormatting verifies Redis URL parsing and key namespacing behavior.
func TestNewAndKeyFormatting(t *testing.T) {
	if _, err := New("://bad-url", "fused"); err == nil {
		t.Fatalf("expected invalid redis url error")
	}
	s := NewWithClient(goredis.NewClient(&goredis.Options{Addr: "127.0.0.1:6379"}), "fused:")
	defer s.Close()
	if s.sessionKey("s1") != "fused:session:s1" || s.journalKey("s1") != "fused:journal:s1" || s.indexKey("u1") != "fused:sessions:user:u1" {
		t.Fatalf("unexpected keys: %s %s %s", s.sessionKey("s1"), s.journalKey("s1"), s.indexKey("u1"))
	}
}
