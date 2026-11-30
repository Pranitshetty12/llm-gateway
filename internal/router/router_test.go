package router

import (
	"testing"
	"time"
)

func TestBreaker(t *testing.T) {
	h := NewHealth(3, time.Second)
	now := time.Unix(0, 0)
	h.now = func() time.Time { return now }
	for i := range 3 {
		if !h.Allow("p") {
			t.Fatalf("closed breaker refused call %d", i)
		}
		if opened := h.Failure("p"); opened != (i == 2) {
			t.Fatalf("failure %d opened=%v", i, opened)
		}
	}
	if h.Allow("p") {
		t.Fatal("open breaker allowed a call")
	}
	now = now.Add(time.Second)
	if !h.Allow("p") || h.Allow("p") {
		t.Fatal("exactly one probe must pass after the cooldown")
	}
	h.Failure("p")
	if h.Allow("p") {
		t.Fatal("failed probe must reopen")
	}
	now = now.Add(time.Second)
	h.Allow("p")
	h.Neutral("p")
	if !h.Allow("p") {
		t.Fatal("neutral probe must allow another probe")
	}
	if !h.Success("p", time.Millisecond) || !h.Allow("p") || !h.Allow("p") {
		t.Fatal("success must close")
	}
}

func TestSuccessResetsCount(t *testing.T) {
	h := NewHealth(2, time.Second)
	h.Failure("p")
	h.Success("p", 1)
	if h.Failure("p") {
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
	h.Success("a", 5*time.Millisecond)
	h.Success("b", 9*time.Millisecond)
	if h.Order("latency", in, cost)[0].ProviderID != "a" {
		t.Fatal("latency order")
	}
}
