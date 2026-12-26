//go:build harnest_Redis || harnest_redis

// File records_redis.go implements the Redis tier-3 durability record store.
package durability

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/redis/go-redis/v9"
)

// Compile-time confirmation that the Redis store implements all three tiers.
var _ ControlledDurabilityStore = (*RedisDurabilityStore)(nil)

// redisRecordsSchemaVersion is the schema marker version stored under the store base key.
const redisRecordsSchemaVersion = "1"

// Lua scripts keep record mutations and their indexes atomic across replicas.
// They mirror the Python durability_store_redis_scripts.py scripts so Python and
// Go stores can share one Redis dataset, except that CLAIM breaks due-time ties
// by record key to match the SQLite and memory ordering contract.
var (
	// redisPutRecordScript conditionally writes one record hash and all of its index entries.
	redisPutRecordScript = redis.NewScript(`
local current = redis.call('HMGET', KEYS[1], 'version', 'expires_at')
local version = tonumber(current[1])
local stored_expiry = tonumber(current[2])
local now = tonumber(ARGV[10])
local live = version ~= nil and (stored_expiry == nil or stored_expiry > now)
if ARGV[4] == '1' and live then return false end
if ARGV[5] ~= '' and ((not live) or version ~= tonumber(ARGV[5])) then return false end
local next_version = (version or 0) + 1
redis.call('DEL', KEYS[1])
local fields = {'key', ARGV[2], 'value', ARGV[3], 'version', next_version}
local names = {'due_at', 'expires_at', 'lease_token', 'lease_expires_at'}
for index, name in ipairs(names) do
  if ARGV[5 + index] ~= '' then
    table.insert(fields, name)
    table.insert(fields, ARGV[5 + index])
  end
end
redis.call('HSET', KEYS[1], unpack(fields))
if ARGV[6] ~= '' then
  local eligible = tonumber(ARGV[6])
  if ARGV[9] ~= '' and tonumber(ARGV[9]) > eligible then eligible = tonumber(ARGV[9]) end
  redis.call('ZADD', KEYS[2], eligible, ARGV[11])
else
  redis.call('ZREM', KEYS[2], ARGV[11])
end
redis.call('ZADD', KEYS[3], 0, ARGV[2] .. string.char(0) .. ARGV[11])
local member = ARGV[1] .. ':' .. ARGV[11]
if ARGV[7] ~= '' then
  redis.call('ZADD', KEYS[4], ARGV[7], member)
else
  redis.call('ZREM', KEYS[4], member)
end
return next_version
`)

	// redisDeleteRecordScript removes one live record and every index member for it.
	redisDeleteRecordScript = redis.NewScript(`
local current = redis.call('HMGET', KEYS[1], 'version', 'expires_at')
local version = tonumber(current[1])
local expiry = tonumber(current[2])
if version == nil or (expiry ~= nil and expiry <= tonumber(ARGV[4])) then return 0 end
if ARGV[3] ~= '' and version ~= tonumber(ARGV[3]) then return 0 end
redis.call('DEL', KEYS[1])
redis.call('ZREM', KEYS[2], ARGV[5])
redis.call('ZREM', KEYS[3], ARGV[2] .. string.char(0) .. ARGV[5])
redis.call('ZREM', KEYS[4], ARGV[1] .. ':' .. ARGV[5])
return 1
`)

	// redisRenewRecordLeaseScript extends a lease only for its exact, unexpired token.
	redisRenewRecordLeaseScript = redis.NewScript(`
local current = redis.call('HMGET', KEYS[1], 'version', 'expires_at', 'lease_token',
  'lease_expires_at', 'due_at')
local version = tonumber(current[1])
local now = tonumber(ARGV[3])
if version == nil then return false end
local expiry = tonumber(current[2])
if expiry ~= nil and expiry <= now then return false end
local lease = tonumber(current[4])
if current[3] ~= ARGV[2] or lease == nil or lease <= now then return false end
redis.call('HSET', KEYS[1], 'version', version + 1, 'lease_expires_at', ARGV[4])
if current[5] then
  redis.call('ZADD', KEYS[2], math.max(tonumber(current[5]), tonumber(ARGV[4])), ARGV[1])
end
return redis.call('HGETALL', KEYS[1])
`)

	// redisClaimDueRecordsScript leases due records, ordering due-time ties by record key.
	redisClaimDueRecordsScript = redis.NewScript(`
local now = tonumber(ARGV[2])
local limit = tonumber(ARGV[3])
local candidates = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', ARGV[2], 'LIMIT', 0, limit * 4 + 16)
local claimable = {}
for _, digest in ipairs(candidates) do
  local record = ARGV[1] .. digest
  local current = redis.call('HMGET', record, 'version', 'expires_at', 'due_at', 'lease_expires_at', 'key')
  local version = tonumber(current[1])
  if version == nil then
    redis.call('ZREM', KEYS[1], digest)
  else
    local expiry = tonumber(current[2])
    local due = tonumber(current[3])
    local lease = tonumber(current[4])
    if (expiry == nil or expiry > now) and due ~= nil and due <= now and (lease == nil or lease <= now) then
      table.insert(claimable, {digest = digest, version = version, due = due, key = current[5] or ''})
    end
  end
end
table.sort(claimable, function(a, b)
  if a.due ~= b.due then return a.due < b.due end
  return a.key < b.key
end)
local claimed = {}
for index = 1, math.min(#claimable, limit) do
  local item = claimable[index]
  local record = ARGV[1] .. item.digest
  local token = ARGV[5] .. string.format('%04d', index - 1)
  redis.call('HSET', record, 'version', item.version + 1, 'lease_token', token, 'lease_expires_at', ARGV[4])
  redis.call('ZADD', KEYS[1], math.max(item.due, tonumber(ARGV[4])), item.digest)
  table.insert(claimed, redis.call('HGETALL', record))
end
return claimed
`)

	// redisListRecordsScript scans the lexicographic key index, skipping expired records.
	redisListRecordsScript = redis.NewScript(`
local now = tonumber(ARGV[5])
local limit = tonumber(ARGV[4])
local results = {}
local offset = 0
local more = 0
while more == 0 do
  local batch = redis.call('ZRANGEBYLEX', KEYS[1], ARGV[2], ARGV[3], 'LIMIT', offset, 100)
  if #batch == 0 then break end
  for _, member in ipairs(batch) do
    local separator = string.find(member, string.char(0), 1, true)
    local record = ARGV[1] .. string.sub(member, separator + 1)
    local fields = redis.call('HMGET', record, 'version', 'expires_at')
    if fields[1] and (not fields[2] or tonumber(fields[2]) > now) then
      if #results >= limit then
        more = 1
        break
      end
      table.insert(results, redis.call('HGETALL', record))
    end
  end
  offset = offset + #batch
end
return {more, results}
`)

	// redisPurgeExpiredRecordsScript deletes a bounded batch of expired records and their indexes.
	redisPurgeExpiredRecordsScript = redis.NewScript(`
local members = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', ARGV[2], 'LIMIT', 0, tonumber(ARGV[3]))
for _, member in ipairs(members) do
  local separator = string.find(member, ':', 1, true)
  local kind = string.sub(member, 1, separator - 1)
  local digest = string.sub(member, separator + 1)
  local record = ARGV[1] .. ':r:' .. kind .. ':' .. digest
  local key = redis.call('HGET', record, 'key')
  redis.call('DEL', record)
  redis.call('ZREM', ARGV[1] .. ':due:' .. kind, digest)
  if key then redis.call('ZREM', ARGV[1] .. ':keys:' .. kind, key .. string.char(0) .. digest) end
  redis.call('ZREM', KEYS[1], member)
end
return #members
`)
)

