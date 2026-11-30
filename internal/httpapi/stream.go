package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Pranitshetty12/llm-gateway/internal/cache"
	"github.com/Pranitshetty12/llm-gateway/internal/ledger"
	"github.com/Pranitshetty12/llm-gateway/internal/obs"
	"github.com/Pranitshetty12/llm-gateway/internal/provider"
	"github.com/Pranitshetty12/llm-gateway/internal/router"
)

// clientGone means writing to the client failed or timed out.
type clientGone struct{ error }

// relay copies output to the client. It reads the next chunk only after the
// previous write finished, so memory is bounded and a slow client slows the
// provider. Reported usage is returned even when a later step fails.
func (c *call) relay(rt router.Route, st provider.Stream) (usage *ledger.Usage, err error) {
	for {
		ev, err := st.Next()
		if err == io.EOF {
			if c.finish == "" {
				return usage, &provider.Error{Outcome: provider.Uncertain, Retry: usage == nil, Msg: "provider response had no finish reason"}
			}
			return usage, nil
		}
		if err != nil {
			return usage, err
		}
		if ev.Usage != nil {
			usage = ev.Usage
		}
		if ev.Finish != "" {
			c.finish = ev.Finish
		}
		if !c.q.Stream || c.key != nil && !c.over {
			c.text.WriteString(ev.Delta)
			if c.q.Stream && c.text.Len() > cache.MaxBytes { // keep stream memory bounded
				c.over = true
				c.text.Reset()
			}
		}
		if !c.q.Stream {
			continue
		}
		if ev.Delta != "" {
			if !c.stream {
				c.startStream(rt)
				if err := c.chunk(map[string]any{"role": "assistant", "content": ""}, nil); err != nil {
					return usage, clientGone{err}
				}
			}
			if err := c.chunk(map[string]any{"content": ev.Delta}, nil); err != nil {
				return usage, clientGone{err}
			}
		}
	}
}

func (c *call) headers(rt router.Route) {
	h := c.w.Header()
	h.Set("X-Gateway-Provider", rt.Provider)
	h.Set("X-Gateway-Attempts", strconv.Itoa(c.n))
}

// startStream commits to this provider. No failover is possible afterwards.
func (c *call) startStream(rt router.Route) {
	c.headers(rt)
	c.w.Header().Set("Content-Type", "text/event-stream")
	c.w.Header().Set("X-Accel-Buffering", "no")
	c.stream = true
	obs.Streams.Inc()
	c.w.WriteHeader(200)
}

