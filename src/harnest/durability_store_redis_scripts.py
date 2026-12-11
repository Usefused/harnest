"""Atomic Lua operations for the Redis durability store.

Every key is built from one base that carries a Redis Cluster hash tag, so all
keys a script touches live in one slot. Record hashes are named by the SHA-1 of
the record key (computed in Python) so raw identifiers never appear in key
names; the raw key lives in the hash's ``key`` field and in the index members.

Members of the per-kind ``keys`` index are ``key .. NUL .. digest``: keys never
contain NUL, so lexicographic order and prefix ranges match the raw keys while
the digest locates the record hash. The ``due`` set holds digests scored by when
each record next becomes claimable (the later of ``due_at`` and its lease
expiry), so claims read straight off the front instead of skipping leased
records. The ``exp`` set holds ``kind:digest`` scored by ``expires_at``.
"""

# KEYS: record, due, index, expiry
# ARGV: kind, key, value, if_absent, expected_version, due_at, expires_at,
#       lease_token, lease_expires_at, now, digest
PUT = """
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
"""

# KEYS: record, due, index, expiry
# ARGV: kind, key, expected_version, now, digest
DELETE = """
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
"""

# KEYS: record, due
# ARGV: digest, lease_token, now, new_lease_expiry
RENEW = """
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
"""

# KEYS: due
# ARGV: record_key_prefix, now, limit, lease_expiry, token_base
CLAIM = """
local now = tonumber(ARGV[2])
local limit = tonumber(ARGV[3])
local candidates = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', ARGV[2], 'LIMIT', 0, limit * 4 + 16)
local claimed = {}
for _, digest in ipairs(candidates) do
  if #claimed >= limit then break end
  local record = ARGV[1] .. digest
  local current = redis.call('HMGET', record, 'version', 'expires_at', 'due_at', 'lease_expires_at')
  local version = tonumber(current[1])
  if version == nil then
    redis.call('ZREM', KEYS[1], digest)
  else
    local expiry = tonumber(current[2])
    local due = tonumber(current[3])
    local lease = tonumber(current[4])
    if (expiry == nil or expiry > now) and due ~= nil and due <= now and (lease == nil or lease <= now) then
      local token = ARGV[5] .. string.format('%04d', #claimed)
      redis.call('HSET', record, 'version', version + 1, 'lease_token', token, 'lease_expires_at', ARGV[4])
      redis.call('ZADD', KEYS[1], math.max(due, tonumber(ARGV[4])), digest)
      table.insert(claimed, redis.call('HGETALL', record))
    end
  end
end
return claimed
"""

# KEYS: index
# ARGV: record_key_prefix, lex_min, lex_max, limit, now
LIST = """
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
"""

# KEYS: expiry
# ARGV: base, now, limit
PURGE = """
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
"""
