package tests

import (
	"context"
	"strings"
	"testing"
)

func TestAuthAndTenancy(t *testing.T) {
	e := newEnv(t)
	g := e.gateway("a")
	chat := g.url + "/v1/chat/completions"
	r := e.want(200, "", "POST", chat, e.keys.Member, chatBody)
	if !strings.Contains(r.body, "mock ") || r.header.Get("X-Gateway-Provider") != "mock-a" {
		t.Fatalf("unexpected response %s", r.body)
	}

	// Identity.
	e.want(401, "invalid_api_key", "POST", chat, "", chatBody)
	e.want(401, "invalid_api_key", "POST", chat, "bsg_wrong", chatBody)
	e.want(403, "forbidden", "POST", chat, e.keys.Platform, chatBody)
	e.want(403, "forbidden", "POST", chat, e.keys.OrgAdmin, chatBody)
	e.want(400, "unsupported_parameter", "POST", chat, e.keys.Member, `{"model":"demo-chat","team_id":"x","messages":[]}`)

	// Admin roles.
	for _, k := range []string{e.keys.Member, ""} {
		if r, _ := e.do("GET", g.url+"/admin/teams", k, ""); r.status != 401 && r.status != 403 {
			t.Fatalf("admin list allowed: %d", r.status)
		}
	}
	e.want(403, "forbidden", "POST", g.url+"/admin/orgs", e.keys.OrgAdmin, `{"name":"x"}`)
	e.want(403, "forbidden", "POST", g.url+"/admin/providers", e.keys.OrgAdmin, `{}`)
	e.want(403, "forbidden", "POST", g.url+"/admin/orgs/"+e.keys.OrgID+"/keys", e.keys.OrgAdmin, ``)

	// Cross-tenant: another org's team is indistinguishable from a missing one.
	other := g.url + "/admin/teams/" + e.keys.OtherTeamID
	for _, c := range [][3]string{{"PUT", "/budget", `{"limit_micro":5}`}, {"PUT", "/models", `{"models":[]}`}, {"POST", "/keys", ""}, {"PATCH", "", `{"rpm_limit":1}`}} {
		e.want(404, "not_found", c[0], other+c[1], e.keys.OrgAdmin, c[2])
	}
	if r := e.want(200, "", "GET", g.url+"/admin/teams", e.keys.OrgAdmin, ""); strings.Contains(r.body, e.keys.OtherTeamID) {
		t.Fatal("org admin sees another org's team")
	}

	var otherOrg, otherKey string
	must(t, e.pool.QueryRow(context.Background(), `SELECT k.org_id::text, k.id::text FROM api_keys k WHERE k.team_id = $1`, e.keys.OtherTeamID).Scan(&otherOrg, &otherKey))
	e.want(404, "not_found", "POST", g.url+"/admin/orgs/"+otherOrg+"/teams", e.keys.OrgAdmin, `{"name":"x"}`)
	e.want(404, "not_found", "DELETE", g.url+"/admin/keys/"+otherKey, e.keys.OrgAdmin, "")
	e.want(403, "forbidden", "POST", g.url+"/admin/orgs/"+otherOrg+"/keys", e.keys.OrgAdmin, "")
	// A platform action on another org is audited there and not shown here.
	e.want(200, "", "PUT", g.url+"/admin/teams/"+e.keys.OtherTeamID+"/budget", e.keys.Platform, `{"limit_micro":7}`)
	e.want(200, "", "DELETE", g.url+"/admin/keys/"+otherKey, e.keys.Platform, "")
	e.want(401, "invalid_api_key", "POST", chat, e.keys.OtherMember, chatBody)
	if e.count(`SELECT count(*) FROM audit_log WHERE org_id = $1`, otherOrg) != 2 {
		t.Fatal("platform actions were not audited under the affected org")
	}
	e.want(200, "", "PATCH", g.url+"/admin/teams/"+e.keys.TeamID, e.keys.OrgAdmin, `{"rpm_limit":5000}`)
	if r := e.want(200, "", "GET", g.url+"/admin/audit", e.keys.OrgAdmin, ""); strings.Contains(r.body, e.keys.OtherTeamID) || !strings.Contains(r.body, e.keys.TeamID) {
		t.Fatal("audit log leaks or misses entries")
	}
	e.want(400, "invalid_parameter", "PATCH", g.url+"/admin/providers/"+otherOrg, e.keys.Platform, `{}`)

	// Model permission and revocation apply to the next request.
	e.want(200, "", "PUT", g.url+"/admin/teams/"+e.keys.TeamID+"/models", e.keys.OrgAdmin, `{"models":[]}`)
	e.want(403, "model_not_allowed", "POST", chat, e.keys.Member, chatBody)
	e.exec(`UPDATE api_keys SET revoked_at = now()`)
	e.want(401, "invalid_api_key", "POST", chat, e.keys.Member, chatBody)
}