// RedisDurabilityStore is a tier-three record store backed by Redis hashes, sorted sets and Lua.
//
// Every key for one prefix carries the same Redis Cluster hash tag so each Lua
// script only touches one slot. Durability therefore depends on the Redis
// deployment enabling AOF persistence and replication in production.
type RedisDurabilityStore struct {
	client *redis.Client
	base   string
	codec  Codec
	now    func() float64
	owned  bool
}

// NewRedisDurabilityStore parses a Redis DSN and creates a store that owns its client.
func NewRedisDurabilityStore(dsn string, prefix string, codec Codec) (*RedisDurabilityStore, error) {
	// Reject a blank DSN before attempting URL parsing.
	if strings.TrimSpace(dsn) == "" {
		return nil, fmt.Errorf("redis DSN must be non-empty")
	}
	opts, err := redis.ParseURL(dsn)
	// Surface URL parsing failures before creating any client state.
	if err != nil {
		return nil, fmt.Errorf("parse redis URL: %w", err)
	}
	client := redis.NewClient(opts)
	records, err := NewRedisDurabilityStoreWithClient(client, prefix, codec)
	// Release the newly created client when store initialization rejects the prefix.
	if err != nil {
		_ = client.Close()
		return nil, err
	}
	records.owned = true
	return records, nil
}

