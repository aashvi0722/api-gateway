package ratelimit

import (
	"context"
	"math"
	"sync"
	"time"
)

const (
	defaultMaxKeys = 100_000
	sweepInterval  = time.Minute
	evictionSample = 8
)

// Memory is a Limiter for a single gateway instance. Its memory use is bounded.
type Memory struct {
	maxKeys int

	mu        sync.Mutex
	buckets   map[string]bucket
	lastSweep time.Time
}

type bucket struct {
	tokens  float64
	updated time.Time
	// fullAt is when the bucket will have refilled and can be forgotten.
	fullAt time.Time
}

// NewMemory returns an in-memory limiter.
func NewMemory() *Memory {
	return &Memory{
		maxKeys:   defaultMaxKeys,
		buckets:   make(map[string]bucket),
		lastSweep: time.Now(),
	}
}

// Allow never returns an error.
func (m *Memory) Allow(_ context.Context, key string, limit Limit) (Decision, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now()
	m.sweep(now)

	b, exists := m.buckets[key]
	if !exists {
		if len(m.buckets) >= m.maxKeys {
			m.evictOne()
		}
		b = bucket{tokens: float64(limit.Capacity), updated: now}
	}
	refill := now.Sub(b.updated).Seconds() * limit.RefillPerSecond
	b.tokens = math.Min(float64(limit.Capacity), b.tokens+refill)
	b.updated = now
	b.fullAt = now.Add(limit.timeToFull())

	var d Decision
	if b.tokens >= 1 {
		b.tokens--
		d = Decision{Allowed: true, Remaining: int(b.tokens)}
	} else {
		d = Decision{RetryAfter: seconds((1 - b.tokens) / limit.RefillPerSecond)}
	}
	m.buckets[key] = b
	return d, nil
}

// sweep forgets buckets that have had time to refill completely.
func (m *Memory) sweep(now time.Time) {
	if now.Sub(m.lastSweep) < sweepInterval {
		return
	}
	m.lastSweep = now
	for key, b := range m.buckets {
		if !now.Before(b.fullAt) {
			delete(m.buckets, key)
		}
	}
}

// evictOne drops the least recently used of a small random sample, which keeps
// the cost constant when a flood of new clients fills the map.
func (m *Memory) evictOne() {
	var oldestKey string
	var oldest time.Time
	seen := 0
	for key, b := range m.buckets {
		if seen == 0 || b.updated.Before(oldest) {
			oldestKey, oldest = key, b.updated
		}
		if seen++; seen == evictionSample {
			break
		}
	}
	delete(m.buckets, oldestKey)
}
