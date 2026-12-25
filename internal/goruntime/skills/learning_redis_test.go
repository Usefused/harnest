//go:build harnest_Redis || harnest_redis

// Runs the shared expectations on a real Redis server.
package skills

import (
	"context"
	"os"
	"strconv"
	"testing"
)

// TestRedisHoldsLearnedSkills needs TEST_REDIS_URL, the address of a server for testing.
func TestRedisHoldsLearnedSkills(t *testing.T) {
	dsn := os.Getenv("TEST_REDIS_URL")
	// Most machines have no server to test against.
	if dsn == "" {
		t.Skip("TEST_REDIS_URL is not set")
	}
	checkLearningDatabase(t, func() LearningPersistence {
		db, err := NewRedisLearningPersistence(context.Background(), dsn)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}, func(db LearningPersistence, owner LearningOwner, id string, withheld bool) {
		client := db.(*RedisLearningPersistence).client
		if err := client.HSet(context.Background(), redisOwnerKey(owner), redisFlagPrefix+id, strconv.FormatBool(withheld)).Err(); err != nil {
			t.Fatal(err)
		}
	})
}