// NewRedisDurabilityStoreWithClient initializes a store on an existing client without taking ownership.
func NewRedisDurabilityStoreWithClient(client *redis.Client, prefix string, codec Codec) (*RedisDurabilityStore, error) {
	// Reject a nil client so every store method can issue commands without guards.
	if client == nil {
		return nil, fmt.Errorf("redis client must be non-nil")
	}
	// Default a blank prefix to the shared harnest namespace before normalization.
	if prefix == "" {
		prefix = "harnest"
	}
	prefix = strings.TrimRight(prefix, ":")
	// Reject prefixes that normalize to empty or contain unbounded/NUL bytes.
	if err := requireNamedKey("prefix", prefix, false); err != nil {
		return nil, err
	}
	slot := redisPrefixSlot(prefix)
	return &RedisDurabilityStore{
		client: client,
		base:   fmt.Sprintf("%s:{%s}:durability", prefix, slot),
		codec:  normalizeCodec(codec),
		now:    defaultEpochSeconds,
	}, nil
}

// Start claims or verifies the durable schema marker before the store serves traffic.
func (s *RedisDurabilityStore) Start(ctx context.Context) error {
	marker := s.schemaKey()
	// Claim the marker first so a fresh dataset records the current schema version.
	if err := s.client.SetNX(ctx, marker, redisRecordsSchemaVersion, 0).Err(); err != nil {
		return err
	}
	version, err := s.client.Get(ctx, marker).Result()
	// Propagate transport errors instead of reporting a schema mismatch.
	if err != nil {
		return err
	}
	// Refuse datasets written by an incompatible Harnest schema version.
	if version != redisRecordsSchemaVersion {
		return fmt.Errorf("unsupported Harnest Redis durability schema %q", version)
	}
	return nil
}

// Close closes the underlying Redis client only when this store created it.
func (s *RedisDurabilityStore) Close() error {
	// Allow safe Close calls on nil receivers and borrowed clients.
	if s == nil || s.client == nil || !s.owned {
		return nil
	}
	return s.client.Close()
}

// redisPrefixSlot derives the deterministic cluster hash tag shared by one prefix's keys.
func redisPrefixSlot(prefix string) string {
	sum := sha256.Sum256([]byte(prefix))
	return hex.EncodeToString(sum[:])[:16]
}

// redisDigest names a record hash by the SHA-1 of its key so raw identifiers stay out of key names.
// The digest matches the Python store layout and is only an identifier, not a security primitive.
func redisDigest(key string) string {
	sum := sha1.Sum([]byte(key))
	return hex.EncodeToString(sum[:])
}

// recordPrefix returns the prefix scripts append a key digest to when locating a record hash.
func (s *RedisDurabilityStore) recordPrefix(kind string) string {
	return fmt.Sprintf("%s:r:%s:", s.base, kind)
}

// recordKey returns the Redis hash key storing one record.
func (s *RedisDurabilityStore) recordKey(kind, key string) string {
	return s.recordPrefix(kind) + redisDigest(key)
}

// dueKey returns the sorted set indexing record digests by when they become claimable.
func (s *RedisDurabilityStore) dueKey(kind string) string {
	return fmt.Sprintf("%s:due:%s", s.base, kind)
}

// indexKey returns the lexicographic sorted set indexing every key of one kind.
func (s *RedisDurabilityStore) indexKey(kind string) string {
	return fmt.Sprintf("%s:keys:%s", s.base, kind)
}

// expiryKey returns the sorted set indexing kind:digest members by retention expiry.
func (s *RedisDurabilityStore) expiryKey() string {
	return s.base + ":exp"
}

// schemaKey returns the key holding the durability schema marker.
func (s *RedisDurabilityStore) schemaKey() string {
	return s.base + ":schema"
}

// recordKeys returns the record hash and its due, key-index and expiry index keys.
func (s *RedisDurabilityStore) recordKeys(kind, key string) []string {
	return []string{s.recordKey(kind, key), s.dueKey(kind), s.indexKey(kind), s.expiryKey()}
}

