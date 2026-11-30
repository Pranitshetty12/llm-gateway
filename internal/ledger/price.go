package ledger

import (
	"errors"
	"math"
)

// Usage is what a provider reports as billable. Input excludes cached tokens.
type Usage struct {
	Input, Cached, CacheWrite, Output int64
}

// InputTotal is every prompt token, however it was billed.
func (u Usage) InputTotal() int64 { return u.Input + u.Cached + u.CacheWrite }

// maxTokens bounds token counts so cost arithmetic cannot overflow int64.
const maxTokens = 100_000_000

// Valid rejects usage that is missing, negative or absurd. Invalid usage means
// the outcome is unknown, not free.
func (u Usage) Valid() bool {
	for _, n := range []int64{u.Input, u.Cached, u.CacheWrite, u.Output} {
		if n < 0 || n > maxTokens {
			return false
		}
	}
	return u.InputTotal() > 0
}

// Rates are micro-dollars per million tokens.
type Rates struct {
	Input, Cached, CacheWrite, Output int64
}

// Price is one immutable row of the price table.
type Price struct {
	ID            int64
	Bounded       bool
	Base          Rates
	LongThreshold int64 // 0 = no long tier
	Long          Rates
}

// ErrUnbounded means the worst-case cost cannot be computed.
var ErrUnbounded = errors.New("cost cannot be bounded")

func (p Price) rates(input int64) Rates {
	if p.LongThreshold > 0 && input > p.LongThreshold {
		return p.Long
	}
	return p.Base
}

// Charge is the actual cost, rounded up to a whole micro-dollar.
func (p Price) Charge(u Usage) int64 {
	r := p.rates(u.InputTotal())
	return ceilMillion(u.Input, r.Input, u.Cached, r.Cached, u.CacheWrite, r.CacheWrite, u.Output, r.Output)
}

// Reserve is the conservative maximum cost. Every input token is priced at the
// most expensive input rate, and both tiers are considered because the real
// token count may land in either one.
func (p Price) Reserve(inputBound, maxOutput int64) (int64, error) {
	if !p.Bounded || inputBound <= 0 || maxOutput <= 0 || inputBound > maxTokens || maxOutput > maxTokens {
		return 0, ErrUnbounded
	}
	worst := func(r Rates, in int64) int64 {
		return ceilMillion(in, max(r.Input, r.Cached, r.CacheWrite), maxOutput, r.Output)
	}
	if p.LongThreshold > 0 && inputBound > p.LongThreshold {
		return max(worst(p.Long, inputBound), worst(p.Base, p.LongThreshold)), nil
	}
	return worst(p.Base, inputBound), nil
}

// ceilMillion sums count*rate pairs and divides by a million, rounding up. It
// saturates instead of overflowing.
func ceilMillion(pairs ...int64) int64 {
	var sum int64
	for i := 0; i < len(pairs); i += 2 {
		n, r := pairs[i], pairs[i+1]
		if n != 0 && r > (math.MaxInt64-sum)/n {
			return math.MaxInt64 / 4
		}
		sum += n * r
	}
	q := sum / 1_000_000
	if sum%1_000_000 != 0 {
		q++
	}
	return q
}
