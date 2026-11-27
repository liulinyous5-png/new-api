local clock = redis.call('TIME')
local now = tonumber(clock[1]) * 1000 + math.floor(tonumber(clock[2]) / 1000)
local skipped = 0
local values = redis.call('HGETALL', KEYS[2])
for i = 1, #values, 2 do
  if tonumber(values[i]) > math.floor(now / 1000) - 60 then skipped = skipped + tonumber(values[i+1]) end
end
local result = {redis.call('ZCOUNT', KEYS[1], '(' .. (now - 60000), '+inf'), skipped}
for i = 3, #KEYS do
  table.insert(result, redis.call('ZCOUNT', KEYS[i], '(' .. (now - 60000), '+inf'))
end
return result
