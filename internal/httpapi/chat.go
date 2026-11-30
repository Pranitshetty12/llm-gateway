package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/Pranitshetty12/llm-gateway/internal/auth"
	"github.com/Pranitshetty12/llm-gateway/internal/cache"
	"github.com/Pranitshetty12/llm-gateway/internal/failpoint"
	"github.com/Pranitshetty12/llm-gateway/internal/ids"
	"github.com/Pranitshetty12/llm-gateway/internal/ledger"
	"github.com/Pranitshetty12/llm-gateway/internal/obs"
	"github.com/Pranitshetty12/llm-gateway/internal/provider"
	"github.com/Pranitshetty12/llm-gateway/internal/router"
)

// call is one logical client request.
type call struct {
	s      *Server
	w      http.ResponseWriter
	id     string // logical request id
	claim  string // this HTTP call; fences end()
	who    *auth.Identity
	q      *chatRequest
	bound  int64
	est    int64 // tokens taken from the rate limit
	used   int64 // tokens the provider reported
	n      int   // provider attempts made
	stream bool  // response headers sent
	text   strings.Builder
	over   bool // text exceeded the cacheable size
	usage  *ledger.Usage
	finish string
	key    *cache.Key    // nil when this request may not use the cache
	ticket router.Ticket // breaker ticket of the current attempt
}

func (s *Server) chat(w http.ResponseWriter, r *http.Request) {
	ctx0, span := obs.Span(r.Context(), "chat")
	r = r.WithContext(ctx0)
	started, outcome, streamed := time.Now(), "rejected", "false"
	defer func() {
		span.SetAttributes(attribute.String("outcome", outcome))
		span.End()
		obs.Requests.WithLabelValues(outcome).Inc()
		obs.Duration.WithLabelValues(streamed).Observe(time.Since(started).Seconds())
	}()
	writeErr := func(w http.ResponseWriter, e *apiError) {
		outcome = e.Code
		writeErr(w, e)
	}
	who, e := s.authenticate(r, auth.Member)
	if e != nil {
		writeErr(w, e)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.Cfg.MaxBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeErr(w, errf(413, "body_too_large", "request body exceeds %d bytes", s.Cfg.MaxBody))
		} else {
			writeErr(w, errf(400, "invalid_body", "could not read the request body"))
		}
		return
	}
	q, e := parseChat(raw)
	if e != nil {
		writeErr(w, e)
		return
	}
	// The same answer for "not permitted" and "does not exist" hides other tenants' models.
	if !who.Allowed(q.Model) {
		writeErr(w, errf(403, "model_not_allowed", "this team may not use that model"))
		return
	}
	c := &call{s: s, w: w, who: who, q: q, bound: q.inputBound()}
	if q.Stream {
		streamed = "true"
	}
	routes, e := c.candidates()
	if e != nil {
		writeErr(w, e)
		return
	}
	for _, rt := range routes {
		c.est = max(c.est, c.bound+c.maxOut(rt))
	}
	retry, tooBig, err := s.Limiter.Take(r.Context(), who.TeamID, who.RPM, who.TPM, c.est)
	switch {
	case err != nil:
		e = errf(503, "rate_limiter_unavailable", "rate limits cannot be checked; request rejected")
	case tooBig:
		e = errf(429, "request_exceeds_token_limit", "request needs up to %d tokens, above the team's per-minute limit", c.est)
	case retry > 0:
		e = errf(429, "rate_limited", "team rate limit reached")
		e.RetryAfterSec = int64((retry + time.Second - 1) / time.Second)
	}
	if e != nil {
		writeErr(w, e)
		return
	}
	defer func() {
		if c.used > 0 || c.n == 0 {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			s.Limiter.GiveBack(ctx, who.TeamID, who.TPM, c.est-c.used)
			cancel()
		}
	}()

	key := r.Header.Get("Idempotency-Key")
	if len(key) > 255 {
		writeErr(w, errf(400, "invalid_idempotency_key", "Idempotency-Key is too long"))
		return
	}
	c.id = requestID(r)
	c.claim = c.id
	if e = c.begin(r.Context(), key, raw); e != nil {
		writeErr(w, e)
		return
	}
	w.Header().Set("X-Gateway-Request-Id", c.id)
	span.SetAttributes(attribute.String("request.id", c.id), attribute.String("model", q.Model))

	status, code := "FAILED", "internal_error"
	httpStatus := 500
	defer func() { c.end(status, httpStatus, code) }()

	// The context ends on client disconnect, total timeout or drain deadline.
	ctx, cancel := context.WithTimeout(r.Context(), s.Cfg.RequestTimeout)
	defer cancel()
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	defer context.AfterFunc(s.stopCtx, func() { stop(errShutdown) })()

	if hit := c.lookup(r, routes); hit != nil {
		e = c.serveHit(hit)
	} else {
		e = c.run(ctx, routes)
	}
	defer func() {
		outcome = strings.ToLower(status)
		if c.stream {
			obs.Streams.Dec()
		}
	}()
	switch {
	case e == nil:
		status, code, httpStatus = "COMPLETED", "", 200
	case r.Context().Err() != nil:
		status, code, httpStatus = "CANCELLED", "client_disconnected", 499
	case c.n == 0:
		status, code, httpStatus = "REJECTED", e.Code, e.Status
	default:
		code, httpStatus = e.Code, e.Status
	}
	if e == nil || r.Context().Err() != nil {
		return
	}
	if !c.stream {
		writeErr(w, e)
		return
	}
	// Output already started: end with an explicit error event and no [DONE].
	raw, _ = json.Marshal(errBody(e))
	c.write(fmt.Sprintf("event: error\ndata: %s\n\n", raw))
}

