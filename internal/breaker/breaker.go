// Package breaker implements a circuit breaker that stops calling a dependency
// once it has failed repeatedly, then probes it with one call at a time.
package breaker

import (
	"errors"
	"sync"
	"time"
)

// ErrOpen is returned by Acquire while calls are being rejected.
var ErrOpen = errors.New("circuit breaker is open")

// State is the current mode of a Breaker.
type State string

const (
	Closed   State = "closed"
	Open     State = "open"
	HalfOpen State = "half-open"
)

// Outcome is how a permitted call ended.
type Outcome int

const (
	Success Outcome = iota
	Failure
	// Ignored means the call says nothing about the dependency's health, for
	// example because the client disconnected.
	Ignored
)

// Breaker is safe for concurrent use.
type Breaker struct {
	maxFailures int
	cooldown    time.Duration
	onChange    func(from, to State)

	mu       sync.Mutex
	state    State
	failures int
	openedAt time.Time
	probing  bool
	// generation increases on every state change, so that slow calls started
	// in an earlier state cannot affect the current one.
	generation uint64
}

// New returns a closed breaker that opens after maxFailures consecutive
// failures and allows a probe after cooldown. onChange may be nil.
func New(maxFailures int, cooldown time.Duration, onChange func(from, to State)) *Breaker {
	if onChange == nil {
		onChange = func(State, State) {}
	}
	return &Breaker{
		maxFailures: maxFailures,
		cooldown:    cooldown,
		onChange:    onChange,
		state:       Closed,
	}
}

// Acquire asks permission to make a call. When it returns a nil error, the
// caller must report the outcome through the returned function exactly once.
func (b *Breaker) Acquire() (func(Outcome), error) {
	b.mu.Lock()
	from := b.state
	if b.state == Open && time.Since(b.openedAt) >= b.cooldown {
		b.transition(HalfOpen)
	}
	allowed := b.state == Closed || (b.state == HalfOpen && !b.probing)
	if allowed && b.state == HalfOpen {
		b.probing = true
	}
	to, generation := b.state, b.generation
	b.mu.Unlock()

	b.notify(from, to)
	if !allowed {
		return nil, ErrOpen
	}
	return func(o Outcome) { b.report(generation, o) }, nil
}

// State returns the current state.
func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

func (b *Breaker) report(generation uint64, outcome Outcome) {
	b.mu.Lock()
	if generation != b.generation {
		b.mu.Unlock()
		return
	}
	from := b.state
	switch outcome {
	case Success:
		b.failures = 0
		if b.state == HalfOpen {
			b.transition(Closed)
		}
	case Failure:
		b.failures++
		if b.state == HalfOpen || b.failures >= b.maxFailures {
			b.transition(Open)
		}
	case Ignored:
		b.probing = false
	}
	to := b.state
	b.mu.Unlock()
	b.notify(from, to)
}

// transition must be called with the lock held.
func (b *Breaker) transition(to State) {
	b.state = to
	b.generation++
	b.failures = 0
	b.probing = false
	if to == Open {
		b.openedAt = time.Now()
	}
}

func (b *Breaker) notify(from, to State) {
	if from != to {
		b.onChange(from, to)
	}
}
