//go:build harnest_Redis || harnest_redis

// Runs the shared store checks on a real Redis server.
package durability

import (
	"os"
	"testing"
)

// redisTestStore opens a store with keys of its own. It needs TEST_REDIS_URL, the address of a server for testing.
func redisTestStore(t *testing.T) *RedisDurabilityStore {
	t.Helper()
	dsn := os.Getenv("TEST_REDIS_URL")
	// Most machines have no server to test against.
	if dsn == "" {
		t.Skip("TEST_REDIS_URL is not set")
	}
	records, err := NewRedisDurabilityStore(dsn, "test-"+randomToken(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = records.Close() })
	return records
}

// TestRedisDurabilityRecordStore runs the shared tier-three conformance suite against Redis.
func TestRedisDurabilityRecordStore(t *testing.T) {
	runControlledRecordStoreSuite(t, func(t *testing.T) ControlledDurabilityStore { return redisTestStore(t) })
}

// TestRedisKeepsParallelCheckpoints runs the checks for parallel writers against Redis.
func TestRedisKeepsParallelCheckpoints(t *testing.T) {
	for name, check := range map[string]func(*testing.T, *RecordCheckpoints){
		"writes": checkParallelWrites, "checkpoints": checkParallelCheckpoints, "end": checkOneEnding,
	} {
		t.Run(name, func(t *testing.T) { check(t, newRaceRun(t, redisTestStore(t))) })
	}
}
