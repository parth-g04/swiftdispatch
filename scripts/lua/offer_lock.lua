-- offer_lock.lua — reserve an AVAILABLE driver for one order.
-- KEYS[1] = drv:{id}, KEYS[2] = drv:lock:{id}
-- ARGV[1] = driver id, ARGV[2] = order id, ARGV[3] = lock ttl (ms)
-- Returns 1 if the driver is now OFFERED for this order, 0 otherwise.
local st = redis.call('HMGET', KEYS[1], 'status', 'cell8', 'vehicle_type')
if st[1] ~= 'AVAILABLE' then return 0 end
if not redis.call('SET', KEYS[2], ARGV[2], 'NX', 'PX', ARGV[3]) then return 0 end
redis.call('HSET', KEYS[1], 'status', 'OFFERED')
redis.call('SREM', 'cell:' .. st[3] .. ':' .. st[2], ARGV[1])
return 1
