-- Checks every limit, then changes every counter. A refused request changes none.
-- KEYS: the reservation, its closed mark, the list of reservations by their end, the
-- mark of rebuilt counters, the stream of usage events, then for each scope: revoked,
-- inflight, rate, tokens, budget (without its month).
-- ARGV: the name of the attempt, estimated tokens, estimated cost, lease in ms, the
-- attempt as JSON, 1 if the counters must be marked, the most events that may wait
-- (-1 is no limit), 1 if this is the first attempt of a request,
-- then for each scope: concurrency, requests per minute, burst,
-- tokens per minute, budget. -1 is no limit.
-- Returns the reason of a refusal, or "", and the ms until a retry can help. -1 is never.
--
-- A bucket stores its level times 60000, so that a limit per minute refills whole
-- numbers per millisecond. An absent bucket is full. It also stores its rate, so that
-- close.lua can see that the limit has changed.
local minute = 60000
local time = redis.call('TIME')
local now = tonumber(time[1]) * 1000 + math.floor(tonumber(time[2]) / 1000)
local month = month_of(now)
local estimate, cost, lease = tonumber(ARGV[2]), tonumber(ARGV[3]), tonumber(ARGV[4])

-- The gateway gave up waiting, and closed the attempt before this question arrived.
if redis.call('EXISTS', KEYS[2]) == 1 then return { 'closed', -1 } end

local function level(key, rate, size)
  local stored = redis.call('HMGET', key, 'level', 'at')
  if not stored[1] then return size * minute end
  local passed = math.max(0, now - tonumber(stored[2]))
  return math.min(size * minute, tonumber(stored[1]) + passed * rate)
end

local function save(key, value, rate, size)
  redis.call('HSET', key, 'level', string.format('%.0f', value), 'at', string.format('%.0f', now), 'rate', rate)
  redis.call('PEXPIRE', key, string.format('%.0f', math.ceil((size * minute - value) / rate) + 1000))
end

local scopes = {}
for i = 1, (#KEYS - 5) / 5 do
  local k, a = 5 + (i - 1) * 5, 8 + (i - 1) * 5
  scopes[i] = {
    revoked = KEYS[k + 1], inflight = KEYS[k + 2], rate = KEYS[k + 3], tokens = KEYS[k + 4], spending = KEYS[k + 5] .. ':' .. month,
    concurrency = tonumber(ARGV[a + 1]), rpm = tonumber(ARGV[a + 2]), burst = tonumber(ARGV[a + 3]), tpm = tonumber(ARGV[a + 4]),
    budget = tonumber(ARGV[a + 5]),
  }
end

for _, s in ipairs(scopes) do
  if redis.call('EXISTS', s.revoked) == 1 then return { 'revoked', -1 } end
end
-- Without the mark, Redis has lost its data, and a missing counter does not mean zero.
if ARGV[6] == '1' and redis.call('EXISTS', KEYS[4]) == 0 then return { 'not_rebuilt', 1000 } end
-- Redis must not fill up with events that nobody stores.
local most = tonumber(ARGV[7])
if most >= 0 and redis.call('XLEN', KEYS[5]) >= most then return { 'backlog', 1000 } end
for _, s in ipairs(scopes) do
  if s.concurrency >= 0 then
    redis.call('ZREMRANGEBYSCORE', s.inflight, '-inf', now)
    if s.concurrency == 0 then return { 'concurrency', -1 } end
    if redis.call('ZCARD', s.inflight) >= s.concurrency then return { 'concurrency', 1000 } end
  end
end

-- Requests per minute count what the client sent, however often it is tried.
local first = ARGV[8] == '1'

local function short(kind, key, rate, size, need)
  if rate == 0 or need > size then return { kind, -1 } end
  local missing = need * minute - level(key, rate, size)
  if missing > 0 then return { kind, math.ceil(missing / rate) } end
end
for _, s in ipairs(scopes) do
  local refusal = first and s.rpm >= 0 and short('rate', s.rate, s.rpm, s.burst, 1)
  if refusal then return refusal end
end
for _, s in ipairs(scopes) do
  local refusal = s.tpm >= 0 and short('tokens', s.tokens, s.tpm, s.tpm, estimate)
  if refusal then return refusal end
end
for _, s in ipairs(scopes) do
  if s.budget >= 0 then
    local stored = redis.call('HMGET', s.spending, 'spent', 'reserved')
    local taken = tonumber(stored[1] or 0) + tonumber(stored[2] or 0)
    if s.budget == 0 or taken + cost > s.budget then return { 'budget', -1 } end
  end
end

-- Without an end: only closing may remove it, or its cost would be lost.
redis.call('HSET', KEYS[1], 'tokens', ARGV[2], 'cost', ARGV[3], 'month', month, 'attempt', ARGV[5])
redis.call('ZADD', KEYS[3], now + lease, ARGV[1])
for _, s in ipairs(scopes) do
  if s.concurrency >= 0 then
    redis.call('ZADD', s.inflight, now + lease, ARGV[1])
    redis.call('PEXPIRE', s.inflight, lease)
  end
  if first and s.rpm >= 0 then save(s.rate, level(s.rate, s.rpm, s.burst) - minute, s.rpm, s.burst) end
  if s.tpm >= 0 then save(s.tokens, level(s.tokens, s.tpm, s.tpm) - estimate * minute, s.tpm, s.tpm) end
  -- Also without a budget, because one can be set in the middle of a month.
  redis.call('HINCRBY', s.spending, 'reserved', ARGV[3])
  redis.call('EXPIRE', s.spending, 100 * 86400)
end
return { '', 0 }