// GetRecord returns a detached copy of the live record, or nil when missing or expired.
func (s *RedisDurabilityStore) GetRecord(ctx context.Context, kind, key string) (*Record, error) {
	// Reject invalid kinds before addressing a Redis key.
	if err := requireKind(kind); err != nil {
		return nil, err
	}
	// Reject invalid keys before hashing them into a Redis key.
	if err := requireKey(key); err != nil {
		return nil, err
	}
	fields, err := s.client.HGetAll(ctx, s.recordKey(kind, key)).Result()
	// Propagate transport failures instead of reporting a missing record.
	if err != nil {
		return nil, err
	}
	record, err := s.recordFromHash(kind, fields)
	// Propagate decoding failures for malformed stored hashes.
	if err != nil {
		return nil, err
	}
	// Apply retention at this store's clock so expired records stay invisible before purge.
	if record == nil || !recordAlive(*record, s.now()) {
		return nil, nil
	}
	return record, nil
}

// PutRecord conditionally writes the complete record and its indexes inside one Lua script.
func (s *RedisDurabilityStore) PutRecord(ctx context.Context, kind, key string, value any, opts PutRecordOptions) (*Record, error) {
	// Reject invalid kinds before addressing a Redis key.
	if err := requireKind(kind); err != nil {
		return nil, err
	}
	// Reject invalid keys before hashing them into a Redis key.
	if err := requireKey(key); err != nil {
		return nil, err
	}
	// Validate option combinations before running any script.
	if err := validatePutOptions(opts); err != nil {
		return nil, err
	}
	raw, err := encodeValue(s.codec, value)
	// Refuse non-serializable or oversized values before touching Redis.
	if err != nil {
		return nil, err
	}
	args := redisPutArgs(kind, key, raw, opts, s.now())
	reply, err := redisPutRecordScript.Run(ctx, s.client, s.recordKeys(kind, key), args...).Result()
	// A nil reply means the conditional write did not apply.
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	// Propagate every other script failure.
	if err != nil {
		return nil, err
	}
	version, err := redisInt64Reply(reply)
	// Refuse unexpected script reply shapes instead of fabricating a version.
	if err != nil {
		return nil, err
	}
	return s.writtenRecord(kind, key, raw, version, opts)
}

// redisPutArgs packs the PUT script arguments in the same order as the Python store.
func redisPutArgs(kind, key string, raw []byte, opts PutRecordOptions, now float64) []any {
	ifAbsent := "0"
	// Encode the conditional flag exactly as the shared Lua script expects.
	if opts.IfAbsent {
		ifAbsent = "1"
	}
	return []any{
		kind,
		key,
		raw,
		ifAbsent,
		redisExpectedVersionArg(opts.ExpectedVersion),
		redisOptionalFloatArg(opts.DueAt),
		redisOptionalFloatArg(opts.ExpiresAt),
		opts.LeaseToken,
		redisOptionalFloatArg(opts.LeaseExpiresAt),
		redisFloatArg(now),
		redisDigest(key),
	}
}

// writtenRecord decodes the encoded value into the record returned by a successful put.
func (s *RedisDurabilityStore) writtenRecord(kind, key string, raw []byte, version int64, opts PutRecordOptions) (*Record, error) {
	value, err := decodeValue(s.codec, raw)
	// Propagate codec decode failures for values just encoded by the same codec.
	if err != nil {
		return nil, err
	}
	// Clone caller-owned pointers so later mutations cannot alter the returned record.
	return &Record{
		Kind:           kind,
		Key:            key,
		Value:          value,
		Version:        version,
		DueAt:          cloneFloatPtr(opts.DueAt),
		LeaseToken:     opts.LeaseToken,
		LeaseExpiresAt: cloneFloatPtr(opts.LeaseExpiresAt),
		ExpiresAt:      cloneFloatPtr(opts.ExpiresAt),
	}, nil
}

// DeleteRecord deletes a live record and removes it from every index, optionally at one version.
func (s *RedisDurabilityStore) DeleteRecord(ctx context.Context, kind, key string, expectedVersion *int64) (bool, error) {
	// Reject invalid kinds before addressing a Redis key.
	if err := requireKind(kind); err != nil {
		return false, err
	}
	// Reject invalid keys before hashing them into a Redis key.
	if err := requireKey(key); err != nil {
		return false, err
	}
	// Reject non-positive expected versions before running the script.
	if err := requireExpectedVersion(expectedVersion); err != nil {
		return false, err
	}
	args := []any{kind, key, redisExpectedVersionArg(expectedVersion), redisFloatArg(s.now()), redisDigest(key)}
	reply, err := redisDeleteRecordScript.Run(ctx, s.client, s.recordKeys(kind, key), args...).Result()
	// Propagate transport or script failures.
	if err != nil {
		return false, err
	}
	removed, err := redisInt64Reply(reply)
	// Refuse unexpected script reply shapes instead of guessing deletion state.
	if err != nil {
		return false, err
	}
	return removed == 1, nil
}

