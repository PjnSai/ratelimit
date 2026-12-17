-- Fixed window: one string counter per client, expiring at the window's end.
-- KEYS[1] counter key
-- ARGV[1] limit
-- ARGV[2] window in milliseconds
-- Returns {allowed, remaining, retry_after_ms, reset_ms}.
local key = KEYS[1]
local limit = tonumber(ARGV[1])
local window = tonumber(ARGV[2]) * 1000

local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000000 + tonumber(t[2])
local reset = (now - now % window + window) / 1000

-- The key's expiry says which window its count belongs to. An earlier expiry
-- is last window's key, still visible because Redis judges expiry by the time
-- the script started. A later one means the clock stepped back, so the count
-- and its window are kept rather than handing out a fresh allowance.
local count = 0
local expires = redis.call('PEXPIRETIME', key)
if expires >= reset then
  count = tonumber(redis.call('GET', key)) or 0
  reset = expires
end

if count < limit then
  count = count + 1
  redis.call('SET', key, count, 'PXAT', reset)
  return {1, limit - count, 0, reset}
end
return {0, 0, math.ceil(reset - now / 1000), reset}
