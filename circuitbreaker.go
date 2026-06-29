package main 
 import (
    "sync"
    "time"
)
 type CircuitBreaker struct{
	failures int
maxFailures int
state string
lastFailure time.Time
cooldown time.Duration
mu sync.Mutex
 }
 func NewCircuitBreaker(maxFailures int, cooldown time.Duration) *CircuitBreaker {
    return &CircuitBreaker{
        maxFailures: maxFailures,
        cooldown:    cooldown,
        state:       "closed",
    }
}
func (cb *CircuitBreaker) Allow() bool {
    cb.mu.Lock()
    defer cb.mu.Unlock()

    if cb.state == "open" {
        if time.Since(cb.lastFailure) > cb.cooldown {
            cb.state = "half-open"
            return true
        }
        return false
    }
    return true
}
func (cb *CircuitBreaker) RecordFailure() {
    cb.mu.Lock()
    defer cb.mu.Unlock()

    cb.failures++
    if cb.failures >= cb.maxFailures {
        cb.state = "open"
        cb.lastFailure = time.Now()
    }
}

func (cb *CircuitBreaker) RecordSuccess() {
    cb.mu.Lock()
    defer cb.mu.Unlock()

    cb.state = "closed"
    cb.failures = 0
}