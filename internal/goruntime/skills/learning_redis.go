//go:build harnest_Redis || harnest_redis

// Connects learned skills to Redis: one hash for each agent or user, with a withheld:<id> field for every skill.
package skills

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/redis/go-redis/v9"
)

// Names inside the hash. Setting withheld:<id> to false releases a skill.
const (
	redisSkillsKey     = "harnest:learned_skills:"
	redisUserSkillsKey = "harnest:learned_user_skills:"
	redisFlagPrefix    = "withheld:"
)

// redisOwnerKey names an owner's hash. Escaped names contain no colon, so two owners never share a key.
func redisOwnerKey(owner LearningOwner) string {
	if owner.User == "" {
		return redisSkillsKey + owner.Agent
	}
	return redisUserSkillsKey + url.QueryEscape(owner.Agent) + ":" + url.QueryEscape(owner.User)
}

// redisKeyOwner reads the owner back from a key of redisOwnerKey.
func redisKeyOwner(key string) (LearningOwner, error) {
	if agent, shared := strings.CutPrefix(key, redisSkillsKey); shared {
		return LearningOwner{Agent: agent}, nil
	}
	agent, user, _ := strings.Cut(strings.TrimPrefix(key, redisUserSkillsKey), ":")
	agent, agentErr := url.QueryUnescape(agent)
	user, userErr := url.QueryUnescape(user)
	return LearningOwner{Agent: agent, User: user}, errors.Join(agentErr, userErr)
}

// saveSkillsScript writes the catalog only when its version is still the expected one.
// A flag changes only together with the skill's status, because a person may clear it at any moment.
var saveSkillsScript = redis.NewScript(`
local version = redis.call('HGET', KEYS[1], 'version') or ''
if version ~= ARGV[1] then return 0 end
redis.call('HSET', KEYS[1], 'catalog', ARGV[2])
redis.call('HINCRBY', KEYS[1], 'version', 1)
for i = 3, #ARGV, 4 do
	local id, skill, status, withheld = ARGV[i], ARGV[i+1], ARGV[i+2], ARGV[i+3]
	if redis.call('HGET', KEYS[1], 'status:' .. id) ~= status then
		redis.call('HSET', KEYS[1], 'withheld:' .. id, withheld)
	end
	redis.call('HSET', KEYS[1], 'status:' .. id, status, 'skill:' .. id, skill)
end
return 1
`)

func init() {
	RegisterLearningBackend("redis", NewRedisLearningPersistence)
}

// RedisLearningPersistence is a LearningPersistence on Redis.
type RedisLearningPersistence struct {
	client *redis.Client
}

// NewRedisLearningPersistence keeps learned skills in the Redis database at dsn.
func NewRedisLearningPersistence(_ context.Context, dsn string) (LearningPersistence, error) {
	opts, err := redis.ParseURL(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse redis URL: %w", err)
	}
	return &RedisLearningPersistence{client: redis.NewClient(opts)}, nil
}

// Close releases the connections.
func (r *RedisLearningPersistence) Close() error {
	return r.client.Close()
}

// Load reads an owner's catalog together with the current flag of every skill.
func (r *RedisLearningPersistence) Load(ctx context.Context, owner LearningOwner) (LearningRecord, bool, error) {
	fields, err := r.client.HGetAll(ctx, redisOwnerKey(owner)).Result()
	if err != nil || fields["version"] == "" {
		return LearningRecord{}, false, err
	}
	version, err := strconv.ParseInt(fields["version"], 10, 64)
	if err != nil {
		return LearningRecord{}, false, fmt.Errorf("read the learned skills of %q: %w", owner.Agent, err)
	}
	record := LearningRecord{Catalog: []byte(fields["catalog"]), Version: version, Withheld: map[string]bool{}}
	for name, value := range fields {
		id, isFlag := strings.CutPrefix(name, redisFlagPrefix)
		if !isFlag {
			continue
		}
		// A value that nobody can read as "no" keeps the skill away from the agent.
		withheld, err := strconv.ParseBool(value)
		record.Withheld[id] = withheld || err != nil
	}
	return record, true, nil
}

// Save writes the catalog and its skills unless another process changed the catalog in the meantime.
func (r *RedisLearningPersistence) Save(ctx context.Context, owner LearningOwner, change LearningChange) (bool, error) {
	expected := ""
	if !change.Create {
		expected = strconv.FormatInt(change.Version, 10)
	}
	args := []any{expected, string(change.Catalog)}
	for _, item := range change.Skills {
		raw, err := json.Marshal(map[string]string{"name": item.Name, "description": item.Description, "instructions": item.Instructions})
		if err != nil {
			return false, err
		}
		args = append(args, item.Version, string(raw), item.Status, strconv.FormatBool(item.Withheld))
	}
	written, err := saveSkillsScript.Run(ctx, r.client, []string{redisOwnerKey(owner)}, args...).Int()
	return written == 1, err
}

// Owners lists the agents and users that have learned skills in this database.
func (r *RedisLearningPersistence) Owners(ctx context.Context) ([]LearningOwner, error) {
	var owners []LearningOwner
	for _, prefix := range []string{redisSkillsKey, redisUserSkillsKey} {
		keys := r.client.Scan(ctx, 0, prefix+"*", 100).Iterator()
		for keys.Next(ctx) {
			owner, err := redisKeyOwner(keys.Val())
			if err != nil {
				return nil, fmt.Errorf("read the owner of %q: %w", keys.Val(), err)
			}
			owners = append(owners, owner)
		}
		if err := keys.Err(); err != nil {
			return nil, err
		}
	}
	return sortOwners(owners), nil
}
