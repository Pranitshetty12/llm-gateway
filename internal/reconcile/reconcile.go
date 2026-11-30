// Package reconcile resolves UNKNOWN attempts from evidence. Time passing is
// never evidence.
package reconcile

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Pranitshetty12/llm-gateway/internal/ledger"
)

// Entry is one billed request in a provider's usage export.
type Entry struct {
	ID    string       `json:"id"` // the attempt id sent as X-Client-Request-Id
	Usage ledger.Usage `json:"usage"`
}

// Export is a provider usage export that is complete for its time range.
type Export struct {
	From    time.Time `json:"from"`
	To      time.Time `json:"to"`
	Entries []Entry   `json:"entries"`
}

// skew is the tolerated clock difference between provider and database.
const skew = 5 * time.Second

// Result counts what was done.
type Result struct{ Settled, Released, Kept int }

// ErrTooYoung means the request could still be running at the provider.
var ErrTooYoung = errors.New("attempt is too recent to be declared unbilled")

// Apply resolves every UNKNOWN attempt of a provider that the export covers. An
// attempt in the export is charged its usage. An attempt missing from it is
// released only if it was sent well inside the export's range and is older than
// minAge. Everything else stays held.
func Apply(ctx context.Context, l *ledger.Ledger, provider string, x Export, minAge time.Duration, actor string) (r Result, err error) {
	billed := map[string]ledger.Usage{}
	for _, e := range x.Entries {
		if _, dup := billed[e.ID]; dup {
			return r, fmt.Errorf("export lists attempt %s twice", e.ID)
		}
		billed[e.ID] = e.Usage
	}
	rows, err := l.Pool.Query(ctx, `SELECT a.id::text, a.sent_at, a.sent_at < now() - make_interval(secs => $2)
		FROM attempts a JOIN providers p ON p.id = a.provider_id WHERE p.name = $1 AND a.state = 'UNKNOWN'`, provider, minAge.Seconds())
	if err != nil {
		return r, err
	}
	type open struct {
		id   string
		sent time.Time
		old  bool
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (o open, err error) { return o, row.Scan(&o.id, &o.sent, &o.old) })
	if err != nil {
		return r, err
	}
	for _, o := range list {
		u, found := billed[o.id]
		switch {
		case found && u.Valid():
			if err = Settle(ctx, l, o.id, u, actor, "provider usage export"); err != nil {
				return r, err
			}
			r.Settled++
		case !found && o.old && o.sent.After(x.From.Add(skew)) && o.sent.Before(x.To.Add(-skew)):
			if err = l.ReleaseReconciled(ctx, o.id, actor, "absent from a complete provider usage export"); err != nil {
				return r, err
			}
			r.Released++
		default:
			r.Kept++
		}
	}
	return r, nil
}

// Settle charges reported usage at the price version the attempt reserved with.
// It also corrects a release that turned out wrong; that charge is an overrun.
func Settle(ctx context.Context, l *ledger.Ledger, attempt string, u ledger.Usage, actor, evidence string) error {
	if !u.Valid() {
		return errors.New("usage is invalid")
	}
	var p ledger.Price
	err := l.Pool.QueryRow(ctx, `SELECT v.input_per_mtok, v.cached_per_mtok, v.cache_write_per_mtok, v.output_per_mtok, v.long_threshold,
		v.long_input_per_mtok, v.long_cached_per_mtok, v.long_cache_write_per_mtok, v.long_output_per_mtok
		FROM attempts a JOIN price_versions v ON v.id = a.price_version_id
		WHERE a.id = $1 AND (a.state = 'UNKNOWN' OR a.state = 'RELEASED' AND a.reason LIKE 'reconciled%')`, attempt).
		Scan(&p.Base.Input, &p.Base.Cached, &p.Base.CacheWrite, &p.Base.Output, &p.LongThreshold, &p.Long.Input, &p.Long.Cached, &p.Long.CacheWrite, &p.Long.Output)
	if errors.Is(err, pgx.ErrNoRows) {
		return ledger.ErrTransition
	}
	if err != nil {
		return err
	}
	_, err = l.SettleAs(ctx, attempt, p.Charge(u), u, actor, "reconciled: "+evidence)
	return err
}

// Release declares an attempt unbilled on human evidence.
func Release(ctx context.Context, l *ledger.Ledger, attempt string, minAge time.Duration, actor, evidence string) error {
	var old bool
	err := l.Pool.QueryRow(ctx, `SELECT sent_at < now() - make_interval(secs => $2) FROM attempts WHERE id = $1 AND state = 'UNKNOWN'`, attempt, minAge.Seconds()).Scan(&old)
	if errors.Is(err, pgx.ErrNoRows) {
		return ledger.ErrTransition
	}
	if err != nil {
		return err
	}
	if !old {
		return ErrTooYoung
	}
	return l.ReleaseReconciled(ctx, attempt, actor, evidence)
}
