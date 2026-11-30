package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Pranitshetty12/llm-gateway/internal/auth"
	"github.com/Pranitshetty12/llm-gateway/internal/ids"
)

// adminFunc runs inside one transaction. It returns a response and the audit
// target; the audit entry commits with the change or not at all.
type adminFunc func(ctx context.Context, tx pgx.Tx, who *auth.Identity, r *http.Request) (resp any, target string, err error)

func (s *Server) adminRoutes(mux *http.ServeMux) {
	platform := []string{auth.PlatformAdmin}
	org := []string{auth.PlatformAdmin, auth.OrgAdmin}
	mux.HandleFunc("POST /admin/orgs", s.admin("org.create", platform, s.createOrg))
	mux.HandleFunc("POST /admin/providers", s.admin("provider.create", platform, s.createProvider))
	mux.HandleFunc("PATCH /admin/providers/{id}", s.admin("provider.update", platform, s.updateProvider))
	mux.HandleFunc("POST /admin/orgs/{org}/teams", s.admin("team.create", org, s.createTeam))
	mux.HandleFunc("PATCH /admin/teams/{team}", s.admin("team.update", org, s.updateTeam))
	mux.HandleFunc("PUT /admin/teams/{team}/budget", s.admin("budget.set", org, s.setBudget))
	mux.HandleFunc("PUT /admin/teams/{team}/models", s.admin("team.models", org, s.setModels))
	mux.HandleFunc("POST /admin/teams/{team}/keys", s.admin("key.create", org, s.createKey))
	mux.HandleFunc("POST /admin/orgs/{org}/keys", s.admin("org_key.create", platform, s.createOrgKey))
	mux.HandleFunc("DELETE /admin/keys/{id}", s.admin("key.revoke", org, s.revokeKey))
	mux.HandleFunc("GET /admin/teams", s.admin("", org, s.listTeams))
	mux.HandleFunc("GET /admin/audit", s.admin("", org, s.listAudit))
	mux.HandleFunc("GET /admin/providers", s.admin("", platform, s.listProviders))
}

func (s *Server) admin(action string, roles []string, f adminFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		who, e := s.authenticate(r, roles...)
		if e != nil {
			writeErr(w, e)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		var resp any
		err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
			var target string
			var err error
			if resp, target, err = f(ctx, tx, who, r); err != nil || action == "" {
				return err
			}
			var org *string
			if who.OrgID != "" {
				org = &who.OrgID
			} else if r.PathValue("org") != "" {
				o := r.PathValue("org")
				org = &o
			} else if t := r.PathValue("team"); t != "" {
				tx.QueryRow(ctx, `SELECT org_id::text FROM teams WHERE id = $1`, t).Scan(&org)
			} else if action == "key.revoke" {
				tx.QueryRow(ctx, `SELECT org_id::text FROM api_keys WHERE id = $1`, target).Scan(&org)
			} else if action == "attempt.reconcile" {
				tx.QueryRow(ctx, `SELECT t.org_id::text FROM attempts a JOIN teams t ON t.id = a.team_id WHERE a.id = $1`, target).Scan(&org)
			}
			_, err = tx.Exec(ctx, `INSERT INTO audit_log (org_id, actor_key_id, action, target) VALUES ($1,$2,$3,$4)`, org, who.KeyID, action, target)
			return err
		})
		var ae *apiError
		var pe *pgconn.PgError
		switch {
		case err == nil:
			writeJSON(w, 200, resp)
		case errors.As(err, &ae):
			writeErr(w, ae)
		case errors.As(err, &pe) && pe.Code[:2] == "23":
			writeErr(w, errf(409, "conflict", "the change violates a constraint or already exists"))
		case errors.As(err, &pe) && pe.Code == "22P02":
			writeErr(w, errf(404, "not_found", "not found"))
		default:
			s.Log.Error("admin request failed", "action", action, "err", err.Error())
			writeErr(w, errf(503, "database_unavailable", "the change was not saved"))
		}
	}
}

func decode(r *http.Request, v any) error {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return errf(400, "invalid_json", "request body is invalid")
	}
	return nil
}

// scopeOrg returns the org in the path if this admin may manage it. Foreign
// orgs look exactly like missing ones.
func scopeOrg(who *auth.Identity, r *http.Request) (string, error) {
	org := r.PathValue("org")
	if who.Role != auth.PlatformAdmin && org != who.OrgID {
		return "", errf(404, "not_found", "not found")
	}
	return org, nil
}

