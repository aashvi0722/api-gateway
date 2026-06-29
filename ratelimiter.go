package main

import (
	"math"
	"sync"
	"time"
)

type TokenBucket struct {
	token      int
	lastRefill time.Time
	capacity   int
	refillRate int
}
type RateLimiter struct {
	mutex   sync.Mutex
	buckets map[string]TokenBucket
}

func NewRateLimiter() *RateLimiter {
	return &RateLimiter{

		buckets: make(map[string]TokenBucket),
	}
}
func (r1 *RateLimiter) Allow(userId string) bool {
	r1.mutex.Lock()
	defer r1.mutex.Unlock()
	bucket, exists := r1.buckets[userId]
	if !exists {
		bucket = TokenBucket{
			capacity:   10,
			refillRate: 2,
			token:      10,
			lastRefill: time.Now(),
		}
	}
	elapsed := time.Since(bucket.lastRefill).Seconds()
	tokens_now := math.Min(float64(bucket.capacity), float64(bucket.token)+elapsed*float64(bucket.refillRate))
	if tokens_now >= 1 {
		bucket.token = int(tokens_now) - 1
		bucket.lastRefill = time.Now()
		r1.buckets[userId] = bucket
		return true
	} else {
		return false
	}
}
