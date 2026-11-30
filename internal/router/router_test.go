package router

import (
	"testing"
	"time"
)

func allow(t *testing.T, h *Health) Ticket {
	t.Helper()
	k, ok := h.Allow("p")
	if !ok {
		t.Fatal("breaker refused a call")
	}
	return k
}

func refused(t *testing.T, h *Health) {
	t.Helper()
	if _, ok := h.Allow("p"); ok {
		t.Fatal("breaker allowed a call")
	}
}

func TestBreaker(t *testing.T) {
	h := NewHealth(3, time.Second)
	now := time.Unix(0, 0)
	h.now = func() time.Time { return now }
	early := allow(t, h)
	for i := range 3 {
		if opened := h.Failure(allow(t, h)); opened != (i == 2) {
			t.Fatalf("failure %d opened=%v", i, opened)
		}
	}
	refused(t, h)
	// Outcomes of calls from before the breaker opened change nothing.
	if h.Success(early) {
		t.Fatal("stale success closed an open breaker")
	}
	now = now.Add(900 * time.Millisecond)
	h.Failure(early)
	now = now.Add(100 * time.Millisecond)
	probe := allow(t, h) // stale failure must not extend the cooldown
	h.Neutral(early)
	refused(t, h) // stale neutral must not allow a second probe
	h.Failure(probe)
	refused(t, h)
	now = now.Add(time.Second)
	h.Neutral(allow(t, h))
	probe = allow(t, h)
	if !h.Success(probe) {
		t.Fatal("probe success must close")
	}
	h.Neutral(probe) // deferred Neutral after a real outcome is harmless
	allow(t, h)
	allow(t, h)
}

func TestSuccessResetsCount(t *testing.T) {
	h := NewHealth(2, time.Second)
	h.Failure(allow(t, h))
	h.Success(allow(t, h))
	if h.Failure(allow(t, h)) {
		t.Fatal("failures must be consecutive")
	}
}

func TestOrder(t *testing.T) {
	h := NewHealth(2, time.Second)
	a, b := Route{ProviderID: "a", Priority: 1}, Route{ProviderID: "b", Priority: 2}
	a.Price.ID, b.Price.ID = 20, 10
	in := []Route{b, a}
	cost := func(r Route) int64 { return r.Price.ID }
	if h.Order("priority", in, cost)[0].ProviderID != "a" || h.Order("cost", in, cost)[0].ProviderID != "b" {
		t.Fatal("order")
	}
	h.Latency("a", 5*time.Millisecond)
	h.Latency("b", 9*time.Millisecond)
	if h.Order("latency", in, cost)[0].ProviderID != "a" {
		t.Fatal("latency order")
	}
}
