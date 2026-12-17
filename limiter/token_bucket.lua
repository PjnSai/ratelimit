-- Token bucket: one hash per client with the token count and when it was last
-- updated. Tokens come back at rate per period, up to burst.
-- KEYS[1] bucket key
-- ARGV[1] burst
-- ARGV[2] rate
-- ARGV[3] period in milliseconds
-- Returns {allowed, remaining, retry_after_ms, reset_ms}.
local key = KEYS[1]
local burst = tonumber(ARGV[1])
local rate = tonumber(ARGV[2])
local us_per_token = tonumber(ARGV[3]) * 1000 / rate

local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000000 + tonumber(t[2])

local state = redis.call('HMGET', key, 'tokens', 'ts')
local tokens = tonumber(state[1])
local ts = tonumber(state[2])
if tokens == nil or ts == nil then
  -- A missing key is a new client or a bucket that expired full.
  tokens = burst
else
  -- max() stops the count going down if Redis's clock steps back.
  tokens = math.min(burst, tokens + math.max(0, now - ts) / us_per_token)
end
-- Fixed precision of a millionth of a token, so floating point error can't
-- leave 0.9999999999 where the maths gives 1, or build up across updates.
tokens = math.floor(tokens * 1000000 + 0.5) / 1000000

local allowed = 0
local retry = 0
if tokens >= 1 then
  tokens = tokens - 1
  allowed = 1
else
  retry = (1 - tokens) * us_per_token
end

-- Once the bucket is full again the key holds nothing a new one wouldn't.
local full_in = (burst - tokens) * us_per_token
redis.call('HSET', key, 'tokens', tokens, 'ts', now)
redis.call('PEXPIRE', key, math.max(1, math.ceil(full_in / 1000)))

return {allowed, math.floor(tokens), math.ceil(retry / 1000), math.ceil((now + full_in) / 1000)}
