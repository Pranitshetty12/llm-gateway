// Package httpapi is the gateway's HTTP surface.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Pranitshetty12/llm-gateway/internal/auth"
	"github.com/Pranitshetty12/llm-gateway/internal/cache"
	"github.com/Pranitshetty12/llm-gateway/internal/config"
	"github.com/Pranitshetty12/llm-gateway/internal/ids"
	"github.com/Pranitshetty12/llm-gateway/internal/ledger"
	"github.com/Pranitshetty12/llm-gateway/internal/limits"
	"github.com/Pranitshetty12/llm-gateway/internal/obs"
	"github.com/Pranitshetty12/llm-gateway/internal/provider"
	"github.com/Pranitshetty12/llm-gateway/internal/router"
)

// Budget is the money interface the request path needs. *ledger.Ledger is the
// real implementation; the naive baseline exists only for measurement.
type Budget interface {
	Reserve(context.Context, ledger.Reservation) error
	MarkSent(ctx context.Context, attempt string) error
	Settle(ctx context.Context, attempt string, charge int64, u ledger.Usage, reason string) (bool, error)
	ReleaseUnsent(ctx context.Context, attempt string, noConnection bool, reason string) error
	MarkUnknown(ctx context.Context, attempt, reason string) error
}

// Server holds one gateway's dependencies.
type Server struct {
	Cfg     config.Config
	Pool    *pgxpool.Pool
	Ledger  *ledger.Ledger
	Budget  Budget
	Limiter *limits.Limiter
	Cache   *cache.Cache
	Catalog *router.Catalog
	Health  *router.Health
	Client  *http.Client
	Guard   provider.Guard
	Log     *slog.Logger

	inflight atomic.Int64
	draining atomic.Bool
	stopCtx  context.Context
	stop     context.CancelCauseFunc
	bg       sync.WaitGroup
	adapters sync.Map

	verifyMu   sync.Mutex
	verifyAt   time.Time
	verifyBad  []string
	verifyBusy bool
}

var errShutdown = errors.New("gateway shutting down")

// Init prepares internal state. Call once before Handler.
func (s *Server) Init() { s.stopCtx, s.stop = context.WithCancelCause(context.Background()) }

// InFlight is the number of requests being served.
func (s *Server) InFlight() int64 { return s.inflight.Load() }

// HealthJSON is this gateway's view of its providers.
func (s *Server) HealthJSON() []byte {
	b, _ := json.Marshal(s.Health.Snapshot())
	return b
}

// Drain refuses new work.
func (s *Server) Drain() { s.draining.Store(true) }

// CancelActive ends streams that outlived the drain deadline.
func (s *Server) CancelActive() { s.stop(errShutdown) }

// WaitBackground waits for pending ledger writes.
func (s *Server) WaitBackground(d time.Duration) bool {
	done := make(chan struct{})
	go func() { s.bg.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// Handler returns the routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.chat)
	mux.HandleFunc("GET /v1/models", s.models)
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /readyz", s.ready)
	s.adminRoutes(mux)
	s.opsRoutes(mux)
	return s.wrap(mux)
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if s.draining.Load() || s.Pool.Ping(ctx) != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
}

// wrap adds a request id, load shedding, panic recovery and a log line that
// contains no headers, query, body or keys.
func (s *Server) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, start := ids.New(), time.Now()
		w.Header().Set("X-Gateway-Request-Id", id)
		w.Header().Set("X-Gateway-Instance", s.Cfg.Name)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		rw := &statusWriter{ResponseWriter: w}
		defer func() {
			if p := recover(); p != nil {
				s.Log.Error("panic", "request_id", id, "path", r.URL.Path, "panic", p)
				if !rw.wrote {
					writeErr(rw, errf(500, "internal_error", "internal error"))
				}
			}
			s.Log.Debug("request", "id", id, "method", r.Method, "path", r.URL.Path, "status", rw.status, "ms", time.Since(start).Milliseconds())
		}()
		if s.draining.Load() && r.URL.Path != "/healthz" && r.URL.Path != "/readyz" {
			w.Header().Set("Connection", "close")
			writeErr(rw, errf(503, "draining", "gateway is shutting down"))
			return
		}
		if s.inflight.Add(1) > int64(s.Cfg.MaxInFlight) {
			s.inflight.Add(-1)
			writeErr(rw, errf(503, "overloaded", "gateway is at capacity"))
			return
		}
		defer s.inflight.Add(-1)
		next.ServeHTTP(rw, r.WithContext(context.WithValue(r.Context(), reqIDKey{}, id)))
	})
}

type reqIDKey struct{}

func requestID(r *http.Request) string {
	id, _ := r.Context().Value(reqIDKey{}).(string)
	return id
}

type statusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (w *statusWriter) WriteHeader(c int) {
	w.status, w.wrote = c, true
	w.ResponseWriter.WriteHeader(c)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(200)
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func writeErr(w http.ResponseWriter, e *apiError) {
	if e.RetryAfterSec > 0 {
		w.Header().Set("Retry-After", strconv.FormatInt(e.RetryAfterSec, 10))
	}
	writeJSON(w, e.Status, errBody(e))
}

func errBody(e *apiError) map[string]any {
	return map[string]any{"error": map[string]any{"message": e.Message, "type": "gateway_error", "code": e.Code, "param": nil}}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// authenticate resolves the key and checks the role. If Postgres is down, every
// paid or admin request stops here.
func (s *Server) authenticate(r *http.Request, roles ...string) (*auth.Identity, *apiError) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	id, err := auth.FromRequest(ctx, s.Pool, r)
	if errors.Is(err, auth.ErrInvalid) {
		return nil, errf(401, "invalid_api_key", "missing or invalid API key")
	}
	if err != nil {
		return nil, errf(503, "database_unavailable", "the gateway database is unavailable; no request was sent")
	}
	for _, want := range roles {
		if id.Role == want {
			return id, nil
		}
	}
	return nil, errf(403, "forbidden", "this key's role may not do that")
}

func (s *Server) models(w http.ResponseWriter, r *http.Request) {
	id, e := s.authenticate(r, auth.Member)
	if e != nil {
		writeErr(w, e)
		return
	}
	list := []map[string]any{}
	for _, m := range id.Models {
		list = append(list, map[string]any{"id": m, "object": "model", "owned_by": "gateway"})
	}
	writeJSON(w, 200, map[string]any{"object": "list", "data": list})
}

// durable runs a ledger write that must not be lost. The first try is
// synchronous so callers normally see a settled ledger; if the database is
// unavailable it keeps retrying in the background. If every retry fails the
// attempt simply stays SENT, so the money stays held.
func (s *Server) durable(what, attempt string, f func(context.Context) error) {
	try := func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := f(ctx)
		if errors.Is(err, ledger.ErrTransition) {
			s.Log.Error("ledger refused transition", "op", what, "attempt", attempt)
			return true
		}
		if err != nil {
			s.Log.Warn("ledger write failed", "op", what, "attempt", attempt, "err", err.Error())
		}
		return err == nil
	}
	if try() {
		return
	}
	s.bg.Add(1)
	obs.Pending.Inc()
	go func() {
		defer s.bg.Done()
		defer obs.Pending.Dec()
		wait := 200 * time.Millisecond
		for range 12 {
			time.Sleep(wait)
			if try() {
				return
			}
			wait = min(wait*2, 10*time.Second)
		}
		s.Log.Error("ledger write abandoned; money stays held", "op", what, "attempt", attempt)
	}()
}
