package ratelimit

import (
	"context"

	"github.com/aashvi0722/api-gateway/internal/breaker"
)

// FailurePolicy is what to do with requests while the shared limiter is down.
type FailurePolicy string

const (
	// FailLocal limits each gateway instance on its own.
	FailLocal FailurePolicy = "local"
	// FailDeny refuses all requests.
	FailDeny FailurePolicy = "deny"
)

// Failover uses a shared limiter while it is healthy and applies a
// FailurePolicy while it is not. A circuit breaker keeps an outage of the
// shared limiter from slowing down every request.
type Failover struct {
	shared  Limiter
	local   Limiter
	policy  FailurePolicy
	breaker *breaker.Breaker
}

func NewFailover(shared, local Limiter, policy FailurePolicy, b *breaker.Breaker) *Failover {
	return &Failover{shared: shared, local: local, policy: policy, breaker: b}
}

// Shared reports whether the shared limiter is in use.
func (f *Failover) Shared() bool {
	return f.breaker.State() == breaker.Closed
}

func (f *Failover) Allow(ctx context.Context, key string, limit Limit) (Decision, error) {
	if done, err := f.breaker.Acquire(); err == nil {
		decision, err := f.shared.Allow(ctx, key, limit)
		if err == nil {
			done(breaker.Success)
			return decision, nil
		}
		done(breaker.Failure)
	}
	if f.policy == FailDeny {
		return Decision{}, ErrUnavailable
	}
	return f.local.Allow(ctx, key, limit)
}