// ListRecords returns live records whose key starts with prefix, in key order after the cursor.
func (s *RedisDurabilityStore) ListRecords(ctx context.Context, kind, prefix string, limit int, cursor string) (Page, error) {
	// Validate kind, prefix, limit and cursor before scanning the index.
	if err := requireListOptions(kind, prefix, limit, cursor); err != nil {
		return Page{}, err
	}
	args := []any{
		s.recordPrefix(kind),
		redisLexMin(prefix, cursor),
		redisLexMax(prefix),
		limit,
		redisFloatArg(s.now()),
	}
	reply, err := redisListRecordsScript.Run(ctx, s.client, []string{s.indexKey(kind)}, args...).Result()
	// Propagate transport or script failures.
	if err != nil {
		return Page{}, err
	}
	return s.listPage(kind, reply)
}

// listPage decodes the LIST script reply into records plus the next cursor.
func (s *RedisDurabilityStore) listPage(kind string, reply any) (Page, error) {
	parts, ok := reply.([]interface{})
	// The script always returns {more, results} as a two-element array.
	if !ok || len(parts) != 2 {
		return Page{}, fmt.Errorf("unexpected redis list reply %T", reply)
	}
	more, err := redisInt64Reply(parts[0])
	// Refuse malformed pagination flags instead of looping or dropping pages.
	if err != nil {
		return Page{}, err
	}
	records, err := s.decodeHashRows(kind, parts[1])
	// Propagate record decoding failures.
	if err != nil {
		return Page{}, err
	}
	page := Page{Records: records}
	// Only advertise a cursor when the script saw at least one extra live record.
	if more != 0 && len(records) > 0 {
		page.NextCursor = records[len(records)-1].Key
	}
	return page, nil
}

// redisLexMin returns the inclusive ZRANGEBYLEX lower bound for a prefix and optional cursor.
func redisLexMin(prefix, cursor string) string {
	// Start after every index member for the cursor itself while keeping longer keys in range.
	if cursor != "" && cursor >= prefix {
		return "[" + cursor + "\x01"
	}
	// An empty prefix without a cursor starts at the first index member.
	if prefix == "" {
		return "-"
	}
	return "[" + prefix
}

// redisLexMax returns the exclusive ZRANGEBYLEX upper bound for one prefix.
func redisLexMax(prefix string) string {
	bound, hasBound := prefixUpperBound(prefix)
	// An empty prefix has no upper bound and scans through the end of the index.
	if !hasBound {
		return "+"
	}
	return "(" + bound
}

// ClaimDueRecords atomically leases the earliest due unleased records via one Lua script.
func (s *RedisDurabilityStore) ClaimDueRecords(ctx context.Context, kind string, now, leaseSeconds float64, limit int) ([]Record, error) {
	// Reject invalid kinds before addressing a Redis key.
	if err := requireKind(kind); err != nil {
		return nil, err
	}
	// Reject non-finite claim times before running the script.
	if err := requireTime(now, "now"); err != nil {
		return nil, err
	}
	// Require a strictly positive lease duration.
	if err := requirePositive(leaseSeconds, "lease_seconds"); err != nil {
		return nil, err
	}
	// Require a bounded positive claim limit.
	if err := requireLimit(limit); err != nil {
		return nil, err
	}
	args := []any{
		s.recordPrefix(kind),
		redisFloatArg(now),
		limit,
		redisFloatArg(now + leaseSeconds),
		redisLeaseTokenBase(),
	}
	reply, err := redisClaimDueRecordsScript.Run(ctx, s.client, []string{s.dueKey(kind)}, args...).Result()
	// Propagate transport or script failures.
	if err != nil {
		return nil, err
	}
	return s.decodeHashRows(kind, reply)
}

// redisLeaseTokenBase returns the shared prefix for one claim batch's lease tokens.
// Shortening randomToken to 28 hex characters keeps issued tokens at 32 characters like other stores.
func redisLeaseTokenBase() string {
	return randomToken()[:28]
}

