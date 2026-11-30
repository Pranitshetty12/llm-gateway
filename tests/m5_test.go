package tests

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Pranitshetty12/llm-gateway/internal/ledger"
	"github.com/Pranitshetty12/llm-gateway/internal/reconcile"
)

func (e *env) cacheOn(g *proc, team string) {
	e.want(200, "", "PATCH", g.url+"/admin/teams/"+team, e.keys.OrgAdmin, `{"cache_enabled":true}`)
}

func TestCache(t *testing.T) {
	e := newEnv(t)
	a, b := e.gateway("a"), e.gateway("b", "CACHE_TTL=1s")
	u := "/v1/chat/completions"
	id, key := e.team(a.url, 1_000_000)
	ask := func(g *proc, k, body string, hdr ...string) resp {
		return e.want(200, "", "POST", g.url+u, k, body, hdr...)
	}

	// Off by default.
	ask(a, key, chatBody)
	if r := ask(a, key, chatBody); r.header.Get("X-Gateway-Cache") != "" || e.stats(e.mockA).Calls != 2 {
		t.Fatal("cache used without opt-in")
	}
	e.cacheOn(a, id)
	miss := ask(a, key, chatBody)
	spent := e.balance(id).Spent
	hit := ask(b, key, chatBody) // shared between gateways
	if miss.header.Get("X-Gateway-Cache") != "miss" || hit.header.Get("X-Gateway-Cache") != "hit" || e.stats(e.mockA).Calls != 3 || e.balance(id).Spent != spent {
		t.Fatal("hit must cost nothing and reach no provider")
	}
	if !strings.Contains(hit.body, strings.Repeat("mock ", 8)) {
		t.Fatal(hit.body)
	}
	// A stream is served from the same entry and ends normally.
	if r := ask(a, key, streamBody); r.header.Get("X-Gateway-Cache") != "hit" || !strings.HasSuffix(r.body, "data: [DONE]\n\n") {
		t.Fatal(r.body)
	}
	if r := ask(a, key, chatBody, "X-Gateway-Cache", "bypass"); r.header.Get("X-Gateway-Cache") != "" {
		t.Fatal("bypass ignored")
	}
	// Any output-affecting change misses.
	for _, body := range []string{strings.Replace(chatBody, "hi", "ho", 1), strings.Replace(chatBody, "100", "99", 1),
		strings.Replace(chatBody, `"max_tokens"`, `"temperature":0.5,"max_tokens"`, 1), strings.Replace(chatBody, `"max_tokens"`, `"seed":1,"max_tokens"`, 1)} {
		if r := ask(a, key, body); r.header.Get("X-Gateway-Cache") != "miss" {
			t.Fatalf("served a cached answer for %s", body)
		}
	}
	// Another tenant, and another team of the same org, never see it.
	e.exec(`UPDATE teams SET cache_enabled = true`)
	_, sibling := e.team(a.url, 1_000_000)
	e.exec(`UPDATE teams SET cache_enabled = true`)
	for _, k := range []string{e.keys.OtherMember, sibling} {
		if r := ask(a, k, chatBody); r.header.Get("X-Gateway-Cache") != "miss" {
			t.Fatal("cache leaked across teams")
		}
	}
	// TTL.
	body := strings.Replace(chatBody, "hi", "ttl", 1)
	ask(b, key, body)
	time.Sleep(1300 * time.Millisecond)
	if r := ask(b, key, body); r.header.Get("X-Gateway-Cache") != "miss" {
		t.Fatal("entry outlived its TTL")
	}
}

func TestCacheNeverStoresBadResponses(t *testing.T) {
	e := newEnv(t)
	g := e.gateway("a", "MAX_ATTEMPTS=1", "BREAKER_FAILURES=100")
	id, key := e.team(g.url, 10_000_000)
	e.cacheOn(g, id)
	for _, c := range [][2]string{{`{"mode":"disconnect","chunks":8}`, streamBody}, {`{"mode":"malformed","chunks":8}`, streamBody},
		{`{"mode":"no_usage","chunks":8}`, chatBody}, {`{"mode":"status","status":500}`, chatBody}} {
		for range 2 {
			e.control(e.mockA, c[0])
			r, err := e.do("POST", g.url+"/v1/chat/completions", key, c[1])
			must(t, err)
			if r.header.Get("X-Gateway-Cache") == "hit" {
				t.Fatalf("cached a bad response: %s", c[0])
			}
		}
	}
	if n := e.count(`SELECT count(*) FROM requests WHERE team_id = $1`, id); n != 8 {
		t.Fatal(n)
	}
}

func TestCacheBypassedWhenRedisIsDown(t *testing.T) {
	e := newEnv(t)
	ok := e.gateway("ok")
	id, key := e.team(ok.url, 1_000_000) // no rate limit, so Redis is not required
	e.cacheOn(ok, id)
	g := e.start("gateway", freePort(t), "/readyz", "DATABASE_URL="+e.dbURL, "REDIS_URL=redis://127.0.0.1:1/0", "ALLOW_PRIVATE_PROVIDER_HOSTS=127.0.0.1")
	for range 2 {
		if r := e.want(200, "", "POST", g.url+"/v1/chat/completions", key, chatBody); r.header.Get("X-Gateway-Cache") != "miss" {
			t.Fatal("expected a miss")
		}
	}
}

