package tests

import (
	"context"
	"testing"
)

func TestLedgerIsAppendOnly(t *testing.T) {
	e := newEnv(t)
	for _, sql := range []string{`UPDATE ledger_entries SET d_spent = 1`, `DELETE FROM ledger_entries`, `TRUNCATE ledger_entries`,
		`UPDATE price_versions SET output_per_mtok = 0`, `TRUNCATE audit_log`} {
		if _, err := e.pool.Exec(context.Background(), sql); err == nil {
			t.Errorf("allowed: %s", sql)
		}
	}
}
