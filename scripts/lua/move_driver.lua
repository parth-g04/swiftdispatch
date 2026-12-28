-- move_driver.lua — atomically apply one driver ping.
-- KEYS[1] = drv:{id}
-- ARGV[1] = driver id
-- ARGV[2] = lat, ARGV[3] = lng, ARGV[4] = cell8 (H3 res 8)
-- ARGV[5] = vehicle_type ('' = keep current)
-- ARGV[6] = status ('' = keep current; OFFLINE|AVAILABLE to go off/online)
-- ARGV[7] = updated_at (unix ms)
-- Maintains cell:{vehicle_type}:{cell8} (AVAILABLE drivers only) and
-- drivers:online. Returns the resulting status.
local key = KEYS[1]
local id = ARGV[1]
local old = redis.call('HMGET', key, 'cell8', 'status', 'vehicle_type')
local oldCell, oldStatus, oldVt = old[1], old[2], old[3]
local newCell = ARGV[4]

local vt = ARGV[5]
if vt == '' then vt = oldVt end
if not vt then vt = '' end

local status = ARGV[6]
if status == '' then status = oldStatus end
if not status then status = 'AVAILABLE' end

-- self-heal: an OFFERED driver whose offer lock expired becomes AVAILABLE
if status == 'OFFERED' and redis.call('EXISTS', 'drv:lock:' .. id) == 0 then
  status = 'AVAILABLE'
end

if oldStatus == 'AVAILABLE' and oldCell and oldVt then
  if oldCell ~= newCell or status ~= 'AVAILABLE' or oldVt ~= vt then
    redis.call('SREM', 'cell:' .. oldVt .. ':' .. oldCell, id)
  end
end
if status == 'AVAILABLE' and vt ~= '' then
  redis.call('SADD', 'cell:' .. vt .. ':' .. newCell, id)
end

redis.call('HSET', key, 'lat', ARGV[2], 'lng', ARGV[3], 'cell8', newCell,
  'status', status, 'vehicle_type', vt, 'updated_at', ARGV[7])

if status == 'OFFLINE' then
  redis.call('SREM', 'drivers:online', id)
else
  redis.call('SADD', 'drivers:online', id)
end
return status
