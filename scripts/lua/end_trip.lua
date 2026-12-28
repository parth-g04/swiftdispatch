-- end_trip.lua — trip delivered/cancelled: ON_TRIP -> AVAILABLE.
-- KEYS[1] = drv:{id}; ARGV[1] = driver id
local st = redis.call('HMGET', KEYS[1], 'status', 'cell8', 'vehicle_type')
if st[1] ~= 'ON_TRIP' then return 0 end
redis.call('HSET', KEYS[1], 'status', 'AVAILABLE')
redis.call('SADD', 'cell:' .. st[3] .. ':' .. st[2], ARGV[1])
return 1
