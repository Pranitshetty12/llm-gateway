// Command mock is a configurable fake provider speaking the OpenAI and Anthropic
// wire formats. It is a test double: it proves nothing about real billing.
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// Behavior is set at runtime through PUT /control.
type Behavior struct {
	Mode      string `json:"mode"`       // ok, status, no_finish, hang, malformed, disconnect, no_usage, overbill
	Status    int    `json:"status"`     // for mode=status
	LatencyMS int    `json:"latency_ms"` // before the first byte
	ChunkMS   int    `json:"chunk_ms"`   // between stream chunks
	Chunks    int    `json:"chunks"`     // output chunks; also output tokens unless out_tokens is set
	OutTokens int64  `json:"out_tokens"` // reported output tokens; 0 = chunks; -1 = the full maximum
	InTokens  int64  `json:"in_tokens"`  // reported input tokens; 0 = one per four bytes
	FailNext  int    `json:"fail_next"`  // apply mode only to the next N requests, then ok
	Barrier   bool   `json:"barrier"`    // hold every request until POST /release
	ChunkSize int    `json:"chunk_size"` // bytes per chunk, for backpressure tests
}

type usage struct{ Input, Cached, CacheWrite, Output int64 }

type server struct {
	mu                  sync.Mutex
	b                   Behavior
	release             chan struct{}
	inflight            int
	calls               int
	canceled            int
	written             int64
	billedIn, billedOut int64
	authSeen            bool
	since               time.Time
	billed              map[string]usage // attempt id -> usage, kept across /control
	seen                map[string]int   // attempt id -> times received
}

func main() {
	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = ":9000"
	}
	s := &server{b: Behavior{Mode: "ok", Chunks: 8}, release: make(chan struct{}), seen: map[string]int{}, since: time.Now(), billed: map[string]usage{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) { s.chat(w, r, false) })
	mux.HandleFunc("POST /v1/messages", func(w http.ResponseWriter, r *http.Request) { s.chat(w, r, true) })
	mux.HandleFunc("PUT /control", s.control)
	mux.HandleFunc("POST /release", s.doRelease)
	mux.HandleFunc("GET /stats", s.stats)
	mux.HandleFunc("GET /usage", s.usage)
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	log.Printf("mock provider on %s", addr)
	log.Fatal((&http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}).ListenAndServe())
}

func (s *server) control(w http.ResponseWriter, r *http.Request) {
	b := Behavior{Mode: "ok", Chunks: 8}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&b); err != nil {
		http.Error(w, "bad control body", 400)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b = b
	s.calls, s.canceled, s.written, s.seen = 0, 0, 0, map[string]int{}
	s.billedIn, s.billedOut = 0, 0
	if b.Barrier {
		s.release = make(chan struct{})
	}
}

func (s *server) doRelease(http.ResponseWriter, *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b.Barrier = false
	select {
	case <-s.release:
	default:
		close(s.release)
	}
}

func (s *server) stats(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dup := 0
	for _, n := range s.seen {
		if n > 1 {
			dup++
		}
	}
	json.NewEncoder(w).Encode(map[string]any{"inflight": s.inflight, "calls": s.calls, "canceled": s.canceled,
		"bytes_written": s.written, "duplicate_attempts": dup,
		"auth_seen": s.authSeen, "billed_in": s.billedIn, "billed_out": s.billedOut})
}

// usage is a complete billing export since this mock started.
func (s *server) usage(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := []map[string]any{}
	for id, u := range s.billed {
		list = append(list, map[string]any{"id": id, "usage": u})
	}
	json.NewEncoder(w).Encode(map[string]any{"from": s.since, "to": time.Now(), "entries": list})
}

