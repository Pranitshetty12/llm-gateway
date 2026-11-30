package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Pranitshetty12/llm-gateway/internal/auth"
	"github.com/Pranitshetty12/llm-gateway/internal/ledger"
	"github.com/Pranitshetty12/llm-gateway/internal/reconcile"
)

// opsRoutes serve the dashboard. Every query is scoped by the caller's org;
// platform admins see all.
func (s *Server) opsRoutes(mux *http.ServeMux) {
	org := []string{auth.PlatformAdmin, auth.OrgAdmin}
	platform := []string{auth.PlatformAdmin}
	mux.HandleFunc("GET /admin/me", s.admin("", org, func(_ context.Context, _ pgx.Tx, who *auth.Identity, _ *http.Request) (any, string, error) {
		return map[string]any{"role": who.Role, "org_id": who.OrgID, "demo": s.Cfg.DemoControls, "instance": s.Cfg.Name}, "", nil
	}))
	mux.HandleFunc("GET /admin/traffic", s.admin("", org, s.traffic))
	mux.HandleFunc("GET /admin/requests", s.admin("", org, s.listRequests))
	mux.HandleFunc("GET /admin/requests/{id}", s.admin("", org, s.timeline))
	mux.HandleFunc("GET /admin/attempts/unknown", s.admin("", org, s.listUnknown))
	mux.HandleFunc("GET /admin/alerts", s.admin("", org, s.listAlerts))
	mux.HandleFunc("GET /admin/events", s.admin("", platform, s.listEvents))
	mux.HandleFunc("GET /admin/health", s.admin("", platform, s.listHealth))
	mux.HandleFunc("GET /admin/verify", s.verify)
	mux.HandleFunc("POST /admin/attempts/{id}/reconcile", s.admin("attempt.reconcile", platform, s.reconcile))
	if s.Cfg.DemoControls {
		mux.HandleFunc("PUT /admin/demo/providers/{id}", s.admin("demo.provider", platform, s.demoProvider))
		mux.HandleFunc("POST /admin/demo/crash", s.admin("demo.crash", platform, func(context.Context, pgx.Tx, *auth.Identity, *http.Request) (any, string, error) {
			time.AfterFunc(200*time.Millisecond, func() { os.Exit(137) }) // no cleanup, like a real crash
			return map[string]string{"crashing": s.Cfg.Name}, s.Cfg.Name, nil
		}))
	}
}

// verify serves the latest ledger check. A check scans the ledger, so at most
// one runs at a time per gateway and at most every 15 seconds, however many
// dashboards are open.
func (s *Server) verify(w http.ResponseWriter, r *http.Request) {
	if _, e := s.authenticate(r, auth.PlatformAdmin); e != nil {
		writeErr(w, e)
		return
	}
	s.verifyMu.Lock()
	if !s.verifyBusy && time.Since(s.verifyAt) > 15*time.Second {
		s.verifyBusy = true
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			bad, err := ledger.Verify(ctx, s.Pool)
			s.verifyMu.Lock()
			defer s.verifyMu.Unlock()
			s.verifyBusy = false
			if err == nil {
				s.verifyBad, s.verifyAt = append([]string{}, bad...), time.Now()
			}
		}()
	}
	bad, at := s.verifyBad, s.verifyAt
	s.verifyMu.Unlock()
	if at.IsZero() {
		writeJSON(w, 200, map[string]any{"pending": true, "violations": []string{}})
		return
	}
	writeJSON(w, 200, map[string]any{"violations": bad, "checked_at": at})
}

// orgFilter returns a condition that an index can serve for org admins.
func orgFilter(column string, who *auth.Identity) string {
	if who.OrgID == "" {
		return "$1 = ''"
	}
	return column + " = $1::uuid"
}

func (s *Server) traffic(ctx context.Context, tx pgx.Tx, who *auth.Identity, _ *http.Request) (any, string, error) {
	return rows(ctx, tx, `
		SELECT extract(epoch FROM sec)::bigint AS t,
		  count(r.id) FILTER (WHERE r.status = 'COMPLETED') AS ok,
		  count(r.id) FILTER (WHERE r.status = 'REJECTED') AS rejected,
		  count(r.id) FILTER (WHERE r.status IN ('FAILED','CANCELLED','INTERRUPTED')) AS failed,
		  count(r.id) FILTER (WHERE r.status = 'IN_PROGRESS') AS open
		FROM generate_series(date_trunc('second', now()) - interval '59 seconds', date_trunc('second', now()), '1 second') sec
		LEFT JOIN requests r ON r.created_at >= sec AND r.created_at < sec + interval '1 second' AND `+orgFilter("r.org_id", who)+`
		GROUP BY sec ORDER BY sec`, who.OrgID)
}

