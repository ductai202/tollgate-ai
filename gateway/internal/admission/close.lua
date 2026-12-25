-- Ends a reservation: gives back its leases, replaces the estimates by what was
-- really used, and adds one usage event for the ledger. All of it happens, or nothing.
-- KEYS: the reservation, the list of reservations by their end, the mark of a closed
-- attempt, the stream of usage events, then for each scope: inflight, tokens, budget.
-- ARGV: the name of the attempt, used tokens, real cost, the attempt as JSON, the
-- result as JSON, then for each scope: tokens per minute. An empty result means that
-- the provider did nothing: everything goes back, and there is no event.
-- Returns 1 if it changed something, and 0 if the attempt was closed before.
if redis.call('EXISTS', KEYS[3]) == 1 then return 0 end

local minute = 60000
local time = redis.call('TIME')
local now = tonumber(time[1]) * 1000 + math.floor(tonumber(time[2]) / 1000)
local result, charged = ARGV[5], ARGV[5] ~= ''
local stored = redis.call('HMGET', KEYS[1], 'tokens', 'cost', 'month')
local reserved, month = stored[1] ~= false, stored[3] or month_of(now)
-- A call can outlive its reservation if Redis lost its data. It was still made.
if not reserved and not charged then
  -- The admission may still be on its way, because its gateway gave up waiting.
  redis.call('SET', KEYS[3], 1, 'EX', 3600)
  return 0
end

for i = 1, (#KEYS - 4) / 3 do
  local k = 4 + (i - 1) * 3
  local inflight, tokens, spending, tpm = KEYS[k + 1], KEYS[k + 2], KEYS[k + 3] .. ':' .. month, tonumber(ARGV[5 + i])
  redis.call('ZREM', inflight, ARGV[1])
  local back = reserved and tonumber(stored[1]) - tonumber(ARGV[2]) or 0
  if tpm > 0 and back ~= 0 then
    local bucket = redis.call('HMGET', tokens, 'level', 'at', 'rate')
    local rate = tonumber(bucket[3]) or tpm
    -- After a change of the limit, tokens of the old bucket are not given to the new one.
    if rate == tpm or back < 0 then
      local full = rate * minute
      local level = full
      if bucket[1] then level = math.min(full, tonumber(bucket[1]) + math.max(0, now - tonumber(bucket[2])) * rate) end
      level = math.min(full, level + back * minute)
      redis.call('HSET', tokens, 'level', string.format('%.0f', level), 'at', string.format('%.0f', now), 'rate', rate)
      redis.call('PEXPIRE', tokens, string.format('%.0f', math.ceil((full - level) / rate) + 1000))
    end
  end
  if reserved and stored[2] ~= '0' then redis.call('HINCRBY', spending, 'reserved', '-' .. stored[2]) end
  if charged then redis.call('HINCRBY', spending, 'spent', ARGV[3]) end
  redis.call('EXPIRE', spending, 100 * 86400)
end

redis.call('DEL', KEYS[1])
redis.call('ZREM', KEYS[2], ARGV[1])
redis.call('SET', KEYS[3], 1, 'EX', 3600) -- much longer than a gateway keeps trying
if charged then
  redis.call('XADD', KEYS[4], '*', 'v', 1, 'attempt', ARGV[4], 'result', result, 'cost_micro_usd', ARGV[3],
    'month', month, 'at_ms', string.format('%.0f', now))
end
return 1
