package ratelimit

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func allow(t *testing.T, l Limiter, key string) Decision {
	t.Helper()
	d, err := l.Allow(context.Background(), key)
	if err != nil {
		t.Fatalf("Allow: %v", err)
	}
	return d
}

func TestMemoryBurstThenRefill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewMemory(Limit{Capacity: 3, RefillPerSecond: 2})
		for want := 2; want >= 0; want-- {
			if d := allow(t, m, "a"); !d.Allowed || d.Remaining != want {
				t.Fatalf("got %+v, want allowed with %d remaining", d, want)
			}
		}
		if d := allow(t, m, "a"); d.Allowed || d.RetryAfter != 500*time.Millisecond {
			t.Fatalf("got %+v, want refused for 500ms", d)
		}
		if !allow(t, m, "b").Allowed {
			t.Fatal("one client used up another's allowance")
		}
		time.Sleep(500 * time.Millisecond)
		if !allow(t, m, "a").Allowed {
			t.Fatal("refused after the promised wait")
		}
	})
}

// The first version rounded tokens down on every request, which made a steady
// client lose allowance it had earned.
func TestMemoryKeepsFractionalTokens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewMemory(Limit{Capacity: 1, RefillPerSecond: 1})
		allow(t, m, "a")
		for range 3 {
			time.Sleep(300 * time.Millisecond)
			if allow(t, m, "a").Allowed {
				t.Fatal("allowed too early")
			}
		}
		time.Sleep(101 * time.Millisecond) // The extra 1ms absorbs float rounding.
		if !allow(t, m, "a").Allowed {
			t.Fatal("earned tokens were lost")
		}
	})
}

func TestMemoryIsBounded(t *testing.T) {
	m := NewMemory(Limit{Capacity: 1, RefillPerSecond: 1})
	m.maxKeys = 100
	for i := range 1000 {
		allow(t, m, fmt.Sprint(i))
	}
	if len(m.buckets) > 100 {
		t.Fatalf("%d buckets kept, want at most 100", len(m.buckets))
	}
}

func TestMemoryForgetsIdleClients(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewMemory(Limit{Capacity: 10, RefillPerSecond: 1})
		for i := range 50 {
			allow(t, m, fmt.Sprint(i))
		}
		time.Sleep(2 * minSweepInterval)
		allow(t, m, "new")
		if len(m.buckets) != 1 {
			t.Fatalf("%d buckets kept, want 1", len(m.buckets))
		}
	})
}

func TestMemoryConcurrentUse(t *testing.T) {
	m := NewMemory(Limit{Capacity: 100, RefillPerSecond: 0.001})
	if n := countAllowed(m, 500); n != 100 {
		t.Fatalf("%d allowed, want exactly 100", n)
	}
}

func countAllowed(l Limiter, requests int) int64 {
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for range requests {
		wg.Go(func() {
			if d, err := l.Allow(context.Background(), "same"); err == nil && d.Allowed {
				allowed.Add(1)
			}
		})
	}
	wg.Wait()
	return allowed.Load()
}