func TestReconcileFromExport(t *testing.T) {
	e := newEnv(t)
	g := e.gateway("a", "MAX_ATTEMPTS=1", "BREAKER_FAILURES=100")
	id, key := e.team(g.url, 10_000_000)
	u := g.url + "/v1/chat/completions"
	time.Sleep(6 * time.Second) // be inside the export range by more than the skew margin
	e.control(e.mockA, `{"mode":"no_usage","chunks":8}`)
	e.want(200, "", "POST", u, key, chatBody) // billed by the mock
	e.control(e.mockA, `{"mode":"status","status":500}`)
	e.want(502, "upstream_error", "POST", u, key, chatBody) // not billed
	export := func() (x reconcile.Export) {
		r := e.want(200, "", "GET", e.mockA+"/usage", "", "")
		must(t, json.Unmarshal([]byte(r.body), &x))
		return x
	}
	l := &ledger.Ledger{Pool: e.pool}
	ctx := context.Background()
	apply := func(age time.Duration) reconcile.Result {
		r, err := reconcile.Apply(ctx, l, "mock-a", export(), age, "test")
		must(t, err)
		return r
	}
	// The billed one settles at once; the unbilled one is too young to release.
	if r := apply(time.Hour); r != (reconcile.Result{Settled: 1, Kept: 1}) {
		t.Fatalf("%+v", r)
	}
	if b := e.balance(id); b.Spent == 0 || b.Unknown == 0 {
		t.Fatalf("%+v", b)
	}
	// Old enough, but the export does not reach past it yet: still held.
	if r := apply(0); r != (reconcile.Result{Kept: 1}) {
		t.Fatalf("%+v", r)
	}
	time.Sleep(6 * time.Second)
	if r := apply(time.Second); r != (reconcile.Result{Released: 1}) {
		t.Fatalf("%+v", r)
	}
	if b := e.balance(id); b.Unknown != 0 || b.Reserved != 0 {
		t.Fatalf("%+v", b)
	}
	// Contradictory exports are refused as a whole.
	x := export()
	x.Entries = append(x.Entries, x.Entries[0])
	if _, err := reconcile.Apply(ctx, l, "mock-a", x, 0, "test"); err == nil {
		t.Fatal("accepted a duplicate entry")
	}
}

func TestReconcileAPI(t *testing.T) {
	e := newEnv(t)
	g := e.gateway("a", "MAX_ATTEMPTS=1", "RECONCILE_MIN_AGE=3s", "REQUEST_TIMEOUT=2s")
	id, key := e.team(g.url, 10_000_000)
	e.control(e.mockA, `{"mode":"no_usage","chunks":8}`)
	e.want(200, "", "POST", g.url+"/v1/chat/completions", key, chatBody)
	e.want(200, "", "POST", g.url+"/v1/chat/completions", key, chatBody)
	rows, err := e.pool.Query(context.Background(), `SELECT id::text FROM attempts WHERE team_id = $1`, id)
	must(t, err)
	var ids []string
	for rows.Next() {
		var s string
		must(t, rows.Scan(&s))
		ids = append(ids, s)
	}
	at := func(i int) string { return g.url + "/admin/attempts/" + ids[i] + "/reconcile" }
	ev := `"evidence":"invoice line 42, 2026-11"`
	e.want(403, "forbidden", "POST", at(0), e.keys.OrgAdmin, `{"action":"release",`+ev+`}`) // teams cannot free their own money
	e.want(400, "evidence_required", "POST", at(0), e.keys.Platform, `{"action":"release"}`)
	e.want(400, "invalid_parameter", "POST", at(0), e.keys.Platform, `{"action":"settle",`+ev+`}`)
	e.want(409, "too_recent", "POST", at(0), e.keys.Platform, `{"action":"release",`+ev+`}`)
	e.want(200, "", "POST", at(1), e.keys.Platform, `{"action":"settle","input_tokens":10,"output_tokens":8,`+ev+`}`)
	e.want(409, "not_unknown", "POST", at(1), e.keys.Platform, `{"action":"settle","input_tokens":10,"output_tokens":8,`+ev+`}`)
	if b := e.balance(id); b.Spent != 10*mockIn+8*mockOut {
		t.Fatalf("%+v", b)
	}
	time.Sleep(3100 * time.Millisecond)
	// If the audit entry cannot be written, the money must not move.
	before := e.balance(id)
	e.exec(`ALTER TABLE audit_log ADD CONSTRAINT broken CHECK (action <> 'attempt.reconcile') NOT VALID`)
	e.want(409, "conflict", "POST", at(0), e.keys.Platform, `{"action":"release",`+ev+`}`)
	if e.balance(id) != before {
		t.Fatal("money moved without an audit entry")
	}
	e.exec(`ALTER TABLE audit_log DROP CONSTRAINT broken`)
	e.want(200, "", "POST", at(0), e.keys.Platform, `{"action":"release",`+ev+`}`)
	if b := e.balance(id); b.Unknown != 0 {
		t.Fatalf("%+v", b)
	}
	// A wrong release can be corrected; with nothing held it is an overrun.
	e.want(200, "", "POST", at(0), e.keys.Platform, `{"action":"settle","input_tokens":10,"output_tokens":8,`+ev+`}`)
	if b := e.balance(id); b.Spent != 2*(10*mockIn+8*mockOut) || e.count(`SELECT count(*) FROM alerts WHERE team_id = $1`, id) != 1 {
		t.Fatalf("%+v", b)
	}
	if n := e.count(`SELECT count(*) FROM audit_log WHERE action = 'attempt.reconcile' AND org_id = $1`, e.keys.OrgID); n != 3 {
		t.Fatalf("%d audit entries", n)
	}
}

