package tests

import (
	"bufio"
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// open starts a streaming request and returns the live response.
func (e *env) open(ctx context.Context, u, key, body string) *http.Response {
	e.t.Helper()
	req, _ := http.NewRequestWithContext(ctx, "POST", u+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	r, err := e.client.Do(req)
	must(e.t, err)
	return r
}

func one(st map[string]int, want string) bool { return len(st) == 1 && st[want] == 1 }

func TestStreamingBothProtocols(t *testing.T) {
	e := newEnv(t)
	g := e.gateway("a")
	for _, provider := range []string{"mock-a", "mock-b"} {
		e.exec(`UPDATE providers SET enabled = (name = $1)`, provider)
		time.Sleep(2500 * time.Millisecond) // catalog refresh
		id, key := e.team(g.url, 1_000_000)
		body := strings.Replace(streamBody, `"stream":true`, `"stream":true,"stream_options":{"include_usage":true}`, 1)
		r := e.want(200, "", "POST", g.url+"/v1/chat/completions", key, body)
		if r.header.Get("X-Gateway-Provider") != provider || strings.Count(r.body, `"content":"mock "`) != 8 || !strings.Contains(r.body, `"finish_reason":"stop"`) ||
			!strings.Contains(r.body, `"completion_tokens":8`) || !strings.HasSuffix(r.body, "data: [DONE]\n\n") {
			t.Fatalf("%s: %s", provider, r.body)
		}
		if st := e.states(id); !one(st, "SETTLED") {
			t.Fatalf("%s: %v", provider, st)
		}
	}
}

// After output starts, a failure ends the stream with an error event and the
// other provider is never called.
func TestNoFailoverAfterOutput(t *testing.T) {
	e := newEnv(t)
	g := e.gateway("a")
	for _, mode := range []string{"disconnect", "malformed"} {
		id, key := e.team(g.url, 1_000_000)
		e.control(e.mockA, `{"mode":"`+mode+`","chunks":8,"chunk_ms":5}`)
		e.control(e.mockB, `{"mode":"ok","chunks":8}`)
		r, err := e.do("POST", g.url+"/v1/chat/completions", key, streamBody)
		must(t, err)
		if r.status != 200 || !strings.Contains(r.body, "event: error") || !strings.Contains(r.body, "upstream_stream_interrupted") || strings.Contains(r.body, "[DONE]") {
			t.Fatalf("%s: %s", mode, r.body)
		}
		if e.stats(e.mockB).Calls != 0 {
			t.Fatal("joined output from another model")
		}
		if st := e.states(id); !one(st, "UNKNOWN") {
			t.Fatalf("%s: %v", mode, st)
		}
	}
}

func TestClientDisconnectCancelsUpstreamAndHoldsMoney(t *testing.T) {
	e := newEnv(t)
	g := e.gateway("a")
	id, key := e.team(g.url, 1_000_000)
	e.control(e.mockA, `{"mode":"ok","chunks":90,"chunk_ms":50}`)
	ctx, cancel := context.WithCancel(context.Background())
	r := e.open(ctx, g.url, key, streamBody)
	bufio.NewReader(r.Body).ReadString('\n')
	cancel()
	e.eventually(5*time.Second, "upstream cancelled", func() bool { return e.stats(e.mockA).Canceled == 1 })
	e.eventually(5*time.Second, "money held", func() bool { return one(e.states(id), "UNKNOWN") })
	e.eventually(5*time.Second, "request cancelled", func() bool {
		return e.count(`SELECT count(*) FROM requests WHERE team_id = $1 AND status = 'CANCELLED'`, id) == 1
	})
}

// A stream that goes quiet ends with an error event and held money.
func TestSlowStreamTimesOut(t *testing.T) {
	e := newEnv(t)
	g := e.gateway("a", "IDLE_TIMEOUT=500ms")
	id, key := e.team(g.url, 1_000_000)
	e.control(e.mockA, `{"mode":"ok","chunks":8,"chunk_ms":3000}`)
	r, err := e.do("POST", g.url+"/v1/chat/completions", key, streamBody)
	must(t, err)
	if !strings.Contains(r.body, "upstream_stream_interrupted") || !strings.Contains(r.body, "timed out") || strings.Contains(r.body, "[DONE]") {
		t.Fatal(r.body)
	}
	if st := e.states(id); !one(st, "UNKNOWN") {
		t.Fatalf("%v", st)
	}
	if e.stats(e.mockB).Calls != 0 {
		t.Fatal("joined output from another model")
	}
}

// A client that stops reading must stop the provider too, and be dropped.
func TestBackpressure(t *testing.T) {
	e := newEnv(t)
	g := e.gateway("a", "WRITE_TIMEOUT=2s", "IDLE_TIMEOUT=30s")
	id, key := e.team(g.url, 100_000_000)
	const chunk = 64 << 10
	e.control(e.mockA, `{"mode":"ok","chunks":4000,"chunk_size":65536}`)
	r := e.open(context.Background(), g.url, key, strings.Replace(streamBody, "100", "4000", 1))
	defer r.Body.Close()
	e.eventually(15*time.Second, "stalled client dropped", func() bool { return one(e.states(id), "UNKNOWN") })
	if n := e.stats(e.mockA).Bytes; n > 1000*chunk {
		t.Fatalf("provider wrote %d bytes to a client that never read", n)
	}
}

func TestMissingUsageIsUnknown(t *testing.T) {
	e := newEnv(t)
	g := e.gateway("a")
	for _, body := range []string{chatBody, streamBody} {
		id, key := e.team(g.url, 1_000_000)
		e.control(e.mockA, `{"mode":"no_usage","chunks":4}`)
		e.want(200, "", "POST", g.url+"/v1/chat/completions", key, body)
		if st := e.states(id); !one(st, "UNKNOWN") {
			t.Fatalf("%v", st)
		}
	}
}

func TestIdempotency(t *testing.T) {
	e := newEnv(t)
	a, b := e.gateway("a"), e.gateway("b")
	id, key := e.team(a.url, 1_000_000)
	u := "/v1/chat/completions"
	first := e.want(200, "", "POST", a.url+u, key, chatBody, "Idempotency-Key", "k")
	// Finished: never runs again, on any gateway, streaming or not.
	r := e.want(409, "idempotency_finished", "POST", b.url+u, key, chatBody, "Idempotency-Key", "k")
	if !strings.Contains(r.body, first.header.Get("X-Gateway-Request-Id")) {
		t.Fatal("conflict must name the original request")
	}
	e.want(409, "idempotency_conflict", "POST", b.url+u, key, streamBody, "Idempotency-Key", "k")
	// Keys are scoped to the team.
	e.want(200, "", "POST", b.url+u, e.keys.OtherMember, chatBody, "Idempotency-Key", "k")

	// Many concurrent duplicates across two gateways: exactly one runs.
	e.control(e.mockA, `{"mode":"ok","chunks":4,"latency_ms":300}`)
	var wg sync.WaitGroup
	var mu sync.Mutex
	got := map[string]int{}
	for i := range 40 {
		wg.Go(func() {
			r, err := e.do("POST", []*proc{a, b}[i%2].url+u, key, streamBody, "Idempotency-Key", "race")
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				if r.status == 200 {
					got["ok"]++
				} else {
					got[r.code()]++
				}
			}
		})
	}
	wg.Wait()
	if got["ok"] != 1 || got["ok"]+got["idempotency_in_progress"]+got["idempotency_finished"] != 40 || e.stats(e.mockA).Calls != 1 {
		t.Fatalf("%v calls=%d", got, e.stats(e.mockA).Calls)
	}

	// Racing retries of a rejected request: one resumes, and no loser is told
	// that it ended as REJECTED while the winner runs.
	e.want(200, "", "PUT", a.url+"/admin/teams/"+id+"/budget", e.keys.OrgAdmin, `{"limit_micro":0}`)
	e.want(402, "budget_exceeded", "POST", a.url+u, key, chatBody, "Idempotency-Key", "reclaim")
	e.want(200, "", "PUT", a.url+"/admin/teams/"+id+"/budget", e.keys.OrgAdmin, `{"limit_micro":1000000}`)
	var won, wrong int
	for i := range 40 {
		wg.Go(func() {
			r, err := e.do("POST", []*proc{a, b}[i%2].url+u, key, chatBody, "Idempotency-Key", "reclaim")
			mu.Lock()
			defer mu.Unlock()
			if err == nil && r.status == 200 {
				won++
			} else if strings.Contains(r.body, "REJECTED") {
				wrong++
			}
		})
	}
	wg.Wait()
	if won != 1 || wrong != 0 {
		t.Fatalf("won=%d wrong=%d", won, wrong)
	}

	// Rejected before any attempt: the same logical request may resume.
	e.want(200, "", "PUT", a.url+"/admin/teams/"+id+"/budget", e.keys.OrgAdmin, `{"limit_micro":0}`)
	e.want(402, "budget_exceeded", "POST", a.url+u, key, chatBody, "Idempotency-Key", "later")
	e.want(200, "", "PUT", a.url+"/admin/teams/"+id+"/budget", e.keys.OrgAdmin, `{"limit_micro":1000000}`)
	e.control(e.mockA, `{"mode":"ok","chunks":4}`)
	e.want(200, "", "POST", b.url+u, key, chatBody, "Idempotency-Key", "later")
	if n := e.count(`SELECT count(*) FROM requests WHERE team_id = $1 AND idempotency_key = 'later'`, id); n != 1 {
		t.Fatalf("%d logical requests", n)
	}
}

// A crash after SENT leaves the outcome uncertain, so the key must not rerun it.
func TestIdempotencyAfterCrash(t *testing.T) {
	e := newEnv(t)
	a := e.gateway("a")
	for point, want := range map[string]struct {
		status int
		code   string
	}{"after_sent": {409, "idempotency_finished"}, "after_reserve": {200, ""}} {
		id, key := e.team(a.url, 1_000_000)
		v := e.gateway("victim", "FAILPOINT="+point)
		e.do("POST", v.url+"/v1/chat/completions", key, chatBody, "Idempotency-Key", "k")
		e.want(409, "idempotency_in_progress", "POST", a.url+"/v1/chat/completions", key, chatBody, "Idempotency-Key", "k")
		e.eventually(15*time.Second, "recovery", func() bool {
			return e.balance(id).Reserved == 0 && e.count(`SELECT count(*) FROM requests WHERE team_id = $1 AND status = 'INTERRUPTED'`, id) == 1
		})
		e.want(want.status, want.code, "POST", a.url+"/v1/chat/completions", key, chatBody, "Idempotency-Key", "k")
	}
}