func (c *call) maxOut(rt router.Route) int64 {
	if c.q.maxOutput > 0 {
		return c.q.maxOutput
	}
	return rt.DefaultOutput
}

func (c *call) reserveCost(rt router.Route) int64 {
	n, err := rt.Price.Reserve(c.bound, c.maxOut(rt))
	if err != nil {
		return 1 << 60
	}
	return n
}

// candidates keeps the routes that can honor the request exactly and whose cost
// can be bounded. If none can, the client sees why.
func (c *call) candidates() ([]router.Route, *apiError) {
	all := c.s.Catalog.Routes(c.q.Model)
	if len(all) == 0 {
		return nil, errf(503, "no_provider", "no enabled provider serves this model")
	}
	var ok []router.Route
	var why *apiError
	for _, rt := range all {
		if c.q.maxOutput > rt.MaxOutput {
			why = errf(400, "invalid_parameter", "output limit exceeds this model's maximum of %d", rt.MaxOutput)
			continue
		}
		if _, err := rt.Price.Reserve(c.bound, c.maxOut(rt)); err != nil {
			why = errf(400, "unbounded_cost", "the cost of this model cannot be bounded, so it is rejected for hard-budget teams")
			continue
		}
		a, err := c.s.adapter(rt)
		if err != nil {
			why = errf(503, "no_provider", "the provider for this model is not configured")
			continue
		}
		if err := a.Check(&provider.Request{Messages: c.q.messages, Temperature: c.q.Temperature, TopP: c.q.TopP, Stop: c.q.stop, Seed: c.q.Seed}); err != nil {
			why = errf(400, "unsupported_parameter", "%s", err.Error())
			continue
		}
		ok = append(ok, rt)
	}
	if len(ok) == 0 {
		return nil, why
	}
	return c.s.Health.Order(c.who.RoutePolicy, ok, c.reserveCost), nil
}

// adapter returns the adapter for a route. Keys come from the environment only.
func (s *Server) adapter(rt router.Route) (provider.Adapter, error) {
	k := rt.Kind + "|" + rt.BaseURL + "|" + rt.KeyEnv
	if a, ok := s.adapters.Load(k); ok {
		return a.(provider.Adapter), nil
	}
	if err := s.Guard.CheckURL(rt.BaseURL); err != nil {
		return nil, err
	}
	var secret string
	if rt.KeyEnv != "" {
		if secret = os.Getenv(rt.KeyEnv); secret == "" {
			return nil, errors.New("provider key is not set")
		}
	}
	a, err := provider.New(rt.Kind, rt.BaseURL, secret, s.Client, provider.Options{FirstByte: s.Cfg.FirstByte, Idle: s.Cfg.Idle, MaxBody: 8 << 20})
	if err == nil {
		s.adapters.Store(k, a)
	}
	return a, err
}

// run makes a bounded number of separately funded attempts.
func (c *call) run(ctx context.Context, routes []router.Route) *apiError {
	var last *apiError
	i := 0
	for c.n < c.s.Cfg.MaxAttempts {
		var rt *router.Route
		for range routes { // next route whose breaker allows a call
			cand := &routes[i%len(routes)]
			i++
			if t, ok := c.s.Health.Allow(cand.ProviderID); ok {
				rt, c.ticket = cand, t
				break
			}
		}
		if rt == nil {
			if last == nil {
				last = errf(503, "all_providers_unavailable", "every provider for this model is failing; nothing was sent")
			}
			return last
		}
		if c.n >= len(routes) && !sleep(ctx, time.Duration(50<<c.n)*time.Millisecond+rand.N(50*time.Millisecond)) {
			c.s.Health.Neutral(c.ticket)
			return errf(504, "timeout", "request timed out")
		}
		retry, e := c.attempt(ctx, *rt)
		if e == nil {
			return nil
		}
		last = e
		if !retry || c.stream || ctx.Err() != nil {
			return last
		}
		c.s.event(rt.ProviderID, c.id, "attempt_failed", e.Code+": "+e.Message)
	}
	return last
}

