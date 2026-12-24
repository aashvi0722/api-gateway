package budget

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// redisTimeout is generous, because AI requests take seconds anyway.
const redisTimeout = time.Second

// NewRedisLedger returns a ledger that all gateway instances share.
func NewRedisLedger(client redis.Scripter) *Ledger {
	return &Ledger{&redisStore{client}}
}

type redisStore struct {
	client redis.Scripter
}

// update adds to the amounts in one atomic step. A limit of 0 is no limit. It
// returns whether the amounts fitted, and what was used before.
var update = redis.NewScript(`
local used = redis.call('HMGET', KEYS[1], 'tokens', 'nano_usd')
local tokens, nano = tonumber(used[1]) or 0, tonumber(used[2]) or 0
local max_tokens, max_nano = tonumber(ARGV[3]), tonumber(ARGV[4])
if (max_tokens > 0 and tokens + tonumber(ARGV[1]) > max_tokens) or
   (max_nano > 0 and nano + tonumber(ARGV[2]) > max_nano) then
  return {0, tokens, nano}
end
redis.call('HINCRBY', KEYS[1], 'tokens', ARGV[1])
redis.call('HINCRBY', KEYS[1], 'nano_usd', ARGV[2])
redis.call('EXPIREAT', KEYS[1], ARGV[5])
return {1, tokens, nano}
`)

var read = redis.NewScript(`
local used = redis.call('HMGET', KEYS[1], 'tokens', 'nano_usd')
return {1, tonumber(used[1]) or 0, tonumber(used[2]) or 0}
`)

func (s *redisStore) run(ctx context.Context, script *redis.Script, key string, args ...any) (Amount, bool, error) {
	// A client that disconnects must not stop its usage from being recorded.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), redisTimeout)
	defer cancel()
	reply, err := script.Run(ctx, s.client, []string{key}, args...).Int64Slice()
	if err != nil {
		return Amount{}, false, fmt.Errorf("redis budget: %w", err)
	}
	if len(reply) != 3 {
		return Amount{}, false, fmt.Errorf("redis budget: unexpected reply %v", reply)
	}
	return Amount{Tokens: reply[1], NanoUSD: reply[2]}, reply[0] == 1, nil
}

func (s *redisStore) reserve(ctx context.Context, key string, limit Limit, more Amount, expires time.Time) (Amount, bool, error) {
	return s.run(ctx, update, key, more.Tokens, more.NanoUSD, limit.Tokens, NanoUSD(limit.USD), expires.Unix())
}

func (s *redisStore) add(ctx context.Context, key string, more Amount, expires time.Time) error {
	_, _, err := s.run(ctx, update, key, more.Tokens, more.NanoUSD, 0, 0, expires.Unix())
	return err
}

func (s *redisStore) get(ctx context.Context, key string) (Amount, error) {
	used, _, err := s.run(ctx, read, key)
	return used, err
}
