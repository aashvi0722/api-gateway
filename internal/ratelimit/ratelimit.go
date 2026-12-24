// Package ratelimit implements token-bucket rate limiting, shared between
// gateway instances through Redis or kept in local memory.
package ratelimit

import (
	"context"
	"errors"
	"math"
	"time"
)

// ErrUnavailable means no decision could be made and the request must be refused.
var ErrUnavailable = errors.New("rate limiter unavailable")

// Limit describes a token bucket.
type Limit struct {
	// Capacity is the largest burst allowed.
	Capacity int `yaml:"capacity"`
	// RefillPerSecond is the sustained request rate.
	RefillPerSecond float64 `yaml:"refill_per_second"`
}

// Validate keeps limits within a range that is useful and cannot overflow.
func (l Limit) Validate() error {
	if l.Capacity < 1 || l.Capacity > 1e6 {
		return errors.New("capacity must be between 1 and 1000000")
	}
	// Written this way round so that NaN is refused as well.
	if !(l.RefillPerSecond >= 0.001 && l.RefillPerSecond <= 1e6) {
		return errors.New("refill_per_second must be between 0.001 and 1000000")
	}
	return nil
}

// Decision is the result of a rate limit check.
type Decision struct {
	Allowed   bool
	Remaining int
	// RetryAfter is how long to wait for the next token. Zero when allowed.
	RetryAfter time.Duration
}

// Limiter decides whether the client identified by key may proceed.
type Limiter interface {
	Allow(ctx context.Context, key string, limit Limit) (Decision, error)
}

// timeToFull is how long an empty bucket takes to refill. After that long
// without use, a bucket is the same as a new one and can be forgotten.
func (l Limit) timeToFull() time.Duration {
	return seconds(float64(l.Capacity) / l.RefillPerSecond)
}

// seconds converts to a Duration, rounding up to a whole millisecond.
func seconds(s float64) time.Duration {
	return time.Duration(math.Ceil(s*1000)) * time.Millisecond
}
