// Package seed creates demo data. It is safe to run repeatedly.
package seed

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Pranitshetty12/budget-safe-llm-gateway/internal/auth"
	"github.com/Pranitshetty12/budget-safe-llm-gateway/internal/ids"
)

// Keys are freshly issued secrets for the demo tenants.
type Keys struct{ Platform, OrgAdmin, Member, OtherMember, TeamID, OtherTeamID, OrgID string }

// Demo creates two orgs, two mock providers and one model served by both. The
// real models are present but their providers are disabled and need keys.
func Demo(ctx context.Context, pool *pgxpool.Pool, mockA, mockB string) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(72174002)`); err != nil {
			return err
		}
		var done bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM orgs WHERE name = 'acme')`).Scan(&done); err != nil || done {
			return err
		}
		a, b, oa, an := ids.New(), ids.New(), ids.New(), ids.New()
		b1 := &pgx.Batch{}
		prov := `INSERT INTO providers (id, name, kind, base_url, api_key_env, enabled) VALUES ($1,$2,$3,$4,$5,$6)`
		b1.Queue(prov, a, "mock-a", "openai", mockA, "", true)
		b1.Queue(prov, b, "mock-b", "anthropic", mockB, "", true)
		b1.Queue(prov, oa, "openai", "openai", "https://api.openai.com/v1", "PROVIDER_KEY_OPENAI", false)
		b1.Queue(prov, an, "anthropic", "anthropic", "https://api.anthropic.com/v1", "PROVIDER_KEY_ANTHROPIC", false)
		price := `INSERT INTO price_versions (provider_id, upstream_model, version, input_per_mtok, cached_per_mtok, cache_write_per_mtok, output_per_mtok,
			long_threshold, long_input_per_mtok, long_cached_per_mtok, long_cache_write_per_mtok, long_output_per_mtok, source) VALUES ($1,$2,1,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`
		b1.Queue(price, a, "mock-model", 1_000_000, 100_000, 0, 4_000_000, 0, 0, 0, 0, 0, "fictional demo price")
		b1.Queue(price, b, "mock-model", 2_000_000, 200_000, 0, 8_000_000, 0, 0, 0, 0, 0, "fictional demo price")
		b1.Queue(price, oa, "gpt-5-mini", 250_000, 25_000, 0, 2_000_000, 0, 0, 0, 0, 0, "developers.openai.com/api/docs/models/gpt-5-mini, read 2026-11-30")
		b1.Queue(price, an, "claude-haiku-5-5", 100_000, 10_000, 200_000, 500_000, 100_000, 500_000, 50_000, 1_000_000, 2_500_000, "platform.claude.com/docs/en/about-claude/pricing, read 2026-11-30")
		for _, m := range []struct {
			name   string
			routes [][3]any
		}{
			{"demo-chat", [][3]any{{a, "mock-model", 1}, {b, "mock-model", 2}}},
			{"gpt-5-mini", [][3]any{{oa, "gpt-5-mini", 1}}},
			{"claude-haiku-5-5", [][3]any{{an, "claude-haiku-5-5", 1}}},
		} {
			id := ids.New()
			b1.Queue(`INSERT INTO models (id, name) VALUES ($1,$2)`, id, m.name)
			for _, r := range m.routes {
				b1.Queue(`INSERT INTO model_routes (id, model_id, provider_id, upstream_model, priority, max_output_tokens, default_output_tokens) VALUES ($1,$2,$3,$4,$5,4096,256)`, ids.New(), id, r[0], r[1], r[2])
			}
		}
		for _, o := range []string{"acme", "globex"} {
			org, team := ids.New(), ids.New()
			b1.Queue(`INSERT INTO orgs (id, name) VALUES ($1,$2)`, org, o)
			b1.Queue(`INSERT INTO teams (id, org_id, name, rpm_limit, tpm_limit) VALUES ($1,$2,'research',6000,20000000)`, team, org)
			b1.Queue(`SELECT ledger_set_budget($1, 1000000, 'seed')`, team)
			b1.Queue(`INSERT INTO team_models (team_id, model_id) SELECT $1, id FROM models`, team)
		}
		return tx.SendBatch(ctx, b1).Close()
	})
}

// Issue mints fresh demo keys and returns their secrets once.
func Issue(ctx context.Context, pool *pgxpool.Pool) (k Keys, err error) {
	var otherOrg string
	find := `SELECT o.id::text, t.id::text FROM orgs o JOIN teams t ON t.org_id = o.id WHERE o.name = $1 AND t.name = 'research'`
	if err = pool.QueryRow(ctx, find, "acme").Scan(&k.OrgID, &k.TeamID); err != nil {
		return k, err
	}
	if err = pool.QueryRow(ctx, find, "globex").Scan(&otherOrg, &k.OtherTeamID); err != nil {
		return k, err
	}
	for _, x := range []struct {
		out       *string
		role      string
		org, team *string
	}{
		{&k.Platform, auth.PlatformAdmin, nil, nil}, {&k.OrgAdmin, auth.OrgAdmin, &k.OrgID, nil},
		{&k.Member, auth.Member, &k.OrgID, &k.TeamID}, {&k.OtherMember, auth.Member, &otherOrg, &k.OtherTeamID},
	} {
		if _, *x.out, err = auth.Issue(ctx, pool, x.role, x.org, x.team, "demo"); err != nil {
			return k, err
		}
	}
	return k, nil
}