func (s *server) chat(w http.ResponseWriter, r *http.Request, anth bool) {
	var req struct {
		Model     string            `json:"model"`
		Messages  []json.RawMessage `json:"messages"`
		System    string            `json:"system"`
		Max       int64             `json:"max_completion_tokens"`
		MaxTokens int64             `json:"max_tokens"`
		Stream    bool              `json:"stream"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req); err != nil {
		http.Error(w, "bad request", 400)
		return
	}
	limit := max(req.Max, req.MaxTokens)

	s.mu.Lock()
	b := s.b
	if s.b.FailNext > 0 {
		s.b.FailNext--
		if s.b.FailNext == 0 {
			s.b.Mode = "ok"
		}
	}
	s.calls++
	s.inflight++
	if r.Header.Get("Authorization") != "" || r.Header.Get("X-Api-Key") != "" {
		s.authSeen = true
	}
	if id := r.Header.Get("X-Client-Request-Id"); id != "" {
		s.seen[id]++
	}
	release := s.release
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.inflight--
		if r.Context().Err() != nil {
			s.canceled++
		}
		s.mu.Unlock()
	}()

	if b.Barrier {
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
	}
	if !sleep(r, b.LatencyMS) {
		return
	}
	switch b.Mode {
	case "status":
		http.Error(w, `{"error":{"message":"mock failure"}}`, b.Status)
		return
	case "hang":
		<-r.Context().Done()
		return
	case "malformed":
		if !req.Stream {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"mess`)
			return
		}
	}

	in := b.InTokens
	if in == 0 {
		n := len(req.System)
		for _, m := range req.Messages {
			n += len(m)
		}
		in = int64(n/4 + 1)
	}
	chunks := int(min(int64(b.Chunks), limit))
	out := b.OutTokens
	switch {
	case out == 0:
		out = int64(chunks)
	case out < 0:
		out = limit
	}
	if b.Mode == "overbill" {
		out = limit * 10
	}
	// The mock's own truth: from here on it considers the request billable.
	s.mu.Lock()
	s.billedIn += in
	s.billedOut += out
	if id := r.Header.Get("X-Client-Request-Id"); id != "" && len(s.billed) < 200_000 {
		s.billed[id] = usage{Input: in, Output: out}
	}
	s.mu.Unlock()
	word := "mock "
	if b.ChunkSize > 0 {
		word = strings.Repeat("x", b.ChunkSize)
	}
	if !req.Stream {
		s.full(w, b, anth, req.Model, strings.Repeat(word, chunks), in, out)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	rc := http.NewResponseController(w)
	send := func(v any) bool {
		raw, _ := json.Marshal(v)
		n, err := fmt.Fprintf(w, "data: %s\n\n", raw)
		s.mu.Lock()
		s.written += int64(n)
		s.mu.Unlock()
		return err == nil && rc.Flush() == nil
	}
	type m = map[string]any
	if anth {
		send(m{"type": "message_start", "message": m{"usage": m{"input_tokens": in, "output_tokens": 1}}})
	} else {
		send(m{"choices": []m{{"index": 0, "delta": m{"role": "assistant", "content": ""}}}})
	}
	for i := range chunks {
		if i == chunks/2 {
			if b.Mode == "malformed" {
				fmt.Fprint(w, "data: {not json\n\n")
				return
			}
			if b.Mode == "disconnect" {
				panic(http.ErrAbortHandler)
			}
		}
		v := m{"choices": []m{{"index": 0, "delta": m{"content": word}}}}
		if anth {
			v = m{"type": "content_block_delta", "delta": m{"type": "text_delta", "text": word}}
		}
		if !send(v) || !sleep(r, b.ChunkMS) {
			return
		}
	}
	if anth {
		d := m{"type": "message_delta", "delta": m{"stop_reason": "end_turn"}}
		if b.Mode != "no_usage" {
			d["usage"] = m{"output_tokens": out}
		}
		send(d)
		send(m{"type": "message_stop"})
		return
	}
	send(m{"choices": []m{{"index": 0, "delta": m{}, "finish_reason": "stop"}}})
	if b.Mode != "no_usage" {
		send(m{"choices": []m{}, "usage": m{"prompt_tokens": in, "completion_tokens": out}})
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func (s *server) full(w http.ResponseWriter, b Behavior, anth bool, model, text string, in, out int64) {
	type m = map[string]any
	if b.Mode == "disconnect" {
		panic(http.ErrAbortHandler)
	}
	v := m{"model": model, "choices": []m{{"index": 0, "message": m{"role": "assistant", "content": text}, "finish_reason": "stop"}}}
	u := m{"prompt_tokens": in, "completion_tokens": out}
	if anth {
		v = m{"model": model, "content": []m{{"type": "text", "text": text}}, "stop_reason": "end_turn"}
		u = m{"input_tokens": in, "output_tokens": out}
	}
	if b.Mode == "no_finish" {
		v["choices"].([]m)[0]["finish_reason"] = nil
		delete(u, "completion_tokens")
	}
	if b.Mode != "no_usage" {
		v["usage"] = u
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func sleep(r *http.Request, ms int) bool {
	if ms <= 0 {
		return r.Context().Err() == nil
	}
	select {
	case <-time.After(time.Duration(ms) * time.Millisecond):
		return true
	case <-r.Context().Done():
		return false
	}
}
