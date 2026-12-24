package ratelimit

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

const keyPrefix = "gateway:ratelimit:"

// tokenBucket runs atomically inside Redis. It uses the Redis clock, so gateway
// instances with different clocks still agree. It returns whether the request
// is allowed, the whole tokens left, and the milliseconds until the next token.
var tokenBucket = redis.NewScript(`
local capacity = tonumber(ARGV[1])
local refill_per_ms = tonumber(ARGV[2]) / 1000
local ttl_ms = tonumber(ARGV[3])

local time = redis.call('TIME')
local now = tonumber(time[1]) * 1000 + math.floor(tonumber(time[2]) / 1000)

local bucket = redis.call('HMGET', KEYS[1], 'tokens', 'updated')
local tokens = tonumber(bucket[1]) or capacity
local updated = tonumber(bucket[2]) or now

tokens = math.min(capacity, tokens + math.max(0, now - updated) * refill_per_ms)

if tokens < 1 then
  return {0, 0, math.ceil((1 - tokens) / refill_per_ms)}
end

tokens = tokens - 1
redis.call('HSET', KEYS[1], 'tokens', tokens, 'updated', now)
redis.call('PEXPIRE', KEYS[1], ttl_ms)
return {1, math.floor(tokens), 0}
`)

// Redis is a Limiter whose buckets are shared by every gateway instance.
type Redis struct {
	client  redis.Scripter
	limit   Limit
	timeout time.Duration
}

// NewRedis returns a limiter that waits at most timeout for each decision.
func NewRedis(client redis.Scripter, limit Limit, timeout time.Duration) *Redis {
	return &Redis{client: client, limit: limit, timeout: timeout}
}

func (r *Redis) Allow(ctx context.Context, key string) (Decision, error) {
	// A client that disconnects must not look like a Redis failure.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.timeout)
	defer cancel()

	reply, err := tokenBucket.Run(ctx, r.client, []string{keyPrefix + key},
		r.limit.Capacity,
		r.limit.RefillPerSecond,
		r.limit.timeToFull().Milliseconds(),
	).Int64Slice()
	if err != nil {
		return Decision{}, fmt.Errorf("redis rate limit: %w", err)
	}
	if len(reply) != 3 {
		return Decision{}, fmt.Errorf("redis rate limit: unexpected reply %v", reply)
	}
	return Decision{
		Allowed:    reply[0] == 1,
		Remaining:  int(reply[1]),
		RetryAfter: time.Duration(reply[2]) * time.Millisecond,
	}, nil
}
