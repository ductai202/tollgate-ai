-- Ends a reservation: gives back its leases, and replaces the estimated tokens by
-- the real ones. A second call finds no reservation and changes nothing.
-- KEYS and ARGV are those of admit.lua, but ARGV[2] is the real number of tokens,
-- or -1 to keep the estimate.
local reserved = redis.call('GET', KEYS[1])
if not reserved then
  -- The admission may still be on its way, because its gateway gave up waiting.
  redis.call('SET', KEYS[2], 1, 'EX', 600)
  return 0
end
redis.call('DEL', KEYS[1])

local minute = 60000
local time = redis.call('TIME')
local now = tonumber(time[1]) * 1000 + math.floor(tonumber(time[2]) / 1000)
local used = tonumber(ARGV[2])
local back = used < 0 and 0 or tonumber(reserved) - used

for i = 1, (#KEYS - 2) / 4 do
  local k, a = 2 + (i - 1) * 4, 3 + (i - 1) * 4
  redis.call('ZREM', KEYS[k + 2], ARGV[1])
  local key, tpm = KEYS[k + 4], tonumber(ARGV[a + 4])
  if tpm > 0 and back ~= 0 then
    local stored = redis.call('HMGET', key, 'level', 'at', 'rate')
    local rate = tonumber(stored[3]) or tpm
    -- After a change of the limit, tokens of the old bucket are not given to the new one.
    if rate == tpm or back < 0 then
      local full = rate * minute
      local level = full
      if stored[1] then level = math.min(full, tonumber(stored[1]) + math.max(0, now - tonumber(stored[2])) * rate) end
      level = math.min(full, level + back * minute)
      redis.call('HSET', key, 'level', string.format('%.0f', level), 'at', string.format('%.0f', now), 'rate', rate)
      redis.call('PEXPIRE', key, string.format('%.0f', math.ceil((full - level) / rate) + 1000))
    end
  end
end
return 1
