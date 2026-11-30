package tests

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestDistributedRequestLimit(t *testing.T) {
	e := newEnv(t)
	gws := []*proc{e.gateway("a"), e.gateway("b")}
	id, key := e.team(gws[0].url, 10_000_000)
	e.want(200, "", "PATCH", gws[0].url+"/admin/teams/"+id, e.keys.OrgAdmin, `{"rpm_limit":10}`)
	begin := time.Now()
	wait, _ := fire(e, gws, key, 60)
	got := wait()
	refill := int(time.Since(begin) / (6 * time.Second)) // one request per six seconds
	if got[200] < 10 || got[200] > 10+refill || got[200]+got[429] != 60 {
		t.Fatalf("limit is not shared exactly: %v", got)
	}
	r := e.want(429, "rate_limited", "POST", gws[0].url+"/v1/chat/completions", key, chatBody)
	if r.header.Get("Retry-After") == "" {
		t.Fatal("no Retry-After")
	}
}

func TestTokenLimit(t *testing.T) {
	e := newEnv(t)
	g := e.gateway("a")
	id, key := e.team(g.url, 10_000_000)
	u := g.url + "/v1/chat/completions"
	e.want(200, "", "PATCH", g.url+"/admin/teams/"+id, e.keys.OrgAdmin, `{"tpm_limit":600}`)
	// Each request may need up to 378 tokens but uses about 20; the rest is given back.
	e.want(200, "", "POST", u, key, chatBody)
	e.want(200, "", "POST", u, key, chatBody)
	e.want(429, "request_exceeds_token_limit", "POST", u, key, strings.Replace(chatBody, "100", "600", 1))
	// Unknown usage is not given back.
	e.control(e.mockA, `{"mode":"no_usage","chunks":1}`)
	e.want(200, "", "POST", u, key, chatBody)
	e.want(429, "rate_limited", "POST", u, key, chatBody)
}

func TestRedisDownFailsClosed(t *testing.T) {
	e := newEnv(t)
	g := e.start("gateway", freePort(t), "/readyz", "DATABASE_URL="+e.dbURL, "REDIS_URL=redis://127.0.0.1:1/0", "ALLOW_PRIVATE_PROVIDER_HOSTS=127.0.0.1")
	e.want(503, "rate_limiter_unavailable", "POST", g.url+"/v1/chat/completions", e.keys.Member, chatBody)
	if e.stats(e.mockA).Calls != 0 || e.count(`SELECT count(*) FROM attempts`) != 0 {
		t.Fatal("request got through")
	}
}

// TestFailover checks every failure kind: who serves, and what each separately
// funded attempt ends as.
func TestFailover(t *testing.T) {
	e := newEnv(t)
	g := e.gateway("a", "FIRST_BYTE_TIMEOUT=700ms", "BREAKER_FAILURES=100")
	for _, c := range []struct {
		name, control, body string
		states              map[string]int
	}{
		{"500 may have billed", `{"mode":"status","status":500}`, chatBody, map[string]int{"UNKNOWN": 1, "SETTLED": 1}},
		{"429 is a refusal", `{"mode":"status","status":429}`, chatBody, map[string]int{"SETTLED": 2}},
		{"timeout", `{"mode":"hang"}`, chatBody, map[string]int{"UNKNOWN": 1, "SETTLED": 1}},
		{"malformed", `{"mode":"malformed"}`, chatBody, map[string]int{"UNKNOWN": 1, "SETTLED": 1}},
		{"cut", `{"mode":"disconnect"}`, chatBody, map[string]int{"UNKNOWN": 1, "SETTLED": 1}},
		{"stream fails before output", `{"mode":"malformed","chunks":1}`, streamBody, map[string]int{"UNKNOWN": 1, "SETTLED": 1}},
		{"stream 500", `{"mode":"status","status":500}`, streamBody, map[string]int{"UNKNOWN": 1, "SETTLED": 1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			id, key := e.team(g.url, 1_000_000)
			e.control(e.mockA, c.control)
			r := e.want(200, "", "POST", g.url+"/v1/chat/completions", key, c.body)
			if r.header.Get("X-Gateway-Provider") != "mock-b" || r.header.Get("X-Gateway-Attempts") != "2" {
				t.Fatalf("headers %v", r.header)
			}
			if got := e.states(id); fmt.Sprint(got) != fmt.Sprint(c.states) {
				t.Fatalf("states %v want %v", got, c.states)
			}
		})
	}
	t.Run("connection refused is released", func(t *testing.T) {
		e.exec(`UPDATE providers SET base_url = 'http://127.0.0.1:1/v1' WHERE name = 'mock-a'`)
		time.Sleep(2500 * time.Millisecond)
		id, key := e.team(g.url, 1_000_000)
		e.want(200, "", "POST", g.url+"/v1/chat/completions", key, chatBody)
		if got := e.states(id); got["RELEASED"] != 1 || got["SETTLED"] != 1 {
			t.Fatalf("%v", got)
		}
	})
}

