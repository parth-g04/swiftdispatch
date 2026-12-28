-- lease.lua — acquire or renew a zone lease (compare-and-set).
-- KEYS[1] = zone:lease:{zone}; ARGV[1] = instance id; ARGV[2] = ttl (ms)
-- Returns 1 if this instance now holds the lease.
local v = redis.call('GET', KEYS[1])
if not v then
  redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
  return 1
elseif v == ARGV[1] then
  redis.call('PEXPIRE', KEYS[1], ARGV[2])
  return 1
end
return 0
