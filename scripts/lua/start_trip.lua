-- start_trip.lua — offer accepted: OFFERED -> ON_TRIP.
-- KEYS[1] = drv:{id}, KEYS[2] = drv:lock:{id}
-- ARGV[1] = driver id, ARGV[2] = order id
local holder = redis.call('GET', KEYS[2])
if holder and holder ~= ARGV[2] then return 0 end
local st = redis.call('HGET', KEYS[1], 'status')
if st ~= 'OFFERED' then return 0 end
redis.call('DEL', KEYS[2])
redis.call('HSET', KEYS[1], 'status', 'ON_TRIP')
return 1