// A failover attempt needs its own money. The first attempt stays held.
func TestFailoverIsSeparatelyFunded(t *testing.T) {
	e := newEnv(t)
	g := e.gateway("a")
	cost := fixedCost(e, g)
	id, key := e.team(g.url, cost+cost/2)
	e.control(e.mockA, `{"mode":"status","status":500}`)
	e.want(402, "budget_exceeded", "POST", g.url+"/v1/chat/completions", key, chatBody)
	if b := e.balance(id); b.Unknown != cost || b.Reserved != 0 || e.stats(e.mockB).Calls != 0 {
		t.Fatalf("%+v", b)
	}
}

func TestBoundedRetriesAndBreaker(t *testing.T) {
	e := newEnv(t)
	g := e.gateway("a", "BREAKER_FAILURES=3", "BREAKER_COOLDOWN=2s")
	_, key := e.team(g.url, 100_000_000)
	u := g.url + "/v1/chat/completions"
	e.control(e.mockA, `{"mode":"status","status":500}`)
	e.control(e.mockB, `{"mode":"status","status":500}`)
	e.want(502, "upstream_error", "POST", u, key, chatBody)
	if n := e.stats(e.mockA).Calls + e.stats(e.mockB).Calls; n != 3 {
		t.Fatalf("%d calls, want MAX_ATTEMPTS", n)
	}
	e.control(e.mockB, `{"mode":"ok","chunks":2}`)
	for range 3 {
		e.want(200, "", "POST", u, key, chatBody)
	}
	before := e.stats(e.mockA).Calls
	for range 5 {
		if r := e.want(200, "", "POST", u, key, chatBody); r.header.Get("X-Gateway-Attempts") != "1" {
			t.Fatal("open breaker still tried mock-a")
		}
	}
	if e.stats(e.mockA).Calls != before {
		t.Fatal("open breaker let a call through")
	}
	e.control(e.mockA, `{"mode":"ok","chunks":2}`)
	time.Sleep(2100 * time.Millisecond)
	if r := e.want(200, "", "POST", u, key, chatBody); r.header.Get("X-Gateway-Provider") != "mock-a" {
		t.Fatal("probe did not close the breaker")
	}
	for _, k := range []string{"breaker_opened", "breaker_closed"} {
		if e.count(`SELECT count(*) FROM provider_events WHERE kind = $1`, k) != 1 {
			t.Errorf("no %s event", k)
		}
	}
}

// A provider that always dies mid-stream must open the breaker too.
func TestBreakerOpensOnMidStreamFailures(t *testing.T) {
	e := newEnv(t)
	g := e.gateway("a", "BREAKER_FAILURES=3", "BREAKER_COOLDOWN=60s")
	_, key := e.team(g.url, 100_000_000)
	e.control(e.mockA, `{"mode":"disconnect","chunks":8,"chunk_ms":5}`)
	for range 3 {
		e.do("POST", g.url+"/v1/chat/completions", key, streamBody)
	}
	if r := e.want(200, "", "POST", g.url+"/v1/chat/completions", key, streamBody); r.header.Get("X-Gateway-Provider") != "mock-b" {
		t.Fatal("breaker never opened")
	}
}

