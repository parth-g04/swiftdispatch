-- release_driver.lua — undo an offer (decline / timeout / lost race).
-- KEYS[1] = drv:{id}, KEYS[2] = drv:lock:{id}
-- ARGV[1] = driver id, ARGV[2] = order id
-- Only the order holding the lock may release it (an expired lock counts
-- as released). Returns 1 if the driver went back to AVAILABLE.
local holder = redis.call('GET', KEYS[2])
if holder and holder ~= ARGV[2] then return 0 end
if holder then redis.call('DEL', KEYS[2]) end
local st = redis.call('HMGET', KEYS[1], 'status', 'cell8', 'vehicle_type')
if st[1] == 'OFFERED' then
  redis.call('HSET', KEYS[1], 'status', 'AVAILABLE')
  redis.call('SADD', 'cell:' .. st[3] .. ':' .. st[2], ARGV[1])
  return 1
end
return 0
