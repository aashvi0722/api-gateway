package budget

import (
	"context"
	"errors"
	"math"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/redis/go-redis/v9"
)

// forEachLedger runs a test against every kind of store.
func forEachLedger(t *testing.T, test func(t *testing.T, l *Ledger)) {
	t.Run("memory", func(t *testing.T) { test(t, NewMemoryLedger()) })
	t.Run("redis", func(t *testing.T) {
		addr := os.Getenv("TEST_REDIS_ADDR")
		if addr == "" {
			t.Skip("TEST_REDIS_ADDR is not set")
		}
		client := redis.NewClient(&redis.Options{Addr: addr, DB: 14})
		t.Cleanup(func() { _ = client.Close() })
		if err := client.FlushDB(context.Background()).Err(); err != nil {
			t.Fatal(err)
		}
		test(t, NewRedisLedger(client))
	})
}

func used(t *testing.T, l *Ledger, id string, p Period) Amount {
	t.Helper()
	a, _, err := l.Used(context.Background(), id, p)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestReserveAndSettle(t *testing.T) {
	forEachLedger(t, func(t *testing.T, l *Ledger) {
		ctx := context.Background()
		limit := Limit{Tokens: 100, USD: 1, Period: Day}
		r, err := l.Reserve(ctx, "a", limit, Amount{80, NanoUSD(0.5)})
		if err != nil {
			t.Fatal(err)
		}
		var exceeded *ExceededError
		if _, err := l.Reserve(ctx, "a", limit, Amount{21, 0}); !errors.As(err, &exceeded) {
			t.Fatalf("err = %v, want tokens exceeded", err)
		}
		if msg := exceeded.Error(); !strings.Contains(msg, "only 20 of the 100") {
			t.Errorf("message = %q", msg)
		}
		if _, err := l.Reserve(ctx, "a", limit, Amount{1, NanoUSD(0.51)}); !errors.As(err, &exceeded) || !strings.Contains(err.Error(), "$0.5000 of the $1.00") {
			t.Fatalf("err = %v, want money exceeded", err)
		}
		if _, err := l.Reserve(ctx, "b", limit, Amount{100, NanoUSD(1)}); err != nil {
			t.Errorf("another key could not use its full budget: %v", err)
		}
		if err := r.Settle(ctx, Amount{30, 7}); err != nil {
			t.Fatal(err)
		}
		if got := used(t, l, "a", Day); got != (Amount{30, 7}) {
			t.Errorf("used = %+v, want the settled amount", got)
		}
		if _, err := l.Reserve(ctx, "a", limit, Amount{70, 0}); err != nil {
			t.Errorf("the exact rest of the budget was refused: %v", err)
		}
	})
}

func TestParallelRequestsCannotOverspend(t *testing.T) {
	forEachLedger(t, func(t *testing.T, l *Ledger) {
		var accepted atomic.Int64
		var wg sync.WaitGroup
		for range 200 {
			wg.Go(func() {
				if _, err := l.Reserve(context.Background(), "a", Limit{Tokens: 100, Period: Month}, Amount{10, 0}); err == nil {
					accepted.Add(1)
				}
			})
		}
		wg.Wait()
		if n := accepted.Load(); n != 10 {
			t.Errorf("%d requests accepted, want exactly 10", n)
		}
	})
}

func TestSettlesAfterClientLeft(t *testing.T) {
	forEachLedger(t, func(t *testing.T, l *Ledger) {
		ctx, cancel := context.WithCancel(context.Background())
		r, err := l.Reserve(ctx, "a", Limit{Tokens: 100, Period: Day}, Amount{50, 0})
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		if err := r.Settle(ctx, Amount{60, 0}); err != nil {
			t.Fatal(err)
		}
		if got := used(t, l, "a", Day); got.Tokens != 60 {
			t.Errorf("used = %+v, want 60 tokens", got)
		}
	})
}

func TestBudgetStartsAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // Starts at midnight UTC on 2000-01-01.
		l := NewMemoryLedger()
		limit := Limit{Tokens: 10, Period: Day}
		time.Sleep(24*time.Hour - time.Second)
		late, err := l.Reserve(t.Context(), "a", limit, Amount{10, 0})
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		if _, err := l.Reserve(t.Context(), "a", limit, Amount{10, 0}); err != nil {
			t.Fatalf("the new day did not bring a new budget: %v", err)
		}
		// A request that ran past midnight belongs to the day it started.
		if err := late.Settle(t.Context(), Amount{4, 0}); err != nil {
			t.Fatal(err)
		}
		if got := used(t, l, "a", Day); got.Tokens != 10 {
			t.Errorf("today's use = %+v, want 10", got)
		}
		time.Sleep(72 * time.Hour)
		_, _ = l.Reserve(t.Context(), "b", limit, Amount{1, 0})
		if n := len(l.store.(*memory).entries); n != 1 {
			t.Errorf("%d entries kept, want old ones removed", n)
		}
	})
}

func TestWindow(t *testing.T) {
	now := time.Date(2026, 12, 31, 23, 30, 0, 0, time.FixedZone("IST", 5*3600+1800)) // 18:00 UTC.
	for period, want := range map[Period]string{Day: "2026-12-31 2027-01-01", Month: "2026-12 2027-01-01"} {
		name, ends := period.window(now)
		if got := name + " " + ends.Format(time.DateOnly); got != want {
			t.Errorf("%s: got %s, want %s", period, got, want)
		}
	}
}

func TestLimitValidate(t *testing.T) {
	for _, l := range []Limit{{}, {Tokens: 1}, {Tokens: -1, Period: Day}, {USD: math.NaN(), Period: Day}, {Period: Day}, {Tokens: 1, Period: "week"}} {
		if l.Validate() == nil {
			t.Errorf("%+v was accepted", l)
		}
	}
	if err := (Limit{USD: 0.01, Period: Month}).Validate(); err != nil {
		t.Error(err)
	}
}
