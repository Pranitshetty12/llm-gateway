// Package ledger is the only code that moves money. Every method maps to one
// SQL function in migrations/0002_ledger.sql.
package ledger

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	// ErrInsufficient means the reservation does not fit the team budget.
	ErrInsufficient = errors.New("budget exceeded")
	// ErrNotOwner means another gateway or a finished state owns the request.
	ErrNotOwner = errors.New("request is not owned by this gateway")
	// ErrTransition means the state machine forbids the move.
	ErrTransition = errors.New("invalid attempt transition")
)

// DB is a pool, or a transaction when money must move together with something
// else, such as an audit entry.
type DB interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Ledger moves money for one gateway incarnation.
type Ledger struct {
	Pool    DB
	Gateway string // gateway incarnation id; recorded as the actor
}

// Reservation asks for money for one provider attempt.
type Reservation struct {
	AttemptID, RequestID, TeamID, ProviderID, UpstreamModel string
	PriceID, Amount, InputBound, MaxOutput                  int64
}

// Reserve holds the worst-case cost or returns ErrInsufficient.
// After any other error the caller must Release: the commit may have happened.
func (l *Ledger) Reserve(ctx context.Context, r Reservation) error {
	return l.call(ctx, `SELECT ledger_reserve($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, r.AttemptID, r.RequestID, r.TeamID,
		l.Gateway, r.ProviderID, r.UpstreamModel, r.PriceID, r.Amount, r.InputBound, r.MaxOutput)
}

// MarkSent must succeed before any provider I/O.
func (l *Ledger) MarkSent(ctx context.Context, attempt string) error {
	return l.call(ctx, `SELECT ledger_send($1,$2)`, attempt, l.Gateway)
}

// Settle charges actual usage. overrun reports a charge above the held amount.
func (l *Ledger) Settle(ctx context.Context, attempt string, charge int64, u Usage, reason string) (overrun bool, err error) {
	return l.SettleAs(ctx, attempt, charge, u, l.Gateway, reason)
}

// SettleAs is Settle with an explicit actor, for reconciliation.
func (l *Ledger) SettleAs(ctx context.Context, attempt string, charge int64, u Usage, actor, reason string) (overrun bool, err error) {
	var res string
	err = l.Pool.QueryRow(ctx, `SELECT ledger_settle($1,$2,$3,$4,$5,$6,$7,$8)`, attempt, charge, u.Input, u.Cached,
		u.CacheWrite, u.Output, actor, reason).Scan(&res)
	if err != nil {
		return false, err
	}
	return res == "OVERRUN", toErr(res)
}

// ReleaseUnsent returns the money when no provider connection was ever
// obtained. noConnection must only be true when the transport proved it.
func (l *Ledger) ReleaseUnsent(ctx context.Context, attempt string, noConnection bool, reason string) error {
	proof := "NONE"
	if noConnection {
		proof = "NO_CONNECTION"
	}
	return l.call(ctx, `SELECT ledger_release($1,$2,$3,$4)`, attempt, proof, l.Gateway, reason)
}

// ReleaseReconciled returns UNKNOWN money on evidence that nothing was billed.
func (l *Ledger) ReleaseReconciled(ctx context.Context, attempt, actor, evidence string) error {
	return l.call(ctx, `SELECT ledger_release($1,'RECONCILED',$2,$3)`, attempt, actor, evidence)
}

// MarkUnknown keeps the money held because the outcome is uncertain.
func (l *Ledger) MarkUnknown(ctx context.Context, attempt, reason string) error {
	return l.call(ctx, `SELECT ledger_unknown($1,$2,$3)`, attempt, l.Gateway, reason)
}

// SetBudget changes a team's hard limit.
func (l *Ledger) SetBudget(ctx context.Context, team string, limit int64, actor string) error {
	return l.call(ctx, `SELECT ledger_set_budget($1,$2,$3)`, team, limit, actor)
}

func (l *Ledger) call(ctx context.Context, sql string, args ...any) error {
	var res string
	if err := l.Pool.QueryRow(ctx, sql, args...).Scan(&res); err != nil {
		return err
	}
	return toErr(res)
}

func toErr(res string) error {
	switch res {
	case "OK", "ALREADY", "OVERRUN":
		return nil
	case "INSUFFICIENT":
		return ErrInsufficient
	case "NOT_OWNER":
		return ErrNotOwner
	case "NOT_FOUND":
		return fmt.Errorf("%w: attempt not found", ErrTransition)
	default:
		return ErrTransition
	}
}

// Balance is one team's money.
type Balance struct {
	Limit    int64 `json:"limit_micro"`
	Spent    int64 `json:"spent_micro"`
	Reserved int64 `json:"reserved_micro"`
	Unknown  int64 `json:"unknown_micro"`
}

// Used is everything counted against the limit.
func (b Balance) Used() int64 { return b.Spent + b.Reserved + b.Unknown }

// Balance reads one team's current balance.
func (l *Ledger) Balance(ctx context.Context, team string) (b Balance, err error) {
	err = l.Pool.QueryRow(ctx, `SELECT limit_micro, spent_micro, reserved_micro, unknown_micro FROM budgets WHERE team_id = $1`, team).
		Scan(&b.Limit, &b.Spent, &b.Reserved, &b.Unknown)
	return b, err
}

// Heartbeat registers this gateway or refreshes it, using the database clock.
// health is published for the dashboard only.
func (l *Ledger) Heartbeat(ctx context.Context, name string, health []byte, inFlight int64) error {
	if len(health) == 0 {
		health = []byte("{}")
	}
	_, err := l.Pool.Exec(ctx, `INSERT INTO gateways (id, name, health, in_flight) VALUES ($1, $2, $3::jsonb, $4)
		ON CONFLICT (id) DO UPDATE SET heartbeat_at = now(), health = $3::jsonb, in_flight = $4`, l.Gateway, name, string(health), inFlight)
	return err
}

// Stop records a clean shutdown so recovery does not wait for the heartbeat.
func (l *Ledger) Stop(ctx context.Context) error {
	_, err := l.Pool.Exec(ctx, `UPDATE gateways SET stopped_at = now() WHERE id = $1`, l.Gateway)
	return err
}

// Recover handles attempts left open by dead gateways. RESERVED is released:
// MarkSent can no longer succeed, so nothing was or will be sent. SENT becomes
// UNKNOWN and stays held. Attempts older than sentMax are handled the
// same way even when their gateway looks alive: both moves are always safe.
func (l *Ledger) Recover(ctx context.Context, dead, sentMax time.Duration) (released, unknown int, err error) {
	rows, err := l.Pool.Query(ctx, `
		SELECT a.id::text, a.state FROM attempts a JOIN gateways g ON g.id = a.gateway_id
		WHERE a.state IN ('RESERVED','SENT') AND (
		  g.stopped_at IS NOT NULL OR g.heartbeat_at < now() - make_interval(secs => $1)
		  OR coalesce(a.sent_at, a.created_at) < now() - make_interval(secs => $2))
		LIMIT 500`, dead.Seconds(), sentMax.Seconds())
	if err != nil {
		return 0, 0, err
	}
	type open struct{ id, state string }
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (o open, err error) {
		return o, r.Scan(&o.id, &o.state)
	})
	if err != nil {
		return 0, 0, err
	}
	for _, o := range list {
		// Another gateway may have handled it first; ErrTransition is then expected.
		if o.state == "RESERVED" {
			err = l.ReleaseUnsent(ctx, o.id, false, "gateway died before send")
			if err == nil {
				released++
			}
		} else {
			err = l.MarkUnknown(ctx, o.id, "gateway lost after send")
			if err == nil {
				unknown++
			}
		}
		if err != nil && !errors.Is(err, ErrTransition) {
			return released, unknown, err
		}
	}
	// Orphaned logical requests end as INTERRUPTED. Attempts are fenced by
	// ledger_reserve, which requires an IN_PROGRESS request.
	_, err = l.Pool.Exec(ctx, `
		UPDATE requests r SET status = 'INTERRUPTED', error_code = 'gateway_lost', finished_at = now()
		FROM gateways g WHERE g.id = r.gateway_id AND r.status = 'IN_PROGRESS'
		  AND (g.stopped_at IS NOT NULL OR g.heartbeat_at < now() - make_interval(secs => $1))`, dead.Seconds())
	return released, unknown, err
}

// Verify checks every ledger invariant inside one snapshot and returns the
// violations. An empty result means the books balance.
func Verify(ctx context.Context, pool *pgxpool.Pool) ([]string, error) {
	checks := []struct{ name, sql string }{
		{"balance differs from ledger", `
			SELECT coalesce(b.team_id, l.team_id)::text FROM budgets b FULL JOIN ledger_balances l USING (team_id)
			WHERE (b.limit_micro, b.spent_micro, b.reserved_micro, b.unknown_micro)
			  IS DISTINCT FROM (l.limit_micro, l.spent_micro, l.reserved_micro, l.unknown_micro)`},
		{"balance differs from attempts", `
			SELECT b.team_id::text FROM budgets b LEFT JOIN (
			  SELECT team_id, coalesce(sum(charged_micro), 0) s,
			    coalesce(sum(reserved_micro) FILTER (WHERE state IN ('RESERVED','SENT')), 0) r,
			    coalesce(sum(reserved_micro) FILTER (WHERE state = 'UNKNOWN'), 0) u
			  FROM attempts GROUP BY team_id) a USING (team_id)
			WHERE b.spent_micro <> coalesce(a.s, 0) OR b.reserved_micro <> coalesce(a.r, 0) OR b.unknown_micro <> coalesce(a.u, 0)`},
		// Replays the ledger. Entries of a team are written under its budget row
		// lock, so id order is the order in which they took effect.
		{"a reservation was accepted above the budget of that moment", `
			SELECT attempt_id::text FROM (SELECT attempt_id, kind,
			  sum(d_spent + d_reserved + d_unknown) OVER w used, sum(d_limit) OVER w lim
			  FROM ledger_entries WINDOW w AS (PARTITION BY team_id ORDER BY id)) x
			WHERE kind = 'RESERVE' AND used > lim`},
		{"a charge above its reservation has no alert", `
			SELECT e.attempt_id::text FROM ledger_entries e WHERE kind = 'SETTLE' AND d_spent + d_reserved + d_unknown > 0
			  AND NOT EXISTS (SELECT 1 FROM alerts x WHERE x.attempt_id = e.attempt_id AND x.kind = 'RESERVATION_EXCEEDED')`},
		{"an entry other than RESERVE or SETTLE increased use", `
			SELECT id::text FROM ledger_entries WHERE kind NOT IN ('RESERVE','SETTLE') AND d_spent + d_reserved + d_unknown > 0`},
		{"negative amount", `SELECT team_id::text FROM budgets WHERE least(limit_micro, spent_micro, reserved_micro, unknown_micro) < 0`},
		{"ledger went negative", `
			SELECT DISTINCT team_id::text FROM (SELECT team_id,
			  sum(d_reserved) OVER w r, sum(d_unknown) OVER w u FROM ledger_entries
			  WHERE attempt_id IS NOT NULL WINDOW w AS (PARTITION BY attempt_id ORDER BY id)) x WHERE r < 0 OR u < 0`},
		{"attempt settled more than once", `SELECT attempt_id::text FROM ledger_entries WHERE kind = 'SETTLE' GROUP BY 1 HAVING count(*) > 1`},
		{"attempt without a reservation entry", `
			SELECT id::text FROM attempts a WHERE NOT EXISTS (SELECT 1 FROM ledger_entries e WHERE e.attempt_id = a.id AND e.kind = 'RESERVE')`},
		{"settled or unknown attempt that was never marked sent", `
			SELECT id::text FROM attempts a WHERE state IN ('SETTLED','UNKNOWN')
			  AND NOT EXISTS (SELECT 1 FROM ledger_entries e WHERE e.attempt_id = a.id AND e.kind = 'SEND')`},
		{"cross-tenant attempt", `SELECT a.id::text FROM attempts a JOIN requests r ON r.id = a.request_id WHERE r.team_id <> a.team_id`},
		{"cross-tenant request", `
			SELECT r.id::text FROM requests r JOIN api_keys k ON k.id = r.api_key_id WHERE k.team_id <> r.team_id OR k.org_id <> r.org_id`},
	}
	var bad []string
	err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		for _, c := range checks {
			rows, err := tx.Query(ctx, c.sql)
			if err != nil {
				return fmt.Errorf("%s: %w", c.name, err)
			}
			ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return fmt.Errorf("%s: %w", c.name, err)
			}
			for _, id := range ids {
				bad = append(bad, c.name+": "+id)
			}
		}
		return nil
	})
	return bad, err
}