func (c *call) chunk(delta map[string]any, finish *string) error {
	return c.data(map[string]any{"id": "chatcmpl-" + c.id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": c.q.Model,
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
}

func (c *call) data(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.write("data: " + string(raw) + "\n\n")
}

// write sends and flushes with a deadline, so a stalled client cannot hold a
// provider stream open forever.
func (c *call) write(s string) error {
	rc := http.NewResponseController(c.w)
	if err := rc.SetWriteDeadline(time.Now().Add(c.s.Cfg.Write)); err != nil {
		return err
	}
	if _, err := io.WriteString(c.w, s); err != nil {
		return err
	}
	return rc.Flush()
}

func usageJSON(u *ledger.Usage) map[string]any {
	return map[string]any{"prompt_tokens": u.InputTotal(), "completion_tokens": u.Output, "total_tokens": u.InputTotal() + u.Output,
		"prompt_tokens_details": map[string]any{"cached_tokens": u.Cached}}
}

// complete ends a successful response. The attempt is already closed.
func (c *call) complete(rt router.Route) *apiError {
	c.store()
	if !c.q.Stream {
		c.headers(rt)
		body := map[string]any{"id": "chatcmpl-" + c.id, "object": "chat.completion", "created": time.Now().Unix(), "model": c.q.Model,
			"choices": []any{map[string]any{"index": 0, "finish_reason": c.finish,
				"message": map[string]any{"role": "assistant", "content": c.text.String()}}}}
		if c.usage != nil {
			body["usage"] = usageJSON(c.usage)
		} else {
			c.w.Header().Set("X-Gateway-Cost", "unknown")
		}
		http.NewResponseController(c.w).SetWriteDeadline(time.Now().Add(c.s.Cfg.Write))
		writeJSON(c.w, 200, body)
		return nil
	}
	if !c.stream {
		c.startStream(rt) // finished without any text
	}
	c.chunk(map[string]any{}, &c.finish)
	if o := c.q.StreamOptions; o != nil && o.IncludeUsage && c.usage != nil {
		c.data(map[string]any{"id": "chatcmpl-" + c.id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": c.q.Model,
			"choices": []any{}, "usage": usageJSON(c.usage)})
	}
	c.write("data: [DONE]\n\n")
	return nil
}

// lookup returns a cached response when the team opted in. The key contains the
// team, so tenants can never see each other's entries.
func (c *call) lookup(r *http.Request, routes []router.Route) *cache.Entry {
	if !c.who.CacheEnabled || c.s.Cache == nil || r.Header.Get("X-Gateway-Cache") == "bypass" {
		return nil
	}
	ids := []string{}
	for _, rt := range routes {
		ids = append(ids, fmt.Sprintf("%s|%s|%d", rt.ProviderID, rt.Upstream, c.maxOut(rt)))
	}
	sort.Strings(ids)
	c.key = &cache.Key{Team: c.who.TeamID, Model: c.q.Model, Routes: ids, Messages: c.q.messages, Temperature: c.q.Temperature,
		TopP: c.q.TopP, Stop: c.q.stop, Seed: c.q.Seed}
	ctx, cancel := context.WithTimeout(r.Context(), 500*time.Millisecond)
	defer cancel()
	hit := c.s.Cache.Get(ctx, *c.key)
	result := "miss"
	if hit != nil {
		result = "hit"
	}
	obs.Cache.WithLabelValues(result).Inc()
	c.w.Header().Set("X-Gateway-Cache", result)
	return hit
}

// serveHit answers from the cache: no attempt, no cost.
func (c *call) serveHit(e *cache.Entry) *apiError {
	c.finish, c.usage, c.key = e.Finish, &e.Usage, nil
	rt := router.Route{Provider: "cache"}
	if !c.q.Stream {
		c.text.WriteString(e.Text)
		return c.complete(rt)
	}
	c.startStream(rt)
	if c.chunk(map[string]any{"role": "assistant", "content": e.Text}, nil) != nil {
		return errf(499, "client_disconnected", "client disconnected")
	}
	return c.complete(rt)
}

// store caches a response that completed with valid usage.
func (c *call) store() {
	if c.key == nil || c.usage == nil || c.over {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	c.s.Cache.Put(ctx, *c.key, cache.Entry{Text: c.text.String(), Finish: c.finish, Usage: *c.usage})
}

// begin records the logical request and enforces idempotency.
func (c *call) begin(ctx context.Context, key string, raw []byte) *apiError {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dbWait)
	defer cancel()
	s := c.s
	var k *string
	var hash []byte
	if key != "" {
		k, hash = &key, hashBody(c.who.TeamID, raw)
	}
	down := errf(503, "database_unavailable", "the gateway database is unavailable; nothing was sent")
	tag, err := s.Pool.Exec(ctx, `
		INSERT INTO requests (id, org_id, team_id, api_key_id, gateway_id, model, stream, idempotency_key, body_hash, claim)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$1) ON CONFLICT (team_id, idempotency_key) DO NOTHING`,
		c.id, c.who.OrgID, c.who.TeamID, c.who.KeyID, s.Ledger.Gateway, c.q.Model, c.q.Stream, k, hash)
	if err != nil {
		s.twice(func() { c.end("REJECTED", 503, "database_unavailable") }) // it may have committed
		return down
	}
	if tag.RowsAffected() == 1 {
		return nil
	}

	var id, status string
	var same bool
	err = s.Pool.QueryRow(ctx, `SELECT id::text, status, body_hash = $3 FROM requests WHERE team_id = $1 AND idempotency_key = $2`,
		c.who.TeamID, key, hash).Scan(&id, &status, &same)
	if err != nil {
		return down
	}
	if !same {
		return errf(409, "idempotency_conflict", "this Idempotency-Key was already used with a different body")
	}
	if status == "IN_PROGRESS" {
		return errf(409, "idempotency_in_progress", "request %s with this Idempotency-Key is still running", id)
	}
	// Resume the same logical request only if no attempt can have reached a
	// provider. The row lock makes one of several racing retries win.
	err = s.Pool.QueryRow(ctx, `
		UPDATE requests SET status = 'IN_PROGRESS', gateway_id = $2, claim = $3, http_status = NULL, error_code = NULL, finished_at = NULL
		WHERE id = $1 AND status IN ('REJECTED','FAILED','INTERRUPTED','CANCELLED')
		  AND NOT EXISTS (SELECT 1 FROM attempts a WHERE a.request_id = $1 AND (a.state <> 'RELEASED' OR a.reason LIKE 'reconciled%'))
		RETURNING id::text`, id, s.Ledger.Gateway, c.claim).Scan(&c.id)
	if err == nil {
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		c.id = id
		s.twice(func() { c.end("REJECTED", 503, "database_unavailable") })
		return down
	}
	// Another retry may have won the race and be running right now.
	if err := s.Pool.QueryRow(ctx, `SELECT status FROM requests WHERE id = $1`, id).Scan(&status); err != nil {
		return down
	}
	if status == "IN_PROGRESS" {
		return errf(409, "idempotency_in_progress", "request %s with this Idempotency-Key is still running", id)
	}
	// Responses are not stored, so a finished request cannot be replayed.
	return errf(409, "idempotency_finished", "request %s with this Idempotency-Key already ended as %s; it will not run again", id, status)
}

// end records how the logical request finished.
func (c *call) end(status string, http int, code string) {
	c.s.durable("end", c.id, func(ctx context.Context) error {
		_, err := c.s.Pool.Exec(ctx, `UPDATE requests SET status = $2, http_status = $3, error_code = nullif($4, ''), finished_at = now()
			WHERE id = $1 AND claim = $5 AND status = 'IN_PROGRESS'`, c.id, status, http, code, c.claim)
		return err
	})
}
