local clock = redis.call('TIME')
local now = tonumber(clock[1]) * 1000 + math.floor(tonumber(clock[2]) / 1000)
local limits = {tonumber(ARGV[1]), tonumber(ARGV[2])}
local id = ARGV[3]
local wait = 0
local duplicate = true
for i = 1, 2 do
  if limits[i] > 0 then
    redis.call('ZREMRANGEBYSCORE', KEYS[i], '-inf', now - 60000)
    if not redis.call('ZSCORE', KEYS[i], id) then
      duplicate = false
      local count = redis.call('ZCARD', KEYS[i])
      if count >= limits[i] then
        local oldest = redis.call('ZRANGE', KEYS[i], count - limits[i], count - limits[i], 'WITHSCORES')
        wait = math.max(wait, math.ceil((tonumber(oldest[2]) + 60000 - now) / 1000))
      end
    end
  end
end
if duplicate then return {1, 0} end
if wait > 0 then
  local second = math.floor(now / 1000)
  if redis.call('HINCRBY', KEYS[3], tostring(second), 1) == 1 then
    for _, field in ipairs(redis.call('HKEYS', KEYS[3])) do
      if tonumber(field) <= second - 60 then redis.call('HDEL', KEYS[3], field) end
    end
  end
  redis.call('PEXPIRE', KEYS[3], 61000)
  return {0, wait}
end
for i = 1, 2 do
  if limits[i] > 0 then
    redis.call('ZADD', KEYS[i], 'NX', now, id)
    redis.call('PEXPIRE', KEYS[i], 61000)
  end
end
return {1, 0}