// Text from a failed attempt must never reach the client joined to another's.
func TestNoTextLeaksBetweenAttempts(t *testing.T) {
	e := newEnv(t)
	g := e.gateway("a")
	_, key := e.team(g.url, 100_000_000)
	e.control(e.mockA, `{"mode":"no_finish","chunks":8}`)
	e.control(e.mockB, `{"mode":"ok","chunks":2}`)
	r := e.want(200, "", "POST", g.url+"/v1/chat/completions", key, chatBody)
	if r.header.Get("X-Gateway-Provider") != "mock-b" || strings.Count(r.body, "mock ") != 2 {
		t.Fatalf("joined output: %s", r.body)
	}
}

func TestRoutePolicies(t *testing.T) {
	e := newEnv(t)
	e.exec(`UPDATE model_routes SET priority = CASE WHEN provider_id = (SELECT id FROM providers WHERE name = 'mock-b') THEN 0 ELSE 9 END`)
	g := e.gateway("a")
	id, key := e.team(g.url, 100_000_000)
	e.control(e.mockB, `{"mode":"ok","chunks":2,"latency_ms":150}`)
	for _, c := range [][2]string{{"priority", "mock-b"}, {"cost", "mock-a"}, {"latency", "mock-a"}} {
		e.want(200, "", "PATCH", g.url+"/admin/teams/"+id, e.keys.OrgAdmin, `{"route_policy":"`+c[0]+`"}`)
		if r := e.want(200, "", "POST", g.url+"/v1/chat/completions", key, chatBody); r.header.Get("X-Gateway-Provider") != c[1] {
			t.Errorf("%s chose %s", c[0], r.header.Get("X-Gateway-Provider"))
		}
	}
}

func TestUnboundedCostIsRejected(t *testing.T) {
	e := newEnv(t)
	e.exec(`INSERT INTO price_versions (provider_id, upstream_model, version, bounded, input_per_mtok, cached_per_mtok, cache_write_per_mtok, output_per_mtok, source)
		SELECT provider_id, upstream_model, 2, false, 1, 1, 1, 1, 'test' FROM price_versions WHERE upstream_model = 'mock-model'`)
	g := e.gateway("a")
	e.want(400, "unbounded_cost", "POST", g.url+"/v1/chat/completions", e.keys.Member, chatBody)
}

// proxy forwards TCP to Postgres and can be cut.
type proxy struct {
	mu    sync.Mutex
	down  bool
	conns []net.Conn
	addr  string
}

func newProxy(t *testing.T, target string) *proxy {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { l.Close() })
	p := &proxy{addr: l.Addr().String()}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			p.mu.Lock()
			d, err := net.Dial("tcp", target)
			if p.down || err != nil {
				c.Close()
				if err == nil {
					d.Close()
				}
				p.mu.Unlock()
				continue
			}
			p.conns = append(p.conns, c, d)
			p.mu.Unlock()
			go func() { io.Copy(c, d); c.Close() }()
			go func() { io.Copy(d, c); d.Close() }()
		}
	}()
	return p
}

func (p *proxy) set(down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = down
	if down {
		for _, c := range p.conns {
			c.Close()
		}
		p.conns = nil
	}
}

