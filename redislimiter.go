package main
import (
	 "context"
    "github.com/redis/go-redis/v9"
	"time"
)
type RedisRateLimiter struct{
	client *redis.Client
capacity float64
refillRate float64
}
func NewRedisRateLimiter( capacity float64 , refillRate float64) *RedisRateLimiter{
	client := redis.NewClient(&redis.Options{
    Addr: "localhost:6379",
})
return &RedisRateLimiter{
    client:     client,
    capacity:   capacity,
    refillRate: refillRate,
}
}
func (rl *RedisRateLimiter) Allow(ctx context.Context, userID string) bool {
	script := redis.NewScript (`local key = KEYS[1]
    local capacity = tonumber(ARGV[1])
    local refill_rate = tonumber(ARGV[2])
    local now = tonumber(ARGV[3])
    
    local state = redis.call('HMGET', key, 'tokens', 'last_refill')
    local tokens = tonumber(state[1]) or capacity
    local last_refill = tonumber(state[2]) or now
    
    local elapsed = (now - last_refill) / 1000.0
    local new_tokens = math.min(capacity, tokens + elapsed * refill_rate)
    
    if new_tokens >= 1 then
        redis.call('HMSET', key, 'tokens', new_tokens - 1, 'last_refill', now)
        redis.call('PEXPIRE', key, 60000)
        return 1
    end
    return 0
`)
	now := time.Now().UnixMilli()
result, err := script.Run(ctx, rl.client, []string{"ratelimit:" + userID}, rl.capacity, rl.refillRate, now).Int()
if err != nil {
    return true
}
return result == 1
}
    

