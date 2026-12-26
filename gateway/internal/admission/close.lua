-- Ends a reservation: gives back its leases, replaces the estimates by what was
-- really used, and adds one usage event for the ledger. All of it happens, or nothing.
-- KEYS: the reservation, the list of reservations by their end, the mark of a closed
-- attempt, the stream of usage events, then for each scope: inflight, tokens, budget.
-- ARGV: the name of the attempt, used tokens, real cost, the attempt as JSON, the
-- result as JSON, 1 if the attempt is closed because nobody else did, 1 if a ledger
-- reads the events, then for each scope: tokens per minute. An empty result means that the provider did nothing:
-- everything goes back, and there is no event.
-- Returns 1 if it changed something, and 0 if the attempt was closed before.
local mark, abandoned = redis.call('GET', KEYS[3]), ARGV[6] == '1'
if mark == '1' or (mark and abandoned) then return 0 end

local minute = 60000
local time = redis.call('TIME')
local now = tonumber(time[1]) * 1000 + math.floor(tonumber(time[2]) / 1000)
local result, charged, ledger = ARGV[5], ARGV[5] ~= '', ARGV[7] == '1'

-- An hour is much longer than a gateway keeps trying to close.
local function closed() redis.call('SET', KEYS[3], 1, 'EX', 3600) end

-- The estimate was charged already, because the gateway came back too late. Replace it.
if mark then
  local held, month = string.match(mark, '^held:(%d+):(%d+)$')
  local difference = string.format('%.0f', tonumber(ARGV[3]) - tonumber(held))
  for i = 1, (#KEYS - 4) / 3 do
    redis.call('HINCRBY', KEYS[4 + i * 3] .. ':' .. month, 'spent', difference)
  end
  if not charged then
    result = '{"kind":"settlement","basis":"provider_reported","outcome":"provider_error","input_tokens":0,"output_tokens":0}'
  end
  closed()
  if ledger then
    redis.call('XADD', KEYS[4], '*', 'v', 1, 'attempt', ARGV[4], 'result', result, 'cost_micro_usd', difference,
      'month', month, 'at_ms', string.format('%.0f', now), 'adjusts', 1)
  end
  return 1
end

local stored = redis.call('HMGET', KEYS[1], 'tokens', 'cost', 'month')
local reserved, month = stored[1] ~= false, stored[3] or month_of(now)
-- A call can outlive its reservation if Redis lost its data. It was still made.
if not reserved and not charged then
  -- The admission may still be on its way, because its gateway gave up waiting.
  closed()
  return 0
end

for i = 1, (#KEYS - 4) / 3 do
  local k = 4 + (i - 1) * 3
  local inflight, tokens, spending, tpm = KEYS[k + 1], KEYS[k + 2], KEYS[k + 3] .. ':' .. month, tonumber(ARGV[7 + i])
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
if abandoned then
  -- A gateway that was only slow has a day to come back. The control plane counts on it.
  redis.call('SET', KEYS[3], 'held:' .. ARGV[3] .. ':' .. month, 'EX', 86400)
else
  closed()
end
if charged and ledger then
  redis.call('XADD', KEYS[4], '*', 'v', 1, 'attempt', ARGV[4], 'result', result, 'cost_micro_usd', ARGV[3],
    'month', month, 'at_ms', string.format('%.0f', now))
end
return 1