// scopeTeam returns the team in the path and its org, with the same rule.
func scopeTeam(ctx context.Context, tx pgx.Tx, who *auth.Identity, r *http.Request) (team, org string, err error) {
	team = r.PathValue("team")
	err = tx.QueryRow(ctx, `SELECT org_id::text FROM teams WHERE id = $1`, team).Scan(&org)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && who.Role != auth.PlatformAdmin && org != who.OrgID {
		return "", "", errf(404, "not_found", "not found")
	}
	return team, org, err
}

func (s *Server) createOrg(ctx context.Context, tx pgx.Tx, _ *auth.Identity, r *http.Request) (any, string, error) {
	var in struct {
		Name string `json:"name"`
	}
	if err := decode(r, &in); err != nil {
		return nil, "", err
	}
	id := ids.New()
	_, err := tx.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1,$2)`, id, in.Name)
	return map[string]string{"id": id}, id, err
}

func (s *Server) createProvider(ctx context.Context, tx pgx.Tx, _ *auth.Identity, r *http.Request) (any, string, error) {
	var in struct {
		Name      string `json:"name"`
		Kind      string `json:"kind"`
		BaseURL   string `json:"base_url"`
		APIKeyEnv string `json:"api_key_env"`
	}
	if err := decode(r, &in); err != nil {
		return nil, "", err
	}
	if err := s.Guard.CheckURL(in.BaseURL); err != nil {
		return nil, "", errf(400, "unsafe_url", "%s", err.Error())
	}
	id := ids.New()
	_, err := tx.Exec(ctx, `INSERT INTO providers (id, name, kind, base_url, api_key_env) VALUES ($1,$2,$3,$4,$5)`, id, in.Name, in.Kind, in.BaseURL, in.APIKeyEnv)
	return map[string]string{"id": id}, id, err
}

func (s *Server) updateProvider(ctx context.Context, tx pgx.Tx, _ *auth.Identity, r *http.Request) (any, string, error) {
	var in struct {
		Enabled *bool `json:"enabled"`
	}
	if err := decode(r, &in); err != nil {
		return nil, "", err
	}
	if in.Enabled == nil {
		return nil, "", errf(400, "invalid_parameter", "enabled is required")
	}
	id := r.PathValue("id")
	tag, err := tx.Exec(ctx, `UPDATE providers SET enabled = $2 WHERE id = $1`, id, *in.Enabled)
	if err == nil && tag.RowsAffected() == 0 {
		err = errf(404, "not_found", "not found")
	}
	return map[string]bool{"enabled": *in.Enabled}, id, err
}

func (s *Server) createTeam(ctx context.Context, tx pgx.Tx, who *auth.Identity, r *http.Request) (any, string, error) {
	org, err := scopeOrg(who, r)
	if err != nil {
		return nil, "", err
	}
	var in struct {
		Name string `json:"name"`
	}
	if err := decode(r, &in); err != nil {
		return nil, "", err
	}
	id := ids.New()
	if _, err := tx.Exec(ctx, `INSERT INTO teams (id, org_id, name) VALUES ($1,$2,$3)`, id, org, in.Name); err != nil {
		return nil, "", err
	}
	// A new team has a hard budget of zero: it can spend nothing until set.
	_, err = tx.Exec(ctx, `SELECT ledger_set_budget($1, 0, $2)`, id, who.KeyID)
	return map[string]string{"id": id}, id, err
}

func (s *Server) updateTeam(ctx context.Context, tx pgx.Tx, who *auth.Identity, r *http.Request) (any, string, error) {
	team, _, err := scopeTeam(ctx, tx, who, r)
	if err != nil {
		return nil, "", err
	}
	var in struct {
		RPM    *int64  `json:"rpm_limit"`
		TPM    *int64  `json:"tpm_limit"`
		Policy *string `json:"route_policy"`
		Cache  *bool   `json:"cache_enabled"`
	}
	if err := decode(r, &in); err != nil {
		return nil, "", err
	}
	_, err = tx.Exec(ctx, `UPDATE teams SET rpm_limit = coalesce($2, rpm_limit), tpm_limit = coalesce($3, tpm_limit),
		route_policy = coalesce($4, route_policy), cache_enabled = coalesce($5, cache_enabled) WHERE id = $1`, team, in.RPM, in.TPM, in.Policy, in.Cache)
	return map[string]string{"id": team}, team, err
}

func (s *Server) setBudget(ctx context.Context, tx pgx.Tx, who *auth.Identity, r *http.Request) (any, string, error) {
	team, _, err := scopeTeam(ctx, tx, who, r)
	if err != nil {
		return nil, "", err
	}
	var in struct {
		Limit *int64 `json:"limit_micro"`
	}
	if err := decode(r, &in); err != nil {
		return nil, "", err
	}
	if in.Limit == nil || *in.Limit < 0 || *in.Limit > 1e15 {
		return nil, "", errf(400, "invalid_parameter", "limit_micro must be between 0 and 1e15")
	}
	_, err = tx.Exec(ctx, `SELECT ledger_set_budget($1,$2,$3)`, team, *in.Limit, who.KeyID)
	return map[string]int64{"limit_micro": *in.Limit}, team, err
}

func (s *Server) setModels(ctx context.Context, tx pgx.Tx, who *auth.Identity, r *http.Request) (any, string, error) {
	team, _, err := scopeTeam(ctx, tx, who, r)
	if err != nil {
		return nil, "", err
	}
	var in struct {
		Models []string `json:"models"`
	}
	if err := decode(r, &in); err != nil {
		return nil, "", err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM team_models WHERE team_id = $1`, team); err != nil {
		return nil, "", err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO team_models (team_id, model_id) SELECT $1, id FROM models WHERE name = ANY($2)`, team, in.Models)
	if err == nil && int(tag.RowsAffected()) != len(in.Models) {
		err = errf(400, "unknown_model", "at least one model does not exist or is listed twice")
	}
	return map[string][]string{"models": in.Models}, team, err
}

func (s *Server) createKey(ctx context.Context, tx pgx.Tx, who *auth.Identity, r *http.Request) (any, string, error) {
	team, org, err := scopeTeam(ctx, tx, who, r)
	if err != nil {
		return nil, "", err
	}
	id, secret, err := auth.Issue(ctx, tx, auth.Member, &org, &team, r.URL.Query().Get("label"))
	return map[string]string{"id": id, "key": secret, "note": "shown once"}, id, err
}

func (s *Server) createOrgKey(ctx context.Context, tx pgx.Tx, who *auth.Identity, r *http.Request) (any, string, error) {
	org, err := scopeOrg(who, r)
	if err != nil {
		return nil, "", err
	}
	id, secret, err := auth.Issue(ctx, tx, auth.OrgAdmin, &org, nil, r.URL.Query().Get("label"))
	return map[string]string{"id": id, "key": secret, "note": "shown once"}, id, err
}

func (s *Server) revokeKey(ctx context.Context, tx pgx.Tx, who *auth.Identity, r *http.Request) (any, string, error) {
	id := r.PathValue("id")
	tag, err := tx.Exec(ctx, `UPDATE api_keys SET revoked_at = coalesce(revoked_at, now()) WHERE id = $1 AND ($2 = '' OR org_id::text = $2)`, id, who.OrgID)
	if err == nil && tag.RowsAffected() == 0 {
		err = errf(404, "not_found", "not found")
	}
	return map[string]string{"id": id}, id, err
}

// rows returns query results as JSON objects.
func rows(ctx context.Context, tx pgx.Tx, sql string, args ...any) (any, string, error) {
	q, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, "", err
	}
	list, err := pgx.CollectRows(q, pgx.RowToMap)
	if list == nil {
		list = []map[string]any{}
	}
	return map[string]any{"data": list}, "", err
}

func (s *Server) listTeams(ctx context.Context, tx pgx.Tx, who *auth.Identity, _ *http.Request) (any, string, error) {
	return rows(ctx, tx, `SELECT t.id::text, t.org_id::text, o.name AS org, t.name, t.rpm_limit, t.tpm_limit, t.route_policy, t.cache_enabled,
		b.limit_micro, b.spent_micro, b.reserved_micro, b.unknown_micro
		FROM teams t JOIN orgs o ON o.id = t.org_id JOIN budgets b ON b.team_id = t.id WHERE $1 = '' OR t.org_id::text = $1 ORDER BY o.name, t.name LIMIT 100`, who.OrgID)
}

func (s *Server) listAudit(ctx context.Context, tx pgx.Tx, who *auth.Identity, _ *http.Request) (any, string, error) {
	return rows(ctx, tx, `SELECT id, org_id::text, actor_key_id::text, action, target, created_at FROM audit_log
		WHERE $1 = '' OR org_id::text = $1 ORDER BY id DESC LIMIT 200`, who.OrgID)
}

func (s *Server) listProviders(ctx context.Context, tx pgx.Tx, _ *auth.Identity, _ *http.Request) (any, string, error) {
	return rows(ctx, tx, `SELECT id::text, name, kind, base_url, enabled FROM providers ORDER BY name`)
}
