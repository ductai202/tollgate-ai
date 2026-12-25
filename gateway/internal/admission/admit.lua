-- Checks every limit, then changes every counter. A refused request changes none.
-- KEYS: the reservation, its closed mark, then for each scope: revoked, inflight, rate, tokens.
-- ARGV: the reservation's name, estimated tokens, lease in ms, then for each
-- scope: concurrency, requests per minute, burst, tokens per minute. -1 is no limit.
-- Returns the reason of a refusal, or "", and the ms until a retry can help. -1 is never.
--
-- A bucket stores its level times 60000, so that a limit per minute refills whole
-- numbers per millisecond. An absent bucket is full. It also stores its rate, so that
-- close.lua can see that the limit has changed.
local minute = 60000
local time = redis.call('TIME')
local now = tonumber(time[1]) * 1000 + math.floor(tonumber(time[2]) / 1000)
local estimate, lease = tonumber(ARGV[2]), tonumber(ARGV[3])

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
for i = 1, (#KEYS - 2) / 4 do
  local k, a = 2 + (i - 1) * 4, 3 + (i - 1) * 4
  scopes[i] = {
    revoked = KEYS[k + 1], inflight = KEYS[k + 2], rate = KEYS[k + 3], tokens = KEYS[k + 4],
    concurrency = tonumber(ARGV[a + 1]), rpm = tonumber(ARGV[a + 2]), burst = tonumber(ARGV[a + 3]), tpm = tonumber(ARGV[a + 4]),
  }
end

for _, s in ipairs(scopes) do
  if redis.call('EXISTS', s.revoked) == 1 then return { 'revoked', -1 } end
end
for _, s in ipairs(scopes) do
  if s.concurrency >= 0 then
    redis.call('ZREMRANGEBYSCORE', s.inflight, '-inf', now)
    if s.concurrency == 0 then return { 'concurrency', -1 } end
    if redis.call('ZCARD', s.inflight) >= s.concurrency then return { 'concurrency', 1000 } end
  end
end

local function short(kind, key, rate, size, need)
  if rate == 0 or need > size then return { kind, -1 } end
  local missing = need * minute - level(key, rate, size)
  if missing > 0 then return { kind, math.ceil(missing / rate) } end
end
for _, s in ipairs(scopes) do
  local refusal = s.rpm >= 0 and short('rate', s.rate, s.rpm, s.burst, 1)
  if refusal then return refusal end
end
for _, s in ipairs(scopes) do
  local refusal = s.tpm >= 0 and short('tokens', s.tokens, s.tpm, s.tpm, estimate)
  if refusal then return refusal end
end

redis.call('SET', KEYS[1], ARGV[2], 'PX', lease)
for _, s in ipairs(scopes) do
  if s.concurrency >= 0 then
    redis.call('ZADD', s.inflight, now + lease, ARGV[1])
    redis.call('PEXPIRE', s.inflight, lease)
  end
  if s.rpm >= 0 then save(s.rate, level(s.rate, s.rpm, s.burst) - minute, s.rpm, s.burst) end
  if s.tpm >= 0 then save(s.tokens, level(s.tokens, s.tpm, s.tpm) - estimate * minute, s.tpm, s.tpm) end
end
return { '', 0 }
