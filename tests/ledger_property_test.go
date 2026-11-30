package tests

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/Pranitshetty12/budget-safe-llm-gateway/internal/ids"
	"github.com/Pranitshetty12/budget-safe-llm-gateway/internal/ledger"
)

type fixture struct {
	e        *env
	l        *ledger.Ledger
	team     string
	provider string
	price    int64
}

func newFixture(e *env) *fixture {
	f := &fixture{e: e, l: &ledger.Ledger{Pool: e.pool, Gateway: ids.New()}, team: e.keys.TeamID}
	must(e.t, f.l.Heartbeat(context.Background(), "test"))
	must(e.t, e.pool.QueryRow(context.Background(), `SELECT provider_id::text, id FROM price_versions ORDER BY id LIMIT 1`).Scan(&f.provider, &f.price))
	return f
}

func (f *fixture) request() string {
	id := ids.New()
	f.e.exec(`INSERT INTO requests (id, org_id, team_id, api_key_id, gateway_id, model, stream)
		SELECT $1, t.org_id, t.id, k.id, $2, 'm', false FROM teams t JOIN api_keys k ON k.team_id = t.id WHERE t.id = $3 LIMIT 1`, id, f.l.Gateway, f.team)
	return id
}

func (f *fixture) reserve(attempt, request string, amount int64) error {
	return f.l.Reserve(context.Background(), ledger.Reservation{AttemptID: attempt, RequestID: request, TeamID: f.team, ProviderID: f.provider,
		UpstreamModel: "m", PriceID: f.price, Amount: amount, InputBound: 1, MaxOutput: 1})
}

// model is the specification the database is compared with.
type model struct {
	state            string
	reserved, charge int64
	reconciled       bool
}

// TestLedgerStateMachine applies random legal and illegal operations and checks
// after each one that the database did exactly what the model says.
func TestLedgerStateMachine(t *testing.T) {
	seed := envSeed(t, "LEDGER_SEED")
	rng := rand.New(rand.NewPCG(seed, 3))
	e := newEnv(t)
	f := newFixture(e)
	ctx := context.Background()
	limit := int64(20_000)
	must(t, f.l.SetBudget(ctx, f.team, limit, "test"))
	var want ledger.Balance
	want.Limit = limit
	attempts := map[string]*model{}
	var list []string
	u := ledger.Usage{Input: 1, Output: 1}

	for step := range envInt("LEDGER_STEPS", 2500) {
		op := rng.IntN(10)
		if len(list) == 0 {
			op = 0
		}
		var id string
		var m *model
		if op >= 2 {
			// Favor recent attempts so every state is reached often.
			id = list[len(list)-1-rng.IntN(min(len(list), 12))]
			m = attempts[id]
		}
		var err error
		ok := false // what the model expects
		switch op {
		case 0, 1:
			id = ids.New()
			amount := rng.Int64N(1500)
			err = f.reserve(id, f.request(), amount)
			if ok = want.Used()+amount <= want.Limit; ok {
				attempts[id] = &model{state: "RESERVED", reserved: amount}
				list = append(list, id)
				want.Reserved += amount
			} else if !errors.Is(err, ledger.ErrInsufficient) {
				t.Fatalf("step %d: want ErrInsufficient, got %v", step, err)
			}
		case 2, 3:
			err = f.l.MarkSent(ctx, id)
			if ok = m.state == "RESERVED"; ok {
				m.state = "SENT"
			}
		case 4, 5:
			charge := rng.Int64N(m.reserved + 1)
			if rng.IntN(40) == 0 {
				charge = m.reserved + 1 + rng.Int64N(50) // provider breaks its bound
			}
			var over bool
			over, err = f.l.Settle(ctx, id, charge, u, "test")
			switch {
			case m.state == "SENT" || m.state == "UNKNOWN" || m.state == "RELEASED" && m.reconciled:
				ok = true
				held := m.reserved
				switch m.state {
				case "SENT":
					want.Reserved -= held
				case "UNKNOWN":
					want.Unknown -= held
				default:
					held = 0
				}
				want.Spent += charge
				if over != (charge > held) {
					t.Fatalf("step %d: overrun flag", step)
				}
				m.state, m.charge = "SETTLED", charge
			case m.state == "SETTLED":
				ok = m.charge == charge // same charge again is a no-op
			}
		case 6:
			noConn := rng.IntN(2) == 0
			err = f.l.ReleaseUnsent(ctx, id, noConn, "test")
			switch {
			case m.state == "RESERVED" || m.state == "SENT" && noConn:
				ok = true
				want.Reserved -= m.reserved
				m.state = "RELEASED"
			case m.state == "RELEASED":
				ok = true
			}
		case 7:
			err = f.l.MarkUnknown(ctx, id, "test")
			switch m.state {
			case "SENT":
				ok = true
				want.Reserved -= m.reserved
				want.Unknown += m.reserved
				m.state = "UNKNOWN"
			case "UNKNOWN":
				ok = true
			}
		case 8:
			err = f.l.ReleaseReconciled(ctx, id, "test", "evidence")
			switch m.state {
			case "UNKNOWN":
				ok = true
				want.Unknown -= m.reserved
				m.state, m.reconciled = "RELEASED", true
			case "RESERVED":
				ok = true
				want.Reserved -= m.reserved
				m.state = "RELEASED"
			case "RELEASED":
				ok = true
			}
		case 9:
			if rng.IntN(10) == 0 {
				want.Limit = 10_000 + rng.Int64N(20_000)
				err = f.l.SetBudget(ctx, f.team, want.Limit, "test")
			}
			ok = true
		}
		if ok != (err == nil) {
			t.Fatalf("step %d op %d on %+v: model ok=%v, database err=%v", step, op, m, ok, err)
		}
		if got := e.balance(f.team); got != want {
			t.Fatalf("step %d op %d: balance %+v, model %+v", step, op, got, want)
		}
		if step%250 == 0 {
			e.verify()
		}
	}
}

