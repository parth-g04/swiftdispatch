-- surge_set.lua — write (or delete) one surge cell and keep surge:cells in sync.
-- KEYS[1] = surge:{cell7}, KEYS[2] = surge:cells
-- ARGV[1] = cell7; ARGV[2] = multiplier ('' = delete the cell)
-- ARGV[3] = demand_ewma, ARGV[4] = supply_ewma, ARGV[5] = updated_at ms, ARGV[6] = changed_at ms
if ARGV[2] == '' then
  redis.call('DEL', KEYS[1])
  redis.call('SREM', KEYS[2], ARGV[1])
  return 0
end
redis.call('HSET', KEYS[1], 'multiplier', ARGV[2], 'demand_ewma', ARGV[3],
  'supply_ewma', ARGV[4], 'updated_at', ARGV[5], 'changed_at', ARGV[6])
redis.call('PEXPIRE', KEYS[1], 600000)
redis.call('SADD', KEYS[2], ARGV[1])
return 1