func TestPostgresOutage(t *testing.T) {
	e := newEnv(t)
	u, _ := url.Parse(e.dbURL)
	p := newProxy(t, u.Host)
	u.Host = p.addr
	ok := e.gateway("ok")
	id, key := e.team(ok.url, 1_000_000)
	g := e.start("gateway", freePort(t), "/readyz", "DATABASE_URL="+u.String(), "REDIS_URL="+os.Getenv("TEST_REDIS_URL"),
		"ALLOW_PRIVATE_PROVIDER_HOSTS=127.0.0.1", "HEARTBEAT=200ms", "DEAD_AFTER=60s")

	p.set(true)
	e.want(503, "database_unavailable", "POST", g.url+"/v1/chat/completions", key, chatBody)
	if e.stats(e.mockA).Calls != 0 {
		t.Fatal("sent a paid request without a database")
	}
	p.set(false)

	// Database lost while the provider is working: the client still gets its
	// answer, the money stays held, and settlement happens once afterwards.
	e.control(e.mockA, `{"mode":"ok","chunks":4,"latency_ms":800}`)
	done := make(chan resp, 1)
	go func() { r, _ := e.do("POST", g.url+"/v1/chat/completions", key, chatBody); done <- r }()
	e.eventually(5*time.Second, "in flight", func() bool { return e.stats(e.mockA).Inflight == 1 })
	p.set(true)
	if r := <-done; r.status != 200 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	if b := e.balance(id); b.Reserved == 0 || b.Spent != 0 {
		t.Fatalf("not held during the outage: %+v", b)
	}
	p.set(false)
	e.eventually(20*time.Second, "settled after the outage", func() bool { b := e.balance(id); return b.Reserved == 0 && b.Spent > 0 && b.Unknown == 0 })
	e.eventually(20*time.Second, "request closed", func() bool {
		return e.count(`SELECT count(*) FROM requests WHERE team_id = $1 AND status = 'COMPLETED'`, id) == 1
	})
}

func TestDrain(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows cannot send SIGTERM to a child; CI covers this on Linux")
	}
	e := newEnv(t)
	for _, c := range []struct {
		deadline, control, state, want string
	}{
		{"10s", `{"mode":"ok","chunks":20,"chunk_ms":50}`, "SETTLED", "[DONE]"},
		{"500ms", `{"mode":"ok","chunks":90,"chunk_ms":100}`, "UNKNOWN", "gateway_shutdown"},
	} {
		g := e.gateway("drain", "DRAIN_TIMEOUT="+c.deadline)
		id, key := e.team(g.url, 1_000_000)
		e.control(e.mockA, c.control)
		r := e.open(context.Background(), g.url, key, streamBody)
		br := bufio.NewReader(r.Body)
		br.ReadString('\n')
		g.cmd.Process.Signal(syscall.SIGTERM)
		rest, _ := io.ReadAll(br)
		r.Body.Close()
		if !strings.Contains(string(rest), c.want) {
			t.Fatalf("want %s, stream ended with %q", c.want, string(rest[max(0, len(rest)-300):]))
		}
		select {
		case <-g.done:
		case <-time.After(15 * time.Second):
			t.Fatal("did not exit")
		}
		if st := e.states(id); !one(st, c.state) {
			t.Fatalf("%v", st)
		}
	}
}

// A gateway whose clock is wrong must not affect ownership: all liveness
// decisions use the database clock.
func TestStaleGatewayCannotSendAfterTakeover(t *testing.T) {
	e := newEnv(t)
	f := newFixture(e)
	ctx := context.Background()
	must(t, f.l.SetBudget(ctx, f.team, 1000, "test"))
	a1, a2 := f.request(), "11111111-1111-4111-8111-111111111111"
	must(t, f.reserve(a2, a1, 100))
	e.exec(`UPDATE gateways SET heartbeat_at = now() - interval '1 hour' WHERE id = $1`, f.l.Gateway)
	other := *f.l
	if rel, _, err := other.Recover(ctx, time.Second, time.Hour); err != nil || rel != 1 {
		t.Fatalf("rel=%d err=%v", rel, err)
	}
	if f.l.MarkSent(ctx, a2) == nil {
		t.Fatal("zombie gateway marked a released attempt as sent")
	}
	if f.reserve("22222222-2222-4222-8222-222222222222", a1, 100) == nil {
		t.Fatal("zombie gateway funded an interrupted request")
	}
}