func TestSecretsAndPromptsAreNotStored(t *testing.T) {
	e := newEnv(t)
	e.exec(`UPDATE providers SET api_key_env = 'PROVIDER_KEY_SECRET' WHERE name = 'mock-a'`)
	g := e.gateway("a", "PROVIDER_KEY_SECRET=super-secret-provider-key")
	e.want(200, "", "POST", g.url+"/v1/chat/completions", e.keys.Member, strings.Replace(chatBody, "hi", "PROMPT-CANARY", 1), "Idempotency-Key", "k1")
	if !e.stats(e.mockA).AuthSeen {
		t.Fatal("the provider key was not used, so this test would prove nothing")
	}
	for _, mode := range []string{`{"mode":"status","status":500}`, `{"mode":"status","status":401}`, `{"mode":"disconnect"}`} {
		e.control(e.mockA, mode)
		e.want(200, "", "POST", g.url+"/v1/chat/completions", e.keys.Member, strings.Replace(chatBody, "hi", "PROMPT-CANARY", 1))
	}
	rows, err := e.pool.Query(context.Background(), `SELECT table_name::text FROM information_schema.tables WHERE table_schema = 'public' AND table_type = 'BASE TABLE'`)
	must(t, err)
	var tables []string
	for rows.Next() {
		var n string
		must(t, rows.Scan(&n))
		tables = append(tables, n)
	}
	for _, n := range tables {
		for _, secret := range []string{e.keys.Member, e.keys.Platform, "super-secret", "PROMPT-CANARY", "mock mock"} {
			if c := e.count(`SELECT count(*) FROM `+n+` x WHERE x::text LIKE '%' || $1 || '%'`, secret); c > 0 {
				t.Errorf("table %s contains a secret, prompt or response", n)
			}
		}
	}
	g.kill()
	for _, s := range []string{e.keys.Member, "super-secret", "PROMPT-CANARY", "mock mock"} {
		if strings.Contains(g.log.String(), s) {
			t.Errorf("log contains %q", s[:8])
		}
	}
}

func TestParameterErrors(t *testing.T) {
	e := newEnv(t)
	g := e.gateway("a")
	u := g.url + "/v1/chat/completions"
	msg := `"messages":[{"role":"user","content":"hi"}]`
	for body, code := range map[string]string{
		`{`:                                   "invalid_json",
		`{"model":"demo-chat",` + msg + `} x`: "invalid_json",
		`{"model":"demo-chat",` + msg + `,"tools":[]}`:                                        "unsupported_parameter",
		`{"model":"demo-chat",` + msg + `,"n":2}`:                                             "unsupported_parameter",
		`{"model":"demo-chat",` + msg + `,"response_format":{}}`:                              "unsupported_parameter",
		`{"model":"demo-chat",` + msg + `,"max_tokens":0}`:                                    "invalid_parameter",
		`{"model":"demo-chat",` + msg + `,"max_tokens":99999}`:                                "invalid_parameter",
		`{"model":"demo-chat",` + msg + `,"max_tokens":1,"max_completion_tokens":1}`:          "invalid_parameter",
		`{"model":"demo-chat",` + msg + `,"stream_options":{"include_usage":true}}`:           "invalid_parameter",
		`{"model":"demo-chat","messages":[{"role":"tool","content":"x"}]}`:                    "invalid_parameter",
		`{"model":"demo-chat","messages":[{"role":"user","content":[{"type":"image_url"}]}]}`: "invalid_parameter",
		`{"model":"demo-chat","messages":[{"role":"user","content":"x","name":"y"}]}`:         "unsupported_parameter",
	} {
		e.want(400, code, "POST", u, e.keys.Member, body)
	}
	e.want(413, "body_too_large", "POST", u, e.keys.Member, `{"model":"`+strings.Repeat("x", 300<<10)+`"}`)
	if n := e.count(`SELECT count(*) FROM attempts`); n != 0 {
		t.Fatalf("invalid requests made %d attempts", n)
	}
}
