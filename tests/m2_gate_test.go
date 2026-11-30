package tests

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"
)

// Demo prices for mock-a: 1 micro-dollar per input token, 4 per output token.
const mockIn, mockOut = 1, 4

func envInt(k string, d int) int {
	if v, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return v
	}
	return d
}

func envSeed(t *testing.T, k string) uint64 {
	s := rand.Uint64()
	if v, err := strconv.ParseUint(os.Getenv(k), 10, 64); err == nil {
		s = v
	}
	t.Logf("seed: rerun with %s=%d", k, s)
	return s
}

// record writes raw results that the evaluation reads later.
func record(t *testing.T, name string, v any) {
	if os.Getenv("RECORD_RESULTS") == "" {
		return
	}
	raw, err := json.MarshalIndent(map[string]any{"go": runtime.Version(), "os": runtime.GOOS, "cpus": runtime.NumCPU(),
		"time": time.Now().UTC().Format(time.RFC3339), "data": v}, "", " ")
	must(t, err)
	dir := filepath.Join("..", "results", "raw")
	must(t, os.MkdirAll(dir, 0o755))
	must(t, os.WriteFile(filepath.Join(dir, name+".json"), raw, 0o644))
}

// fire sends n requests at once, alternating over the gateways. Results count
// by status; 0 is a connection error.
func fire(e *env, gws []*proc, key string, n int) (wait func() map[int]int, snapshot func() map[int]int) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	got := map[int]int{}
	start := make(chan struct{})
	for i := range n {
		wg.Go(func() {
			<-start
			r, err := e.do("POST", gws[i%len(gws)].url+"/v1/chat/completions", key, chatBody)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				got[0]++
			} else {
				got[r.status]++
			}
		})
	}
	close(start)
	snapshot = func() map[int]int {
		mu.Lock()
		defer mu.Unlock()
		out := map[int]int{}
		for k, v := range got {
			out[k] = v
		}
		return out
	}
	return func() map[int]int { wg.Wait(); return snapshot() }, snapshot
}

// fixedCost is what one chatBody request reserves.
func fixedCost(e *env, g *proc) int64 {
	id, key := e.team(g.url, 1_000_000)
	e.want(200, "", "POST", g.url+"/v1/chat/completions", key, chatBody)
	return e.count(`SELECT reserved_micro FROM attempts WHERE team_id = $1`, id)
}

// TestGate is the M2 gate: 1,000 simultaneous requests, two gateways, a budget
// for exactly 100 reservations. The barrier holds every provider response until
// all other requests were rejected, so all 100 reservations overlap.
func TestGate(t *testing.T) {
	e := newEnv(t)
	vars := []string{"MAX_ATTEMPTS=1", "FIRST_BYTE_TIMEOUT=80s"}
	gws := []*proc{e.gateway("a", vars...), e.gateway("b", vars...)}
	cost := fixedCost(e, gws[0])
	const total, fits = 1000, 100
	var out []map[string]any
	for rep := range envInt("GATE_REPEATS", 3) {
		id, key := e.team(gws[0].url, cost*fits+cost-1) // the extra cost-1 must not admit a 101st
		e.control(e.mockA, `{"mode":"ok","chunks":8,"barrier":true}`)
		begin := time.Now()
		wait, snap := fire(e, gws, key, total)
		e.eventually(60*time.Second, "all requests rejected or held", func() bool {
			rejected := 0
			for _, n := range snap() {
				rejected += n
			}
			return rejected+e.stats(e.mockA).Inflight == total
		})
		held, b := e.stats(e.mockA).Inflight, e.balance(id)
		if held != fits || b.Reserved != cost*fits || b.Spent != 0 || b.Unknown != 0 {
			t.Fatalf("rep %d at barrier: held=%d balance=%+v snapshot=%v", rep, held, b, snap())
		}
		e.want(200, "", "POST", e.mockA+"/release", "", "")
		got := wait()
		if got[200] != fits || got[402] != total-fits || len(got) != 2 {
			t.Fatalf("rep %d: want exactly %d successes, got %v", rep, fits, got)
		}
		b = e.balance(id)
		if b.Reserved != 0 || b.Unknown != 0 || b.Spent <= 0 || b.Used() > b.Limit || e.stats(e.mockA).Calls != fits {
			t.Fatalf("rep %d after: %+v", rep, b)
		}
		e.verify()
		out = append(out, map[string]any{"rep": rep, "succeeded": got[200], "rejected": got[402], "held_at_barrier": held,
			"spent_micro": b.Spent, "limit_micro": b.Limit, "ms": time.Since(begin).Milliseconds()})
	}
	record(t, "m2_gate", out)
}