func (s *Server) listRequests(ctx context.Context, tx pgx.Tx, who *auth.Identity, _ *http.Request) (any, string, error) {
	return rows(ctx, tx, `
		SELECT r.id::text, o.name || ' / ' || t.name AS team, r.model, r.stream, r.status, r.http_status, r.error_code, r.created_at,
		  (extract(epoch FROM r.finished_at - r.created_at) * 1000)::bigint AS ms, g.name AS gateway,
		  (SELECT count(*) FROM attempts a WHERE a.request_id = r.id) AS attempts,
		  (SELECT coalesce(sum(a.charged_micro), 0)::bigint FROM attempts a WHERE a.request_id = r.id) AS charged_micro
		FROM (SELECT * FROM requests WHERE `+orgFilter("org_id", who)+` ORDER BY created_at DESC LIMIT 60) r
		JOIN teams t ON t.id = r.team_id JOIN orgs o ON o.id = t.org_id JOIN gateways g ON g.id = r.gateway_id ORDER BY r.created_at DESC`, who.OrgID)
}

func (s *Server) timeline(ctx context.Context, tx pgx.Tx, who *auth.Identity, r *http.Request) (any, string, error) {
	id := r.PathValue("id")
	var org string
	err := tx.QueryRow(ctx, `SELECT org_id::text FROM requests WHERE id = $1`, id).Scan(&org)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && who.OrgID != "" && org != who.OrgID {
		return nil, "", errf(404, "not_found", "not found")
	}
	if err != nil {
		return nil, "", err
	}
	out := map[string]any{}
	for k, sql := range map[string]string{
		"request": `SELECT r.id::text, r.model, r.stream, r.status, r.http_status, r.error_code, r.created_at, r.finished_at, t.name AS team, g.name AS gateway
			FROM requests r JOIN teams t ON t.id = r.team_id JOIN gateways g ON g.id = r.gateway_id WHERE r.id = $1`,
		"attempts": `SELECT a.id::text, a.seq, a.state, a.reserved_micro, a.charged_micro, a.input_bound, a.max_output, a.input_tokens, a.output_tokens,
			a.reason, p.name AS provider, a.upstream_model FROM attempts a JOIN providers p ON p.id = a.provider_id WHERE a.request_id = $1 ORDER BY a.seq`,
		"ledger": `SELECT e.kind, a.seq, e.d_spent, e.d_reserved, e.d_unknown, e.reason, e.created_at
			FROM ledger_entries e JOIN attempts a ON a.id = e.attempt_id WHERE a.request_id = $1 ORDER BY e.id`,
		"events": `SELECT v.kind, v.detail, v.created_at, p.name AS provider FROM provider_events v JOIN providers p ON p.id = v.provider_id WHERE v.request_id = $1 ORDER BY v.id`,
	} {
		q, err := tx.Query(ctx, sql, id)
		if err != nil {
			return nil, "", err
		}
		list, err := pgx.CollectRows(q, pgx.RowToMap)
		if err != nil {
			return nil, "", err
		}
		if list == nil {
			list = []map[string]any{}
		}
		out[k] = list
	}
	return out, "", nil
}

func (s *Server) listUnknown(ctx context.Context, tx pgx.Tx, who *auth.Identity, _ *http.Request) (any, string, error) {
	return rows(ctx, tx, `SELECT a.id::text, a.request_id::text, o.name || ' / ' || t.name AS team, p.name AS provider, a.upstream_model, a.reserved_micro, a.sent_at, a.reason,
		a.sent_at < now() - make_interval(secs => $2) AS releasable
		FROM attempts a JOIN teams t ON t.id = a.team_id JOIN orgs o ON o.id = t.org_id JOIN providers p ON p.id = a.provider_id
		WHERE a.state = 'UNKNOWN' AND ($1 = '' OR t.org_id::text = $1) ORDER BY a.sent_at LIMIT 100`, who.OrgID, s.Cfg.ReconcileAge.Seconds())
}