func TestMetricsAndOpsScoping(t *testing.T) {
	e := newEnv(t)
	addr := freePort(t)
	g := e.gateway("a", "METRICS_ADDR="+addr, "OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:1")
	r := e.want(200, "", "POST", g.url+"/v1/chat/completions", e.keys.Member, chatBody)
	e.want(200, "", "POST", g.url+"/v1/chat/completions", e.keys.OtherMember, chatBody)
	m := e.want(200, "", "GET", "http://"+addr+"/metrics", "", "")
	for _, want := range []string{`gateway_requests_total{code="completed"} 2`, `gateway_attempts_total{outcome="settled",provider="mock-a"} 2`, `gateway_ledger_seconds_count{op="reserve"} 2`} {
		if !strings.Contains(m.body, want) {
			t.Errorf("missing %s", want)
		}
	}
	if strings.Contains(m.body, e.keys.TeamID) {
		t.Error("tenant in metrics")
	}
	// Dashboard reads are scoped to the org.
	rid := r.header.Get("X-Gateway-Request-Id")
	tl := e.want(200, "", "GET", g.url+"/admin/requests/"+rid, e.keys.OrgAdmin, "")
	for _, k := range []string{`"RESERVE"`, `"SEND"`, `"SETTLE"`} {
		if !strings.Contains(tl.body, k) {
			t.Errorf("timeline lacks %s", k)
		}
	}
	other := ""
	must(t, e.pool.QueryRow(context.Background(), `SELECT id::text FROM requests WHERE team_id = $1`, e.keys.OtherTeamID).Scan(&other))
	e.want(404, "not_found", "GET", g.url+"/admin/requests/"+other, e.keys.OrgAdmin, "")
	// Give the other org something to leak in every list, then look for its name.
	e.control(e.mockA, `{"mode":"no_usage","chunks":2}`)
	e.want(200, "", "POST", g.url+"/v1/chat/completions", e.keys.OtherMember, chatBody)
	e.control(e.mockA, `{"mode":"overbill","chunks":2}`)
	e.want(200, "", "POST", g.url+"/v1/chat/completions", e.keys.OtherMember, chatBody)
	for _, p := range []string{"requests", "attempts/unknown", "alerts", "teams"} {
		if r := e.want(200, "", "GET", g.url+"/admin/"+p, e.keys.OrgAdmin, ""); strings.Contains(r.body, "globex") {
			t.Errorf("%s leaks another org", p)
		}
		if r := e.want(200, "", "GET", g.url+"/admin/"+p, e.keys.Platform, ""); !strings.Contains(r.body, "globex") {
			t.Errorf("%s has nothing to leak, so the check above proves nothing", p)
		}
	}
	sum := func(key string) (n int) {
		var v struct{ Data []struct{ OK int } }
		must(t, json.Unmarshal([]byte(e.want(200, "", "GET", g.url+"/admin/traffic", key, "").body), &v))
		for _, s := range v.Data {
			n += s.OK
		}
		return n
	}
	if own, all := sum(e.keys.OrgAdmin), sum(e.keys.Platform); own != 1 || all != 4 {
		t.Errorf("traffic: org sees %d, platform sees %d", own, all)
	}
	for _, p := range []string{"requests", "attempts/unknown", "alerts", "teams", "traffic"} {
		e.want(403, "forbidden", "GET", g.url+"/admin/"+p, e.keys.Member, "")
	}
	for _, p := range []string{"events", "health", "verify", "providers"} {
		e.want(200, "", "GET", g.url+"/admin/"+p, e.keys.Platform, "")
		e.want(403, "forbidden", "GET", g.url+"/admin/"+p, e.keys.OrgAdmin, "")
	}
	// Demo controls do not exist unless enabled.
	if r, _ := e.do("POST", g.url+"/admin/demo/crash", e.keys.Platform, ""); r.status != 404 && r.status != 405 {
		t.Fatalf("demo control reachable: %d", r.status)
	}
}
