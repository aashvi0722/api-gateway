package ratelimit

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// newTestRedis needs a disposable Redis at TEST_REDIS_ADDR. Database 15 is erased.
func newTestRedis(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv("TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("TEST_REDIS_ADDR is not set")
	}
	client := redis.NewClient(&redis.Options{Addr: addr, DB: 15, ContextTimeoutEnabled: true})
	t.Cleanup(func() { _ = client.Close() })
	if err := client.FlushDB(context.Background()).Err(); err != nil {
		t.Fatalf("redis: %v", err)
	}
	return client
}

func TestRedisBurstThenRefill(t *testing.T) {
	limit := Limit{Capacity: 2, RefillPerSecond: 5}
	r := NewRedis(newTestRedis(t), time.Second)
	for want := 1; want >= 0; want-- {
		if d := allow(t, r, "a", limit); !d.Allowed || d.Remaining != want {
			t.Fatalf("got %+v, want allowed with %d remaining", d, want)
		}
	}
	d := allow(t, r, "a", limit)
	if d.Allowed || d.RetryAfter <= 0 || d.RetryAfter > 200*time.Millisecond {
		t.Fatalf("got %+v, want refused for up to 200ms", d)
	}
	time.Sleep(d.RetryAfter + 20*time.Millisecond)
	if !allow(t, r, "a", limit).Allowed {
		t.Fatal("refused after the promised wait")
	}
}

func TestRedisLimitIsSharedBetweenInstances(t *testing.T) {
	client := newTestRedis(t)
	limit := Limit{Capacity: 50, RefillPerSecond: 0.001}
	first, second := NewRedis(client, 5*time.Second), NewRedis(client, 5*time.Second)
	if n := countAllowed(first, limit, 100) + countAllowed(second, limit, 100); n != 50 {
		t.Fatalf("%d allowed across two instances, want exactly 50", n)
	}
}

func TestRedisKeysExpire(t *testing.T) {
	client := newTestRedis(t)
	allow(t, NewRedis(client, time.Second), "a", Limit{Capacity: 10, RefillPerSecond: 2})
	ttl := client.PTTL(context.Background(), keyPrefix+"a").Val()
	if ttl <= 0 || ttl > 5*time.Second {
		t.Fatalf("ttl = %v, want up to 5s", ttl)
	}
}

func TestRedisIgnoresClientCancellation(t *testing.T) {
	limit := Limit{Capacity: 1, RefillPerSecond: 1}
	r := NewRedis(newTestRedis(t), time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.Allow(ctx, "a", limit); err != nil {
		t.Fatalf("a disconnected client looked like a redis failure: %v", err)
	}
}
