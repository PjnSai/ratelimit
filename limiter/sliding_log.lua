-- Sliding log: one sorted set per client holding the time of each allowed
-- request. Entries that have left the window are removed on every call.
-- KEYS[1] log key
-- ARGV[1] limit
-- ARGV[2] window in milliseconds
-- ARGV[3] random suffix, so two requests in the same microsecond stay separate
-- Returns {allowed, remaining, retry_after_ms, reset_ms}.
local key = KEYS[1]
local limit = tonumber(ARGV[1])
local window = tonumber(ARGV[2]) * 1000

local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000000 + tonumber(t[2])

redis.call('ZREMRANGEBYSCORE', key, '-inf', now - window)
local count = redis.call('ZCARD', key)

-- Denied requests aren't added, so a client can't keep itself blocked.
local allowed = 0
if count < limit then
  redis.call('ZADD', key, now, t[1] .. '.' .. t[2] .. ':' .. ARGV[3])
  redis.call('PEXPIRE', key, ARGV[2])
  count = count + 1
  allowed = 1
end

-- The next slot frees up when the oldest entry leaves the window.
local oldest = redis.call('ZRANGE', key, 0, 0, 'WITHSCORES')
local reset = tonumber(oldest[2]) + window

if allowed == 1 then
  return {1, limit - count, 0, math.ceil(reset / 1000)}
end
return {0, 0, math.ceil((reset - now) / 1000), math.ceil(reset / 1000)}