// attempt funds, sends and closes one provider attempt.
func (c *call) attempt(ctx context.Context, rt router.Route) (retry bool, _ *apiError) {
	s := c.s
	defer s.Health.Neutral(c.ticket) // no effect if a real outcome was reported
	// Nothing from an earlier attempt may leak into this one.
	c.text.Reset()
	c.over = false
	c.finish, c.usage = "", nil
	out := c.maxOut(rt)
	amount, err := rt.Price.Reserve(c.bound, out)
	if err != nil {
		s.Health.Neutral(c.ticket)
		return false, errf(400, "unbounded_cost", "cost cannot be bounded")
	}
	id := ids.New()
	ctx, span := obs.Span(ctx, "attempt", attribute.String("provider", rt.Provider), attribute.String("attempt.id", id))
	defer span.End()
	failpoint.Hit("before_reserve")
	if ctx.Err() != nil {
		return false, errf(499, "client_disconnected", "client disconnected")
	}
	// A client disconnect must not cancel these writes halfway.
	dbctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dbWait)
	defer cancel()
	opctx, done := obs.Op(dbctx, "reserve")
	err = s.Budget.Reserve(opctx, ledger.Reservation{AttemptID: id, RequestID: c.id, TeamID: c.who.TeamID, ProviderID: rt.ProviderID,
		UpstreamModel: rt.Upstream, PriceID: rt.Price.ID, Amount: amount, InputBound: c.bound, MaxOutput: out})
	done()
	if err != nil {
		s.Health.Neutral(c.ticket)
		switch {
		case errors.Is(err, ledger.ErrInsufficient):
			return false, errf(402, "budget_exceeded", "the team budget cannot cover this request's maximum cost of %d micro-dollars", amount)
		case errors.Is(err, ledger.ErrNotOwner):
			return false, errf(409, "request_taken_over", "this request was taken over after a gateway failure")
		}
		// The commit may have happened even though we saw an error.
		s.releaseIfExists(id)
		return false, errf(503, "database_unavailable", "budget could not be reserved; nothing was sent")
	}
	failpoint.Hit("after_reserve")

	closed := false
	finish := func(u *ledger.Usage, err error) {
		if !closed {
			closed = true
			s.closeAttempt(id, rt, u, err)
		}
	}
	// A panic or early return after SENT leaves the outcome uncertain.
	sent := false
	defer func() {
		if sent {
			finish(nil, errors.New("handler aborted"))
		}
	}()

	opctx, done = obs.Op(dbctx, "send")
	err = s.Budget.MarkSent(opctx, id)
	done()
	if err != nil {
		s.Health.Neutral(c.ticket)
		// No network I/O has happened, whatever the database committed.
		s.durable("release", id, func(ctx context.Context) error {
			return s.Budget.ReleaseUnsent(ctx, id, true, "send was never started")
		})
		return false, errf(503, "database_unavailable", "the send could not be recorded; nothing was sent")
	}
	sent = true
	c.n++
	failpoint.Hit("after_sent")

	a, err := s.adapter(rt)
	if err != nil {
		s.Health.Neutral(c.ticket)
		finish(nil, &provider.Error{Outcome: provider.NotSent, Msg: "provider not configured"})
		return false, errf(503, "no_provider", "the provider for this model is not configured")
	}
	start := time.Now()
	st, err := a.Start(ctx, &provider.Request{AttemptID: id, UpstreamModel: rt.Upstream, Messages: c.q.messages, MaxOutput: out,
		Temperature: c.q.Temperature, TopP: c.q.TopP, Stop: c.q.stop, Seed: c.q.Seed, Stream: c.q.Stream})
	failpoint.Hit("after_response")
	if err != nil {
		finish(nil, err)
		return c.failed(ctx, rt, err)
	}
	defer st.Close()
	s.Health.Latency(rt.ProviderID, time.Since(start))
	usage, err := c.relay(rt, st)
	failpoint.Hit("before_settle")
	finish(usage, err) // usage wins over err: reported usage is always charged
	failpoint.Hit("after_settle")
	if usage != nil {
		c.used += usage.InputTotal() + usage.Output
	}
	if err != nil {
		var cw clientGone
		if errors.As(err, &cw) {
			return false, errf(499, "client_disconnected", "client disconnected")
		}
		return c.failed(ctx, rt, err)
	}
	if s.Health.Success(c.ticket) {
		s.event(rt.ProviderID, c.id, "breaker_closed", "")
	}
	c.usage = usage
	return false, c.complete(rt)
}