// TestNaiveBaseline runs the same load against check-then-deduct and reports,
// without asserting, whether it overspends.
func TestNaiveBaseline(t *testing.T) {
	e := newEnv(t)
	real := e.gateway("real")
	cost := fixedCost(e, real)
	vars := []string{"MAX_ATTEMPTS=1", "FIRST_BYTE_TIMEOUT=80s", "UNSAFE_NAIVE_BUDGET_BASELINE=1"}
	gws := []*proc{e.gateway("a", vars...), e.gateway("b", vars...)}
	var out []map[string]any
	for rep := range envInt("GATE_REPEATS", 3) {
		id, key := e.team(real.url, cost*100)
		e.control(e.mockA, `{"mode":"ok","chunks":100,"out_tokens":-1,"barrier":true}`)
		wait, snap := fire(e, gws, key, 1000)
		last, stable := -1, 0
		e.eventually(60*time.Second, "load settled at the barrier", func() bool {
			n := e.stats(e.mockA).Inflight
			for _, v := range snap() {
				n += v
			}
			if n == last {
				stable++
			} else {
				last, stable = n, 0
			}
			return n == 1000 || stable > 100
		})
		e.want(200, "", "POST", e.mockA+"/release", "", "")
		got := wait()
		spent := e.count(`SELECT coalesce(max(spent_micro), 0) FROM naive_spend WHERE team_id = $1`, id)
		t.Logf("naive rep %d: %v spent=%d limit=%d overspent=%v", rep, got, spent, cost*100, spent > cost*100)
		out = append(out, map[string]any{"rep": rep, "succeeded": got[200], "rejected": got[402], "spent_micro": spent, "limit_micro": cost * 100, "overspent": spent > cost*100})
	}
	record(t, "m2_naive", out)
}

// TestCrashUnderLoad kills one gateway at a random moment. Only the invariant
// is checked, not the success count.
func TestCrashUnderLoad(t *testing.T) {
	seed := envSeed(t, "CRASH_SEED")
	rng := rand.New(rand.NewPCG(seed, 2))
	e := newEnv(t)
	stay := e.gateway("stay", "MAX_ATTEMPTS=1")
	cost := fixedCost(e, stay)
	var out []map[string]any
	informative := 0
	runs := envInt("CRASH_RUNS", 5)
	for run := range runs {
		victim := e.gateway(fmt.Sprintf("victim-%d", run), "MAX_ATTEMPTS=1")
		e.control(e.mockA, fmt.Sprintf(`{"mode":"ok","chunks":100,"out_tokens":-1,"latency_ms":%d}`, 50+rng.IntN(300)))
		id, key := e.team(stay.url, cost*60)
		delay := time.Duration(rng.IntN(700)) * time.Millisecond
		wait, _ := fire(e, []*proc{stay, victim}, key, 300)
		// Count from the first reservation, so kills land while work is in flight.
		e.eventually(10*time.Second, "work started", func() bool { return e.balance(id).Used() > 0 })
		stop := make(chan struct{})
		var sampler sync.WaitGroup
		sampler.Go(func() { // the invariant must hold during the crash too
			for {
				select {
				case <-stop:
					return
				case <-time.After(5 * time.Millisecond):
					if b := e.balance(id); b.Used() > b.Limit {
						t.Errorf("INVARIANT BROKEN mid-run %+v", b)
					}
				}
			}
		})
		time.Sleep(delay)
		victim.kill()
		open := e.count(`SELECT count(*) FROM attempts a JOIN gateways g ON g.id = a.gateway_id
			WHERE g.name = $1 AND a.team_id = $2 AND a.state IN ('RESERVED','SENT')`, fmt.Sprintf("victim-%d", run), id)
		if open > 0 {
			informative++
		}
		got := wait()
		e.eventually(15*time.Second, "recovery", func() bool { b := e.balance(id); return b.Reserved == 0 })
		close(stop)
		sampler.Wait()
		b, st := e.balance(id), e.stats(e.mockA)
		billed := st.BilledIn*mockIn + st.BilledOut*mockOut
		if b.Used() > b.Limit {
			t.Fatalf("run %d: INVARIANT BROKEN %+v", run, b)
		}
		// Everything the mock considers billable is covered by spent or held money.
		if billed > b.Spent+b.Unknown {
			t.Fatalf("run %d: mock billed %d but only %d is accounted for", run, billed, b.Spent+b.Unknown)
		}
		e.verify()
		out = append(out, map[string]any{"run": run, "kill_after_ms": delay.Milliseconds(), "open_attempts_at_kill": open, "statuses": got, "spent_micro": b.Spent, "unknown_micro": b.Unknown, "limit_micro": b.Limit, "mock_billed_micro": billed, "states": e.states(id)})
	}
	// A kill that hits no work proves nothing; at least a third must hit some.
	if informative*3 < runs {
		t.Errorf("only %d of %d kills landed on open attempts", informative, runs)
	}
	record(t, "m2_crash", map[string]any{"seed": seed, "runs": out})
}
