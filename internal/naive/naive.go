// Package naive is a deliberately UNSAFE check-then-deduct budget. It exists so
// tests and benchmarks can show what the real ledger prevents.
package naive

import (
	"context"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Pranitshetty12/budget-safe-llm-gateway/internal/ledger"
)

// Budget reads the balance, sends, and deducts afterwards.
type Budget struct {
	Pool  *pgxpool.Pool
	teams sync.Map // attempt id -> team id
}

// Reserve only checks. Nothing is held, so concurrent callers all pass.
func (b *Budget) Reserve(ctx context.Context, r ledger.Reservation) error {
	var limit, spent int64
	err := b.Pool.QueryRow(ctx, `SELECT b.limit_micro, coalesce(n.spent_micro, 0) FROM budgets b LEFT JOIN naive_spend n USING (team_id) WHERE team_id = $1`, r.TeamID).Scan(&limit, &spent)
	if err != nil {
		return err
	}
	if spent+r.Amount > limit {
		return ledger.ErrInsufficient
	}
	b.teams.Store(r.AttemptID, r.TeamID)
	_, err = b.Pool.Exec(ctx, `INSERT INTO naive_spend (team_id) VALUES ($1) ON CONFLICT DO NOTHING`, r.TeamID)
	return err
}

// MarkSent does nothing.
func (b *Budget) MarkSent(context.Context, string) error { return nil }

// Settle deducts after the fact.
func (b *Budget) Settle(ctx context.Context, attempt string, charge int64, _ ledger.Usage, _ string) (bool, error) {
	team, ok := b.teams.LoadAndDelete(attempt)
	if !ok {
		return false, nil
	}
	_, err := b.Pool.Exec(ctx, `UPDATE naive_spend SET spent_micro = spent_micro + $2 WHERE team_id = $1`, team, charge)
	return false, err
}

// ReleaseUnsent does nothing: nothing was held.
func (b *Budget) ReleaseUnsent(context.Context, string, bool, string) error { return nil }

// MarkUnknown does nothing: the naive design loses this money.
func (b *Budget) MarkUnknown(context.Context, string, string) error { return nil }