// TestLedgerConcurrent races every transition on shared attempts and samples
// the invariant throughout. Without reconciliation the budget may never be
// exceeded. A wrong reconciliation followed by late usage is a documented
// overrun: any excess must then be fully covered by recorded alerts.
func TestLedgerConcurrent(t *testing.T) {
	t.Run("strict", func(t *testing.T) { raceLedger(t, false) })
	t.Run("wrong_reconciliation", func(t *testing.T) { raceLedger(t, true) })
}

func raceLedger(t *testing.T, reconcile bool) {
	seed := envSeed(t, "LEDGER_SEED")
	e := newEnv(t)
	f := newFixture(e)
	ctx := context.Background()
	must(t, f.l.SetBudget(ctx, f.team, 5000, "test"))
	var mu sync.Mutex
	var shared []string
	stop := make(chan struct{})
	var sampler, wg sync.WaitGroup
	sampler.Go(func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
				// One statement, so the balance and the alerts share a snapshot.
				excess := e.count(`SELECT spent_micro + reserved_micro + unknown_micro - limit_micro
				  - coalesce((SELECT sum((detail->>'charged_micro')::bigint - (detail->>'held_micro')::bigint) FROM alerts a WHERE a.team_id = b.team_id), 0)::bigint
				  FROM budgets b WHERE team_id = $1`, f.team)
				if excess > 0 {
					t.Errorf("invariant broken mid-run by %d", excess)
				}
			}
		}
	})
	for w := range 16 {
		wg.Go(func() {
			rng := rand.New(rand.NewPCG(seed, uint64(100+w)))
			for range 150 {
				mu.Lock()
				var id string
				if len(shared) > 0 {
					id = shared[len(shared)-1-rng.IntN(min(len(shared), 8))]
				}
				mu.Unlock()
				var err error
				switch op := rng.IntN(7); {
				case op < 2 || id == "":
					n := ids.New()
					if err = f.reserve(n, f.request(), 100+rng.Int64N(200)); err == nil {
						mu.Lock()
						shared = append(shared, n)
						mu.Unlock()
					}
				case op == 2:
					err = f.l.MarkSent(ctx, id)
				case op == 3:
					_, err = f.l.Settle(ctx, id, rng.Int64N(100), ledger.Usage{Input: 1}, "race")
				case op == 4:
					err = f.l.ReleaseUnsent(ctx, id, false, "race")
				case op == 5:
					err = f.l.MarkUnknown(ctx, id, "race")
				case reconcile:
					err = f.l.ReleaseReconciled(ctx, id, "race", "evidence")
				}
				if err != nil && !errors.Is(err, ledger.ErrTransition) && !errors.Is(err, ledger.ErrInsufficient) {
					t.Errorf("unexpected: %v", err)
				}
			}
		})
	}
	wg.Wait()
	close(stop)
	sampler.Wait()
	if n := e.count(`SELECT count(*) FROM alerts`); !reconcile && n != 0 {
		t.Errorf("strict run raised %d overrun alerts", n)
	}
}

// TestOverrunIsRecordedAndBlocks: a provider that breaks its bound is recorded
// in full, alerted on, and stops further spending.
func TestOverrunIsRecordedAndBlocks(t *testing.T) {
	e := newEnv(t)
	g := e.gateway("a")
	id, key := e.team(g.url, 1000)
	e.control(e.mockA, `{"mode":"overbill","chunks":8}`)
	e.want(200, "", "POST", g.url+"/v1/chat/completions", key, chatBody)
	b := e.balance(id)
	if b.Spent <= b.Limit || b.Reserved != 0 {
		t.Fatalf("overrun hidden: %+v", b)
	}
	if n := e.count(`SELECT count(*) FROM alerts WHERE team_id = $1 AND kind = 'RESERVATION_EXCEEDED'`, id); n != 1 {
		t.Fatalf("alerts: %d", n)
	}
	e.want(402, "budget_exceeded", "POST", g.url+"/v1/chat/completions", key, chatBody)
}
