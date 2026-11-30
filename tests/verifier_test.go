package tests

import (
	"context"
	"strings"
	"testing"

	"github.com/Pranitshetty12/budget-safe-llm-gateway/internal/ids"
	"github.com/Pranitshetty12/budget-safe-llm-gateway/internal/ledger"
)

// The verifier must stay sharp for a team that had a legitimate overrun and a
// lowered budget: an over-limit reservation afterwards is still a violation.
func TestVerifierCatchesOverReservationAfterOverrun(t *testing.T) {
	e := newEnv(t)
	e.noVerify = true
	f := newFixture(e)
	ctx := context.Background()
	must(t, f.l.SetBudget(ctx, f.team, 1000, "test"))
	a := ids.New()
	must(t, f.reserve(a, f.request(), 100))
	must(t, f.l.MarkSent(ctx, a))
	_, err := f.l.Settle(ctx, a, 1500, ledger.Usage{Input: 1}, "overrun")
	must(t, err)
	must(t, f.l.SetBudget(ctx, f.team, 900, "test"))
	e.verify() // explained by an alert and a lowered limit

	// Simulate a broken budget check by writing the rows it would have written.
	b := ids.New()
	e.exec(`INSERT INTO attempts (id, request_id, team_id, seq, gateway_id, provider_id, upstream_model, price_version_id, state, reserved_micro, input_bound, max_output)
		VALUES ($1,$2,$3,1,$4,$5,'m',$6,'RESERVED',50,1,1)`, b, f.request(), f.team, f.l.Gateway, f.provider, f.price)
	e.exec(`UPDATE budgets SET reserved_micro = reserved_micro + 50 WHERE team_id = $1`, f.team)
	e.exec(`INSERT INTO ledger_entries (team_id, attempt_id, kind, d_reserved, actor) VALUES ($1,$2,'RESERVE',50,'broken')`, f.team, b)
	bad, err := ledger.Verify(ctx, e.pool)
	must(t, err)
	if len(bad) != 1 || !strings.Contains(bad[0], "above the budget") {
		t.Fatalf("verifier missed it: %v", bad)
	}
}
