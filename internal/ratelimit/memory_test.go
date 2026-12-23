package ratelimit

import (
	"context"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func allow(t *testing.T, l Limiter, key string, limit Limit) Decision {
	t.Helper()
	d, err := l.Allow(context.Background(), key, limit)
	if err != nil {
		t.Fatalf("Allow: %v", err)
	}
	return d
}

func TestMemoryBurstThenRefill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limit := Limit{Capacity: 3, RefillPerSecond: 2}
		m := NewMemory()
		for want := 2; want >= 0; want-- {
			if d := allow(t, m, "a", limit); !d.Allowed || d.Remaining != want {
				t.Fatalf("got %+v, want allowed with %d remaining", d, want)
			}
		}
		if d := allow(t, m, "a", limit); d.Allowed || d.RetryAfter != 500*time.Millisecond {
			t.Fatalf("got %+v, want refused for 500ms", d)
		}
		if !allow(t, m, "b", limit).Allowed {
			t.Fatal("one client used up another's allowance")
		}
		time.Sleep(500 * time.Millisecond)
		if !allow(t, m, "a", limit).Allowed {
			t.Fatal("refused after the promised wait")
		}
	})
}

// The first version rounded tokens down on every request, which made a steady
// client lose allowance it had earned.
func TestMemoryKeepsFractionalTokens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limit := Limit{Capacity: 1, RefillPerSecond: 1}
		m := NewMemory()
		allow(t, m, "a", limit)
		for range 3 {
			time.Sleep(300 * time.Millisecond)
			if allow(t, m, "a", limit).Allowed {
				t.Fatal("allowed too early")
			}
		}
		time.Sleep(101 * time.Millisecond) // The extra 1ms absorbs float rounding.
		if !allow(t, m, "a", limit).Allowed {
			t.Fatal("earned tokens were lost")
		}
	})
}

func TestMemoryIsBounded(t *testing.T) {
	limit := Limit{Capacity: 1, RefillPerSecond: 1}
	m := NewMemory()
	m.maxKeys = 100
	for i := range 1000 {
		allow(t, m, fmt.Sprint(i), limit)
	}
	if len(m.buckets) > 100 {
		t.Fatalf("%d buckets kept, want at most 100", len(m.buckets))
	}
}

func TestMemoryForgetsIdleClients(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limit := Limit{Capacity: 10, RefillPerSecond: 1}
		m := NewMemory()
		for i := range 50 {
			allow(t, m, fmt.Sprint(i), limit)
		}
		time.Sleep(2 * sweepInterval)
		allow(t, m, "new", limit)
		if len(m.buckets) != 1 {
			t.Fatalf("%d buckets kept, want 1", len(m.buckets))
		}
	})
}

func TestMemoryConcurrentUse(t *testing.T) {
	limit := Limit{Capacity: 100, RefillPerSecond: 0.001}
	m := NewMemory()
	if n := countAllowed(m, limit, 500); n != 100 {
		t.Fatalf("%d allowed, want exactly 100", n)
	}
}

func countAllowed(l Limiter, limit Limit, requests int) int64 {
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for range requests {
		wg.Go(func() {
			if d, err := l.Allow(context.Background(), "same", limit); err == nil && d.Allowed {
				allowed.Add(1)
			}
		})
	}
	wg.Wait()
	return allowed.Load()
}

func TestMemoryLimitsCanDifferPerKey(t *testing.T) {
	m := NewMemory()
	small, large := Limit{Capacity: 1, RefillPerSecond: 0.001}, Limit{Capacity: 3, RefillPerSecond: 0.001}
	for i, want := range []bool{true, false, false} {
		if got := allow(t, m, "small", small).Allowed; got != want {
			t.Errorf("small request %d: allowed = %v, want %v", i, got, want)
		}
		if !allow(t, m, "large", large).Allowed {
			t.Errorf("large request %d was refused", i)
		}
	}
	// Lowering a limit takes effect at once, even on a full bucket.
	allow(t, m, "lowered", large)
	if d := allow(t, m, "lowered", small); d.Remaining != 0 {
		t.Errorf("%d remaining after lowering the limit, want 0", d.Remaining)
	}
}

func TestLimitValidate(t *testing.T) {
	for _, l := range []Limit{{0, 1}, {-1, 1}, {2e6, 1}, {1, 0}, {1, -1}, {1, math.NaN()}, {1, math.Inf(1)}} {
		if l.Validate() == nil {
			t.Errorf("%+v was accepted", l)
		}
	}
	if err := (Limit{10, 2}).Validate(); err != nil {
		t.Error(err)
	}
}
