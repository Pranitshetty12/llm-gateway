// Package auth resolves API keys. Identity and tenant come only from the key.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Pranitshetty12/budget-safe-llm-gateway/internal/ids"
)

// Roles, from least to most powerful. They do not nest: a platform admin
// manages the platform but cannot spend a team's money.
const (
	Member        = "member"
	OrgAdmin      = "org_admin"
	PlatformAdmin = "platform_admin"
)

// ErrInvalid covers missing, malformed, unknown and revoked keys alike.
var ErrInvalid = errors.New("invalid API key")

// Identity is who is calling.
type Identity struct {
	KeyID, Role, OrgID, TeamID string
	RPM, TPM                   int64
	RoutePolicy                string
	CacheEnabled               bool
	Models                     []string
}

// Allowed reports whether the team may use a model.
func (i *Identity) Allowed(model string) bool {
	for _, m := range i.Models {
		if m == model {
			return true
		}
	}
	return false
}

const prefix = "bsg_"

// NewKey returns a new secret and the hash to store.
func NewKey() (secret string, hash []byte) {
	var b [32]byte
	rand.Read(b[:])
	secret = prefix + base64.RawURLEncoding.EncodeToString(b[:])
	return secret, Hash(secret)
}

// Hash is what the database stores.
func Hash(secret string) []byte {
	h := sha256.Sum256([]byte(secret))
	return h[:]
}

// Issue stores a new key and returns its secret, which cannot be shown again.
func Issue(ctx context.Context, db Execer, role string, org, team *string, label string) (id, secret string, err error) {
	secret, hash := NewKey()
	id = ids.New()
	_, err = db.Exec(ctx, `INSERT INTO api_keys (id, org_id, team_id, role, key_hash, prefix, label) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		id, org, team, role, hash, secret[:len(prefix)+6], label)
	return id, secret, err
}

// FromRequest resolves the bearer token. It reads the database every time, so
// revocation and permission changes apply to the next request.
func FromRequest(ctx context.Context, pool *pgxpool.Pool, r *http.Request) (*Identity, error) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !strings.HasPrefix(tok, prefix) || len(tok) > 100 {
		return nil, ErrInvalid
	}
	var i Identity
	err := pool.QueryRow(ctx, `
		SELECT k.id::text, k.role, coalesce(k.org_id::text, ''), coalesce(k.team_id::text, ''),
		  coalesce(t.rpm_limit, 0), coalesce(t.tpm_limit, 0), coalesce(t.route_policy, ''), coalesce(t.cache_enabled, false),
		  ARRAY(SELECT m.name FROM team_models tm JOIN models m ON m.id = tm.model_id WHERE tm.team_id = k.team_id)
		FROM api_keys k LEFT JOIN teams t ON t.id = k.team_id
		WHERE k.key_hash = $1 AND k.revoked_at IS NULL`, Hash(tok)).
		Scan(&i.KeyID, &i.Role, &i.OrgID, &i.TeamID, &i.RPM, &i.TPM, &i.RoutePolicy, &i.CacheEnabled, &i.Models)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrInvalid
	}
	if err != nil {
		return nil, err
	}
	return &i, nil
}
