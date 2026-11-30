package ledger

import (
	"math/rand/v2"
	"testing"
)

func TestChargeRoundsUp(t *testing.T) {
	p := Price{Bounded: true, Base: Rates{Input: 250_000, Cached: 25_000, Output: 2_000_000}}
	if got := p.Charge(Usage{Input: 1}); got != 1 {
		t.Fatalf("0.25 micro-dollars must round up to 1, got %d", got)
	}
	if got := p.Charge(Usage{Input: 1000, Cached: 1000, Output: 100}); got != 250+25+200 {
		t.Fatalf("got %d", got)
	}
}

func TestLongTier(t *testing.T) {
	p := Price{Bounded: true, Base: Rates{Input: 100_000, Output: 500_000}, LongThreshold: 100_000, Long: Rates{Input: 500_000, Output: 2_500_000}}
	if got := p.Charge(Usage{Input: 100_000}); got != 10_000 {
		t.Fatalf("at threshold: %d", got)
	}
	if got := p.Charge(Usage{Input: 100_001}); got != 50_001 {
		t.Fatalf("above threshold: %d", got)
	}
}

func TestUnboundedIsRejected(t *testing.T) {
	for _, p := range []Price{{}, {Bounded: false, Base: Rates{Input: 1}}} {
		if _, err := p.Reserve(10, 10); err != ErrUnbounded {
			t.Fatal("expected ErrUnbounded")
		}
	}
	if _, err := (Price{Bounded: true}).Reserve(10, 0); err != ErrUnbounded {
		t.Fatal("no output bound must be rejected")
	}
}

// Property: any usage inside the bounds costs no more than the reservation.
func TestReserveCoversAnyUsageWithinBounds(t *testing.T) {
	seed := rand.Uint64()
	rng := rand.New(rand.NewPCG(seed, 1))
	for i := range 200_000 {
		r := func() Rates {
			return Rates{rng.Int64N(50_000_000), rng.Int64N(50_000_000), rng.Int64N(50_000_000), rng.Int64N(200_000_000)}
		}
		p := Price{Bounded: true, Base: r(), Long: r()}
		if rng.IntN(2) == 0 {
			p.LongThreshold = 1 + rng.Int64N(200_000)
		}
		in, out := 1+rng.Int64N(400_000), 1+rng.Int64N(128_000)
		res, err := p.Reserve(in, out)
		if err != nil {
			t.Fatal(err)
		}
		total := rng.Int64N(in + 1)
		c := rng.Int64N(total + 1)
		w := rng.Int64N(total - c + 1)
		u := Usage{Input: total - c - w, Cached: c, CacheWrite: w, Output: rng.Int64N(out + 1)}
		if got := p.Charge(u); got > res {
			t.Fatalf("seed=%d i=%d price=%+v in=%d out=%d usage=%+v charge=%d > reserve=%d", seed, i, p, in, out, u, got, res)
		}
	}
}

func TestUsageValid(t *testing.T) {
	for u, want := range map[Usage]bool{
		{}: false, {Input: 1}: true, {Cached: 5}: true, {Input: -1}: false, {Output: 5}: false, {Input: 1, Output: 1 << 40}: false,
	} {
		if u.Valid() != want {
			t.Errorf("%+v", u)
		}
	}
}

func TestNoOverflow(t *testing.T) {
	p := Price{Bounded: true, Base: Rates{Input: 1 << 60, Output: 1 << 60}}
	if got := p.Charge(Usage{Input: maxTokens, Output: maxTokens}); got <= 0 {
		t.Fatalf("overflow: %d", got)
	}
}
