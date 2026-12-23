package breaker

import (
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const cooldown = 10 * time.Second

func call(t *testing.T, b *Breaker, o Outcome) {
	t.Helper()
	done, err := b.Acquire()
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	done(o)
}

func wantState(t *testing.T, b *Breaker, want State) {
	t.Helper()
	if got := b.State(); got != want {
		t.Fatalf("state = %s, want %s", got, want)
	}
}

func TestOpensAfterConsecutiveFailures(t *testing.T) {
	b := New(3, cooldown, nil)
	call(t, b, Failure)
	call(t, b, Failure)
	call(t, b, Success) // Resets the count.
	call(t, b, Failure)
	call(t, b, Failure)
	wantState(t, b, Closed)
	call(t, b, Failure)
	wantState(t, b, Open)
	if _, err := b.Acquire(); !errors.Is(err, ErrOpen) {
		t.Fatalf("Acquire while open: %v, want ErrOpen", err)
	}
}

func TestIgnoredOutcomesDoNotCount(t *testing.T) {
	b := New(2, cooldown, nil)
	call(t, b, Failure)
	for range 10 {
		call(t, b, Ignored)
	}
	wantState(t, b, Closed)
	call(t, b, Failure)
	wantState(t, b, Open)
}

func TestRecovery(t *testing.T) {
	for _, tc := range []struct {
		name  string
		probe Outcome
		want  State
	}{
		{"successful probe closes", Success, Closed},
		{"failed probe reopens", Failure, Open},
		{"ignored probe allows another", Ignored, HalfOpen},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := New(1, cooldown, nil)
				call(t, b, Failure)
				time.Sleep(cooldown - time.Millisecond)
				if _, err := b.Acquire(); err == nil {
					t.Fatal("allowed a call before the cooldown ended")
				}
				time.Sleep(time.Millisecond)
				call(t, b, tc.probe)
				wantState(t, b, tc.want)
				if tc.probe == Ignored {
					call(t, b, Success)
					wantState(t, b, Closed)
				}
			})
		})
	}
}

func TestOnlyOneConcurrentProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(1, cooldown, nil)
		call(t, b, Failure)
		time.Sleep(cooldown)

		var mu sync.Mutex
		var wg sync.WaitGroup
		allowed := 0
		for range 50 {
			wg.Go(func() {
				if _, err := b.Acquire(); err == nil {
					mu.Lock()
					allowed++
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		if allowed != 1 {
			t.Fatalf("%d probes allowed, want 1", allowed)
		}
	})
}

func TestLateResultFromEarlierStateIsDiscarded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New(1, cooldown, nil)
		slow, _ := b.Acquire()
		call(t, b, Failure)
		slow(Success)
		wantState(t, b, Open)
	})
}

func TestReportsStateChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var got []State
		b := New(1, cooldown, func(_, to State) { got = append(got, to) })
		call(t, b, Failure)
		time.Sleep(cooldown)
		call(t, b, Success)
		want := []State{Open, HalfOpen, Closed}
		if len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
			t.Fatalf("changes = %v, want %v", got, want)
		}
	})
}