// failed classifies a provider failure for breaker and retry purposes.
func (c *call) failed(ctx context.Context, rt router.Route, err error) (retry bool, _ *apiError) {
	switch {
	case errors.Is(context.Cause(ctx), errShutdown):
		c.s.Health.Neutral(c.ticket)
		return false, errf(503, "gateway_shutdown", "the gateway shut down before the response finished")
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		c.s.Health.Neutral(c.ticket)
		return false, errf(504, "timeout", "request timed out")
	case ctx.Err() != nil:
		c.s.Health.Neutral(c.ticket)
		return false, errf(499, "client_disconnected", "client disconnected")
	}
	var pe *provider.Error
	if !errors.As(err, &pe) {
		pe = &provider.Error{Msg: "provider failed"}
	}
	if pe.Retry {
		if c.s.Health.Failure(c.ticket) {
			c.s.event(rt.ProviderID, c.id, "breaker_opened", pe.Msg)
		}
	} else {
		c.s.Health.Neutral(c.ticket)
	}
	code := "upstream_error"
	if c.stream {
		code = "upstream_stream_interrupted"
	}
	return pe.Retry, errf(502, code, "%s", pe.Msg)
}

// closeAttempt applies the money rules exactly once.
func (s *Server) closeAttempt(id string, rt router.Route, u *ledger.Usage, err error) {
	if u != nil {
		obs.Attempts.WithLabelValues(rt.Provider, "settled").Inc()
		charge := rt.Price.Charge(*u)
		s.durable("settle", id, func(ctx context.Context) error {
			ctx, done := obs.Op(ctx, "settle")
			over, err := s.Budget.Settle(ctx, id, charge, *u, "provider usage")
			done()
			if over {
				obs.Overruns.Inc()
				s.Log.Error("ALERT provider charged above reservation", "attempt", id, "charged_micro", charge)
			}
			return err
		})
		return
	}
	var pe *provider.Error
	outcome, reason := provider.Uncertain, "response without valid usage"
	if err != nil {
		reason = "outcome uncertain"
		if errors.As(err, &pe) {
			outcome, reason = pe.Outcome, pe.Msg
		}
	}
	obs.Attempts.WithLabelValues(rt.Provider, [...]string{"not_sent", "refused", "unknown"}[outcome]).Inc()
	failpoint.Hit("before_close")
	defer failpoint.Hit("after_close")
	s.durable("close", id, func(ctx context.Context) error {
		switch outcome {
		case provider.NotSent:
			return s.Budget.ReleaseUnsent(ctx, id, true, reason)
		case provider.Refused:
			_, err := s.Budget.Settle(ctx, id, 0, ledger.Usage{}, reason)
			return err
		}
		return s.Budget.MarkUnknown(ctx, id, reason)
	})
}

// dbWait exceeds the server-side statement_timeout (10s), so once it passes the
// statement can no longer commit.
const dbWait = 12 * time.Second

// twice runs a cleanup now and again after any statement still running on the
// server must have ended, because an ambiguous commit may land late.
func (s *Server) twice(f func()) {
	f()
	go func() {
		time.Sleep(dbWait)
		f()
	}()
}

// releaseIfExists cleans up a reservation whose commit is ambiguous.
func (s *Server) releaseIfExists(id string) {
	s.twice(func() { s.releaseOnce(id) })
}

func (s *Server) releaseOnce(id string) {
	s.durable("release", id, func(ctx context.Context) error {
		err := s.Budget.ReleaseUnsent(ctx, id, false, "reservation commit was ambiguous")
		if errors.Is(err, ledger.ErrTransition) {
			return nil // it never committed
		}
		return err
	})
}

func (s *Server) event(providerID, requestID, kind, detail string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := s.Pool.Exec(ctx, `INSERT INTO provider_events (provider_id, request_id, gateway_id, kind, detail) VALUES ($1,$2,$3,$4,$5)`,
		providerID, requestID, s.Ledger.Gateway, kind, detail); err != nil {
		s.Log.Warn("provider event not recorded", "kind", kind)
	}
}

func hashBody(team string, raw []byte) []byte {
	h := sha256.New()
	h.Write([]byte(team + "\x00"))
	h.Write(raw)
	return h.Sum(nil)
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