// RenewRecordLease extends a lease only for its exact, unexpired token.
func (s *RedisDurabilityStore) RenewRecordLease(ctx context.Context, kind, key, leaseToken string, now, leaseSeconds float64) (*Record, error) {
	// Reject invalid kinds before addressing a Redis key.
	if err := requireKind(kind); err != nil {
		return nil, err
	}
	// Reject invalid keys before hashing them into a Redis key.
	if err := requireKey(key); err != nil {
		return nil, err
	}
	// Require the caller's lease token so renewals cannot be guessed empty.
	if err := requireLeaseToken(leaseToken); err != nil {
		return nil, err
	}
	// Reject non-finite renewal times before running the script.
	if err := requireTime(now, "now"); err != nil {
		return nil, err
	}
	// Require a strictly positive lease duration.
	if err := requirePositive(leaseSeconds, "lease_seconds"); err != nil {
		return nil, err
	}
	args := []any{redisDigest(key), leaseToken, redisFloatArg(now), redisFloatArg(now + leaseSeconds)}
	keys := []string{s.recordKey(kind, key), s.dueKey(kind)}
	reply, err := redisRenewRecordLeaseScript.Run(ctx, s.client, keys, args...).Result()
	// A nil reply means the token, lease or record no longer matches.
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	// Propagate every other script failure.
	if err != nil {
		return nil, err
	}
	record, err := s.replyRecord(kind, reply)
	// Propagate decoding failures for renewed hashes.
	if err != nil {
		return nil, err
	}
	return &record, nil
}

// PurgeExpiredRecords deletes up to limit records past retention and removes their indexes.
func (s *RedisDurabilityStore) PurgeExpiredRecords(ctx context.Context, now float64, limit int) (int, error) {
	// Reject non-finite purge times before running the script.
	if err := requireTime(now, "now"); err != nil {
		return 0, err
	}
	// Require a bounded positive purge limit.
	if err := requireLimit(limit); err != nil {
		return 0, err
	}
	args := []any{s.base, redisFloatArg(now), limit}
	reply, err := redisPurgeExpiredRecordsScript.Run(ctx, s.client, []string{s.expiryKey()}, args...).Result()
	// Propagate transport or script failures.
	if err != nil {
		return 0, err
	}
	removed, err := redisInt64Reply(reply)
	// Refuse unexpected script reply shapes instead of reporting a partial purge.
	if err != nil {
		return 0, err
	}
	return int(removed), nil
}

// ClaimDueRecordsControlled reserves shared concurrency and rate capacity before leasing jobs.
func (s *RedisDurabilityStore) ClaimDueRecordsControlled(ctx context.Context, kind string, now, leaseSeconds float64, limit int, controls ClaimControls) ([]Record, error) {
	return claimDueRecordsControlled(ctx, s, s.ClaimDueRecords, kind, now, leaseSeconds, limit, controls)
}

// UpdateClaimPermit extends or releases a matching concurrency permit.
func (s *RedisDurabilityStore) UpdateClaimPermit(ctx context.Context, kind string, controls ClaimControls, leaseToken string, now float64, expiresAt *float64) (bool, error) {
	return updateClaimPermitState(ctx, s, kind, controls, leaseToken, now, expiresAt)
}

