// Package budget limits how many AI tokens, and how much money, each API key can
// use per day or month.
//
// The cost of a request is only known once it has finished. So the most it could
// cost is reserved first, and corrected afterwards. That way, many requests sent
// at the same time cannot spend the same remaining budget.
package budget

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"
)

// Period is how often a budget starts again. Periods follow UTC.
type Period string

const (
	Day   Period = "day"
	Month Period = "month"
)

// window returns the name of the period that contains now, and when it ends.
func (p Period) window(now time.Time) (string, time.Time) {
	now = now.UTC()
	year, month, day := now.Date()
	if p == Month {
		return now.Format("2006-01"), time.Date(year, month+1, 1, 0, 0, 0, 0, time.UTC)
	}
	return now.Format("2006-01-02"), time.Date(year, month, day+1, 0, 0, 0, 0, time.UTC)
}

// Limit is the most that may be used in one period. Zero means that tokens or
// money are not limited, but at least one of them must be.
type Limit struct {
	Tokens int64   `yaml:"tokens,omitempty"`
	USD    float64 `yaml:"usd,omitempty"`
	Period Period  `yaml:"period"`
}

func (l Limit) Validate() error {
	switch {
	case l.Period != Day && l.Period != Month:
		return errors.New("period must be day or month")
	case l.Tokens < 0 || l.Tokens > 1e12:
		return errors.New("tokens must be between 0 and 1000000000000")
	case !(l.USD >= 0 && l.USD <= 1e6): // Written this way round to refuse NaN.
		return errors.New("usd must be between 0 and 1000000")
	case l.Tokens == 0 && l.USD == 0:
		return errors.New("tokens or usd must be set")
	}
	return nil
}

// Amount is something used or reserved. Money is counted in whole billionths of a
// dollar, because adding up many small fractions would lose accuracy.
type Amount struct {
	Tokens  int64
	NanoUSD int64
}

// NanoUSD converts dollars, rounding up.
func NanoUSD(usd float64) int64 { return int64(math.Ceil(usd * 1e9)) }

// USD returns the money in dollars.
func (a Amount) USD() float64 { return float64(a.NanoUSD) / 1e9 }

func (a Amount) minus(b Amount) Amount {
	return Amount{a.Tokens - b.Tokens, a.NanoUSD - b.NanoUSD}
}

// fits reports whether adding more to used stays within the limit.
func (l Limit) fits(used, more Amount) bool {
	return (l.Tokens == 0 || used.Tokens+more.Tokens <= l.Tokens) &&
		(l.USD == 0 || used.NanoUSD+more.NanoUSD <= NanoUSD(l.USD))
}

// store keeps the amounts used. Implementations must be safe for concurrent use.
type store interface {
	// reserve adds more unless that would exceed the limit, as one atomic step.
	// It returns what was used before.
	reserve(ctx context.Context, key string, limit Limit, more Amount, expires time.Time) (used Amount, ok bool, err error)
	add(ctx context.Context, key string, more Amount, expires time.Time) error
	get(ctx context.Context, key string) (Amount, error)
}

// Ledger records what each API key has used.
type Ledger struct {
	store store
}

// keepAfterEnd lets requests that run past the end of a period still be settled.
const keepAfterEnd = 24 * time.Hour

func entry(id string, period Period, now time.Time) (key string, ends time.Time) {
	name, ends := period.window(now)
	return "gateway:budget:" + id + ":" + name, ends
}

// ExceededError means that a request does not fit in the budget.
type ExceededError struct {
	Limit    Limit
	Used     Amount
	Reserved Amount // What the request asked for.
	Resets   time.Time
}

func (e *ExceededError) Error() string {
	if e.Limit.Tokens > 0 && e.Used.Tokens+e.Reserved.Tokens > e.Limit.Tokens {
		return fmt.Sprintf("This request could use %d tokens, but only %d of the %d for this %s are left.",
			e.Reserved.Tokens, max(0, e.Limit.Tokens-e.Used.Tokens), e.Limit.Tokens, e.Limit.Period)
	}
	return fmt.Sprintf("This request could cost $%.4f, but only $%.4f of the $%.2f for this %s are left.",
		e.Reserved.USD(), max(0, e.Limit.USD-e.Used.USD()), e.Limit.USD, e.Limit.Period)
}

// Reservation is a part of a budget that is held for one request.
type Reservation struct {
	ledger   *Ledger
	key      string
	expires  time.Time
	reserved Amount
}

// Reserve holds amount for a request, or returns an *ExceededError.
func (l *Ledger) Reserve(ctx context.Context, id string, limit Limit, amount Amount) (*Reservation, error) {
	key, ends := entry(id, limit.Period, time.Now())
	expires := ends.Add(keepAfterEnd)
	used, ok, err := l.store.reserve(ctx, key, limit, amount, expires)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, &ExceededError{Limit: limit, Used: used, Reserved: amount, Resets: ends}
	}
	return &Reservation{ledger: l, key: key, expires: expires, reserved: amount}, nil
}

// Settle replaces the reserved amount with what was really used. It is called
// once. If it fails, the full reservation stays counted.
func (r *Reservation) Settle(ctx context.Context, actual Amount) error {
	return r.ledger.store.add(ctx, r.key, actual.minus(r.reserved), r.expires)
}

// Used returns what a key has used in the current period, and when that ends.
func (l *Ledger) Used(ctx context.Context, id string, period Period) (Amount, time.Time, error) {
	key, ends := entry(id, period, time.Now())
	used, err := l.store.get(ctx, key)
	return used, ends, err
}
