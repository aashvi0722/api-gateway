package ratelimit

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aashvi0722/api-gateway/internal/breaker"
)

type fakeLimiter struct {
	err   error
	calls int
}

func (f *fakeLimiter) Allow(context.Context, string) (Decision, error) {
	f.calls++
	return Decision{Allowed: true, Remaining: 99}, f.err
}

func TestFailoverUsesLocalLimitDuringOutageThenRecovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shared := &fakeLimiter{err: errors.New("down")}
		local := NewMemory(Limit{Capacity: 5, RefillPerSecond: 0.001})
		f := NewFailover(shared, local, FailLocal, breaker.New(2, time.Second, nil))

		allowed := 0
		for range 20 {
			if allow(t, f, "a").Allowed {
				allowed++
			}
		}
		if allowed != 5 {
			t.Errorf("%d allowed during the outage, want the local limit of 5", allowed)
		}
		if shared.calls != 2 {
			t.Errorf("shared limiter called %d times, want 2 before the breaker opened", shared.calls)
		}

		shared.err = nil
		time.Sleep(time.Second)
		if d := allow(t, f, "a"); d.Remaining != 99 {
			t.Errorf("got %+v, want the shared limiter to be used again", d)
		}
	})
}

func TestFailoverDeny(t *testing.T) {
	shared := &fakeLimiter{err: errors.New("down")}
	f := NewFailover(shared, nil, FailDeny, breaker.New(1, time.Minute, nil))
	for range 3 {
		if _, err := f.Allow(context.Background(), "a"); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
	}
}
