package tests

import (
	"context"
	"testing"
	"time"
)

// A gateway whose request connections are all busy is alive. It must keep its
// heartbeat and keep its requests.
func TestHeartbeatSurvivesABusyPool(t *testing.T) {
	e := newEnv(t)
	g := e.gateway("a", "DB_CONNS=2")
	id, key := e.team(g.url, 1_000_000)
	ctx := context.Background()
	tx, err := e.pool.Begin(ctx)
	must(t, err)
	_, err = tx.Exec(ctx, `SELECT 1 FROM budgets WHERE team_id = $1 FOR UPDATE`, id)
	must(t, err)
	wait, _ := fire(e, []*proc{g}, key, 8) // every request connection now waits for that row
	time.Sleep(3 * time.Second)            // twice DEAD_AFTER
	if n := e.count(`SELECT count(*) FROM gateways WHERE name = 'a' AND heartbeat_at > now() - interval '1 second'`); n != 1 {
		t.Error("heartbeat starved by request traffic")
	}
	must(t, tx.Rollback(ctx))
	if got := wait(); got[200] != 8 {
		t.Fatalf("a live gateway lost its requests: %v", got)
	}
}