// decodeHashRows converts an array of HGETALL replies into decoded records.
func (s *RedisDurabilityStore) decodeHashRows(kind string, reply any) ([]Record, error) {
	rows, ok := reply.([]interface{})
	// Lua arrays always decode to a slice even when empty.
	if !ok {
		return nil, fmt.Errorf("unexpected redis rows reply %T", reply)
	}
	records := make([]Record, 0, len(rows))
	for _, row := range rows {
		record, err := s.replyRecord(kind, row)
		// Stop on the first malformed row so callers never see partial records.
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	return records, nil
}

// replyRecord decodes one flat HGETALL reply element into a record.
func (s *RedisDurabilityStore) replyRecord(kind string, reply any) (Record, error) {
	fields, err := redisHashFields(reply)
	// Propagate malformed hash reply shapes.
	if err != nil {
		return Record{}, err
	}
	record, err := s.recordFromHash(kind, fields)
	// Propagate hash decoding failures.
	if err != nil {
		return Record{}, err
	}
	// Script results always contain whole record hashes.
	if record == nil {
		return Record{}, fmt.Errorf("redis script returned an empty record hash")
	}
	return *record, nil
}

// recordFromHash decodes one stored Redis hash into a detached public record.
func (s *RedisDurabilityStore) recordFromHash(kind string, fields map[string]string) (*Record, error) {
	// An empty HGETALL reply means the record hash does not exist.
	if len(fields) == 0 {
		return nil, nil
	}
	version, err := strconv.ParseInt(fields["version"], 10, 64)
	// Refuse corrupted hash state instead of returning an invalid version.
	if err != nil {
		return nil, fmt.Errorf("decode redis record version: %w", err)
	}
	value, err := decodeValue(s.codec, []byte(fields["value"]))
	// Propagate codec decode failures for stored values.
	if err != nil {
		return nil, err
	}
	dueAt, err := redisOptionalFloat(fields["due_at"])
	// Refuse corrupted timestamps instead of silently treating them as absent.
	if err != nil {
		return nil, err
	}
	leaseExpiresAt, err := redisOptionalFloat(fields["lease_expires_at"])
	// Refuse corrupted timestamps instead of silently treating them as absent.
	if err != nil {
		return nil, err
	}
	expiresAt, err := redisOptionalFloat(fields["expires_at"])
	// Refuse corrupted timestamps instead of silently treating them as absent.
	if err != nil {
		return nil, err
	}
	return &Record{
		Kind:           kind,
		Key:            fields["key"],
		Value:          value,
		Version:        version,
		DueAt:          dueAt,
		LeaseToken:     fields["lease_token"],
		LeaseExpiresAt: leaseExpiresAt,
		ExpiresAt:      expiresAt,
	}, nil
}

// redisHashFields converts a flat Lua HGETALL reply into a field map.
func redisHashFields(reply any) (map[string]string, error) {
	items, ok := reply.([]interface{})
	// Lua returns HGETALL replies as flat alternating field/value arrays.
	if !ok {
		return nil, fmt.Errorf("unexpected redis hash reply %T", reply)
	}
	fields := make(map[string]string, len(items)/2)
	for index := 0; index+1 < len(items); index += 2 {
		name, err := redisReplyText(items[index])
		// Refuse non-text hash field names.
		if err != nil {
			return nil, err
		}
		value, err := redisReplyText(items[index+1])
		// Refuse non-text hash field values.
		if err != nil {
			return nil, err
		}
		fields[name] = value
	}
	return fields, nil
}

// redisReplyText normalizes one RESP reply element into text.
func redisReplyText(value any) (string, error) {
	switch typed := value.(type) {
	case string:
		return typed, nil
	case []byte:
		return string(typed), nil
	case int64:
		return strconv.FormatInt(typed, 10), nil
	case nil:
		return "", nil
	default:
		return "", fmt.Errorf("unexpected redis reply value %T", value)
	}
}

// redisInt64Reply extracts an integer from one RESP reply element.
func redisInt64Reply(reply any) (int64, error) {
	number, ok := reply.(int64)
	// Script integer replies always decode to int64 in go-redis.
	if !ok {
		return 0, fmt.Errorf("unexpected redis integer reply %T", reply)
	}
	return number, nil
}

// redisFloatArg formats an epoch-seconds value with full round-trip precision for Lua tonumber.
func redisFloatArg(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
}

// redisOptionalFloatArg formats an optional epoch-seconds pointer as an empty script argument when nil.
func redisOptionalFloatArg(value *float64) string {
	// Absent timestamps are passed as empty strings so Lua skips writing the hash field.
	if value == nil {
		return ""
	}
	return redisFloatArg(*value)
}

// redisExpectedVersionArg formats an optional expected version as an empty script argument when nil.
func redisExpectedVersionArg(value *int64) string {
	// An absent expected version means the write has no version precondition.
	if value == nil {
		return ""
	}
	return strconv.FormatInt(*value, 10)
}

// redisOptionalFloat parses an optional stored timestamp field as nil when absent or empty.
func redisOptionalFloat(raw string) (*float64, error) {
	// Absent optional fields are missing hash fields and map to empty strings.
	if raw == "" {
		return nil, nil
	}
	value, err := strconv.ParseFloat(raw, 64)
	// Refuse malformed timestamps instead of treating them as absent.
	if err != nil {
		return nil, fmt.Errorf("decode redis record timestamp: %w", err)
	}
	return &value, nil
}