func (s *Server) listAlerts(ctx context.Context, tx pgx.Tx, who *auth.Identity, _ *http.Request) (any, string, error) {
	return rows(ctx, tx, `SELECT x.id, x.kind, x.detail, x.created_at, o.name || ' / ' || t.name AS team FROM alerts x JOIN teams t ON t.id = x.team_id JOIN orgs o ON o.id = t.org_id
		WHERE $1 = '' OR t.org_id::text = $1 ORDER BY x.id DESC LIMIT 50`, who.OrgID)
}

func (s *Server) listEvents(ctx context.Context, tx pgx.Tx, _ *auth.Identity, _ *http.Request) (any, string, error) {
	return rows(ctx, tx, `SELECT v.id, v.kind, v.detail, v.created_at, v.request_id::text, p.name AS provider, g.name AS gateway
		FROM provider_events v JOIN providers p ON p.id = v.provider_id LEFT JOIN gateways g ON g.id = v.gateway_id ORDER BY v.id DESC LIMIT 60`)
}

func (s *Server) listHealth(ctx context.Context, tx pgx.Tx, _ *auth.Identity, _ *http.Request) (any, string, error) {
	return rows(ctx, tx, `SELECT DISTINCT ON (name) id::text, name, started_at, in_flight, health,
		(extract(epoch FROM now() - heartbeat_at) * 1000)::bigint AS heartbeat_ms, stopped_at IS NOT NULL AS stopped
		FROM gateways ORDER BY name, started_at DESC`)
}

// reconcile settles or releases one UNKNOWN attempt on recorded evidence.
func (s *Server) reconcile(ctx context.Context, tx pgx.Tx, who *auth.Identity, r *http.Request) (any, string, error) {
	var in struct {
		Action   string `json:"action"`
		Evidence string `json:"evidence"`
		Input    int64  `json:"input_tokens"`
		Cached   int64  `json:"cached_tokens"`
		Write    int64  `json:"cache_write_tokens"`
		Output   int64  `json:"output_tokens"`
	}
	if err := decode(r, &in); err != nil {
		return nil, "", err
	}
	if len(strings.TrimSpace(in.Evidence)) < 10 || len(in.Evidence) > 500 {
		return nil, "", errf(400, "evidence_required", "describe the provider evidence in 10 to 500 characters")
	}
	id, actor := r.PathValue("id"), "key:"+who.KeyID
	// The money and its audit entry commit together.
	led := &ledger.Ledger{Pool: tx, Gateway: s.Ledger.Gateway}
	var err error
	switch in.Action {
	case "settle":
		u := ledger.Usage{Input: in.Input, Cached: in.Cached, CacheWrite: in.Write, Output: in.Output}
		if !u.Valid() {
			return nil, "", errf(400, "invalid_parameter", "usage must be the provider's reported token counts")
		}
		err = reconcile.Settle(ctx, led, id, u, actor, in.Evidence)
	case "release":
		err = reconcile.Release(ctx, led, id, s.Cfg.ReconcileAge, actor, in.Evidence)
	default:
		return nil, "", errf(400, "invalid_parameter", "action must be settle or release")
	}
	switch {
	case errors.Is(err, ledger.ErrTransition):
		return nil, "", errf(409, "not_unknown", "the attempt is not in UNKNOWN")
	case errors.Is(err, reconcile.ErrTooYoung):
		return nil, "", errf(409, "too_recent", "the provider could still be processing this attempt; try again later")
	}
	return map[string]string{"id": id, "action": in.Action}, id, err
}

// demoProvider forwards a failure mode to a bundled mock. It only exists with
// DEMO_CONTROLS=1 and only reaches allow-listed mock hosts.
func (s *Server) demoProvider(ctx context.Context, tx pgx.Tx, _ *auth.Identity, r *http.Request) (any, string, error) {
	var base string
	if err := tx.QueryRow(ctx, `SELECT base_url FROM providers WHERE id = $1`, r.PathValue("id")).Scan(&base); err != nil {
		return nil, "", errf(404, "not_found", "not found")
	}
	u, err := url.Parse(base)
	if err != nil || !s.Cfg.AllowHosts[strings.ToLower(u.Hostname())] {
		return nil, "", errf(400, "not_a_mock", "only bundled mock providers can be controlled")
	}
	u.Path = "/control"
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, "", errf(400, "invalid_body", "could not read the body")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u.String(), strings.NewReader(string(body)))
	if err != nil {
		return nil, "", err
	}
	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, "", errf(502, "mock_unreachable", "the mock provider did not answer")
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, "", errf(400, "invalid_parameter", "the mock rejected the control body")
	}
	return map[string]bool{"ok": true}, r.PathValue("id"), nil
}
