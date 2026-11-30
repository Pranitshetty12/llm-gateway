// Package router chooses the order in which provider routes are tried.
package router

import (
	"context"
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Pranitshetty12/budget-safe-llm-gateway/internal/ledger"
)

// Route is one way to serve a model.
type Route struct {
	ProviderID, Provider, Kind, BaseURL, KeyEnv string
	Upstream                                    string
	Priority                                    int
	MaxOutput, DefaultOutput                    int64
	Price                                       ledger.Price
}

// Catalog is a periodically refreshed snapshot of routes by public model name.
type Catalog struct {
	pool *pgxpool.Pool
	snap atomic.Pointer[map[string][]Route]
}

// NewCatalog loads the first snapshot.
func NewCatalog(ctx context.Context, pool *pgxpool.Pool) (*Catalog, error) {
	c := &Catalog{pool: pool}
	return c, c.Refresh(ctx)
}

// Refresh reloads routes with the newest price version of each.
func (c *Catalog) Refresh(ctx context.Context) error {
	rows, err := c.pool.Query(ctx, `
		SELECT m.name, p.id::text, p.name, p.kind, p.base_url, p.api_key_env, r.upstream_model, r.priority,
		  r.max_output_tokens, r.default_output_tokens, v.id, v.bounded,
		  v.input_per_mtok, v.cached_per_mtok, v.cache_write_per_mtok, v.output_per_mtok, v.long_threshold,
		  v.long_input_per_mtok, v.long_cached_per_mtok, v.long_cache_write_per_mtok, v.long_output_per_mtok
		FROM model_routes r JOIN models m ON m.id = r.model_id JOIN providers p ON p.id = r.provider_id
		JOIN LATERAL (SELECT * FROM price_versions x WHERE x.provider_id = p.id AND x.upstream_model = r.upstream_model
		  ORDER BY version DESC LIMIT 1) v ON true
		WHERE r.enabled AND p.enabled ORDER BY m.name, r.priority, p.name`)
	if err != nil {
		return err
	}
	out := map[string][]Route{}
	var name string
	var r Route
	p := &r.Price
	_, err = pgx.ForEachRow(rows, []any{&name, &r.ProviderID, &r.Provider, &r.Kind, &r.BaseURL, &r.KeyEnv, &r.Upstream,
		&r.Priority, &r.MaxOutput, &r.DefaultOutput, &p.ID, &p.Bounded, &p.Base.Input, &p.Base.Cached, &p.Base.CacheWrite,
		&p.Base.Output, &p.LongThreshold, &p.Long.Input, &p.Long.Cached, &p.Long.CacheWrite, &p.Long.Output}, func() error {
		out[name] = append(out[name], r)
		return nil
	})
	if err == nil {
		c.snap.Store(&out)
	}
	return err
}

// Routes returns the routes for a model.
func (c *Catalog) Routes(model string) []Route { return (*c.snap.Load())[model] }

// Health tracks latency and circuit breakers per provider, per gateway. State
// is local on purpose: each gateway reacts to what it sees itself.
type Health struct {
	failures int
	cooldown time.Duration
	now      func() time.Time
	mu       sync.Mutex
	m        map[string]*state
}

type state struct {
	fails     int
	openUntil time.Time
	probing   bool
	open      bool
	ewma      float64 // milliseconds to first output
}

// NewHealth opens a breaker after failures consecutive failures.
func NewHealth(failures int, cooldown time.Duration) *Health {
	return &Health{failures: failures, cooldown: cooldown, now: time.Now, m: map[string]*state{}}
}

func (h *Health) get(id string) *state {
	s := h.m[id]
	if s == nil {
		s = &state{}
		h.m[id] = s
	}
	return s
}

// Allow reports whether a call may be made. After the cooldown exactly one
// probe passes; the caller must report it with Success, Failure or Neutral.
func (h *Health) Allow(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.get(id)
	if !s.open {
		return true
	}
	if s.probing || h.now().Before(s.openUntil) {
		return false
	}
	s.probing = true
	return true
}

// Success closes the breaker.
func (h *Health) Success(id string, firstOutput time.Duration) (closed bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.get(id)
	closed = s.open
	s.fails, s.open, s.probing = 0, false, false
	ms := float64(firstOutput) / 1e6
	if s.ewma == 0 {
		s.ewma = ms
	} else {
		s.ewma = 0.8*s.ewma + 0.2*ms
	}
	return closed
}

// Failure counts toward opening the breaker.
func (h *Health) Failure(id string) (opened bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.get(id)
	s.fails++
	if s.probing || s.fails >= h.failures {
		opened = !s.open
		s.open, s.probing = true, false
		s.openUntil = h.now().Add(h.cooldown)
	}
	return opened
}

// Neutral ends a probe that proved nothing, such as a client disconnect.
func (h *Health) Neutral(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.get(id).probing = false
}

// Status describes a provider for the dashboard.
type Status struct {
	State     string `json:"state"`
	LatencyMS int64  `json:"latency_ms"`
}

// Snapshot returns every known provider's status.
func (h *Health) Snapshot() map[string]Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]Status{}
	for id, s := range h.m {
		st := "closed"
		if s.open {
			st = "open"
			if !h.now().Before(s.openUntil) {
				st = "half_open"
			}
		}
		out[id] = Status{st, int64(math.Round(s.ewma))}
	}
	return out
}

// Order sorts routes by policy. Ties keep priority order. Providers without a
// latency sample sort first, so they get measured.
func (h *Health) Order(policy string, routes []Route, cost func(Route) int64) []Route {
	out := append([]Route(nil), routes...)
	switch policy {
	case "cost":
		sort.SliceStable(out, func(i, j int) bool { return cost(out[i]) < cost(out[j]) })
	case "latency":
		h.mu.Lock()
		defer h.mu.Unlock()
		sort.SliceStable(out, func(i, j int) bool { return h.get(out[i].ProviderID).ewma < h.get(out[j].ProviderID).ewma })
	default:
		sort.SliceStable(out, func(i, j int) bool { return out[i].Priority < out[j].Priority })
	}
	return out
}
