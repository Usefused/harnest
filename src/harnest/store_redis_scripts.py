"""Atomic Lua operations used by the built-in Redis store."""

CREATE_SESSION = """
if redis.call('EXISTS', KEYS[1]) == 1 then return 0 end
redis.call('SET', KEYS[1], ARGV[1])
redis.call('ZADD', KEYS[2], 0, ARGV[2])
if ARGV[3] ~= '' then
  redis.call('ZADD', KEYS[3], tonumber(ARGV[3]), ARGV[4])
end
return 1
"""

TOUCH_SESSION_EXPIRY = """
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
redis.call('SET', KEYS[1], ARGV[2])
redis.call('ZADD', KEYS[2], tonumber(ARGV[3]), ARGV[4])
return 1
"""

DELETE_SESSION = """
-- A delayed cleanup must not remove a session after losing its lock.
if redis.call('GET', KEYS[5]) ~= ARGV[3] then return -1 end
local existed = redis.call('DEL', KEYS[1])
redis.call('ZREM', KEYS[2], ARGV[1])
redis.call('ZREM', KEYS[3], ARGV[1])
redis.call('ZREM', KEYS[4], ARGV[2])
return existed
"""

PUT_A2A_TASK = """
local current = redis.call('GET', KEYS[1])
if ARGV[1] == '' then
  if current then return 'conflict' end
elseif current ~= ARGV[1] then
  return 'conflict'
end
redis.call('SET', KEYS[1], ARGV[2])
for index=3,8 do redis.call('ZREM', KEYS[index], ARGV[3]) end
for index=2,5 do redis.call('ZADD', KEYS[index], ARGV[4], ARGV[3]) end
return 'ok'
"""

DELETE_A2A_TASK = """
local current = redis.call('GET', KEYS[1])
if not current then return 'missing' end
if current ~= ARGV[1] then return 'conflict' end
redis.call('DEL', KEYS[1])
for index=2,8 do redis.call('ZREM', KEYS[index], ARGV[2]) end
return 'deleted'
"""

LEASE_REPLACE = """
if redis.call('GET', KEYS[2]) ~= ARGV[1] then return false end
if redis.call('EXISTS', KEYS[1]) == 0 then return false end
redis.call('SET', KEYS[1], ARGV[2])
redis.call('ZADD', KEYS[3], 0, ARGV[3])
redis.call('ZREM', KEYS[4], ARGV[3])
if ARGV[4] ~= '' then
  redis.call('ZADD', KEYS[5], tonumber(ARGV[4]), ARGV[5])
else
  redis.call('ZREM', KEYS[5], ARGV[5])
end
return ARGV[2]
"""

# The delete request names only the token observed in this atomic attempt.
# Expire abandoned requests and clear the hint when the deleter gets the lock.
LOCK_FOR_DELETE = """
local holder = redis.call('GET', KEYS[1])
if holder then
  redis.call('SET', KEYS[2], holder, 'PX', 1000)
  return 0
end
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
redis.call('DEL', KEYS[2])
return 1
"""

COMPARE_EXPIRE = """
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
return redis.call('PEXPIRE', KEYS[1], ARGV[2])
"""

COMPARE_DELETE = """
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
return redis.call('DEL', KEYS[1])
"""
