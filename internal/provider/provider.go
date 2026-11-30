// Package provider talks to model providers through one normalized interface.
package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Pranitshetty12/budget-safe-llm-gateway/internal/ledger"
)

// Message is one chat message. Only text content is supported.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Request is the normalized, already validated chat request.
type Request struct {
	AttemptID     string
	UpstreamModel string
	Messages      []Message
	MaxOutput     int64
	Temperature   *float64
	TopP          *float64
	Stop          []string
	Seed          *int64
	Stream        bool
}

// Event is one normalized piece of output.
type Event struct {
	Delta  string
	Finish string        // "stop", "length" or "content_filter" when the model is done
	Usage  *ledger.Usage // set once the provider reported billable usage
}

// Outcome says what is known about provider-side billing after a failure.
type Outcome int

const (
	// NotSent: no connection was obtained, so no byte can have been sent.
	NotSent Outcome = iota
	// Refused: the provider answered with a definitive refusal (see refusals).
	Refused
	// Uncertain: the provider may have processed and billed the request.
	Uncertain
)

// Error is a classified provider failure. Msg never contains provider text,
// which could echo prompts or credentials.
type Error struct {
	Outcome Outcome
	Status  int
	Retry   bool
	Msg     string
}

func (e *Error) Error() string { return e.Msg }

// refusals are statuses treated as "processed nothing, billed nothing". This is
// a documented assumption. Everything else that is not 200 stays UNKNOWN.
var refusals = map[int]bool{400: true, 401: true, 403: true, 404: true, 413: true, 422: true, 429: true}

// Stream yields events. Next returns io.EOF only after a complete response.
type Stream interface {
	Next() (Event, error)
	Close()
}

// Adapter is one provider protocol.
type Adapter interface {
	// Check returns a client-facing error for anything the provider cannot honor.
	Check(r *Request) error
	// Start sends the request and returns when the first event is ready.
	Start(ctx context.Context, r *Request) (Stream, error)
}

// Options bound how long and how much an adapter will read.
type Options struct {
	FirstByte time.Duration // until response headers
	Idle      time.Duration // between stream chunks
	MaxBody   int64         // non-streaming response size
}

// New builds the adapter for a provider kind.
func New(kind, baseURL, apiKey string, client *http.Client, o Options) (Adapter, error) {
	b := base{url: strings.TrimRight(baseURL, "/"), key: apiKey, client: client, o: o}
	switch kind {
	case "openai":
		return &openAI{b}, nil
	case "anthropic":
		return &anthropic{b}, nil
	}
	return nil, fmt.Errorf("unknown provider kind %q", kind)
}

type base struct {
	url, key string
	client   *http.Client
	o        Options
}

// post sends exactly one request. GetBody is cleared so the transport can never
// replay the body on another connection behind the ledger's back.
func (b *base) post(ctx context.Context, path string, body any, hdr map[string]string) (*respBody, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, &Error{Outcome: NotSent, Msg: "encode request"}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	var gotConn atomic.Bool
	tctx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { gotConn.Store(true) }})
	req, err := http.NewRequestWithContext(tctx, http.MethodPost, b.url+path, bytes.NewReader(raw))
	if err != nil {
		cancel(nil)
		return nil, &Error{Outcome: NotSent, Msg: "build request"}
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	timer := time.AfterFunc(b.o.FirstByte, func() { cancel(errTimeout) })
	resp, err := b.client.Do(req)
	timer.Stop()
	if err != nil {
		cause := context.Cause(ctx)
		cancel(nil)
		e := &Error{Outcome: Uncertain, Retry: true, Msg: "provider connection failed"}
		if !gotConn.Load() {
			e.Outcome = NotSent
		}
		if errors.Is(cause, errTimeout) {
			e.Msg = "provider timed out"
		}
		return nil, e
	}
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		cancel(nil)
		e := &Error{Outcome: Uncertain, Status: resp.StatusCode, Msg: fmt.Sprintf("provider returned HTTP %d", resp.StatusCode)}
		if refusals[resp.StatusCode] {
			e.Outcome = Refused
		}
		e.Retry = resp.StatusCode == 429 || resp.StatusCode >= 500 || resp.StatusCode == 401 || resp.StatusCode == 403
		return nil, e
	}
	return &respBody{rc: resp.Body, cancel: cancel, ctx: ctx, idle: b.o.Idle, ctype: resp.Header.Get("Content-Type")}, nil
}

var errTimeout = errors.New("timeout")

// respBody is a response body with an idle timeout on every read.
type respBody struct {
	rc     io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	idle   time.Duration
	ctype  string
}

func (b *respBody) Read(p []byte) (int, error) {
	t := time.AfterFunc(b.idle, func() { b.cancel(errTimeout) })
	n, err := b.rc.Read(p)
	t.Stop()
	if err != nil && errors.Is(context.Cause(b.ctx), errTimeout) {
		err = errTimeout
	}
	return n, err
}

func (b *respBody) Close() {
	b.cancel(nil)
	b.rc.Close()
}

func uncertain(msg string) *Error { return &Error{Outcome: Uncertain, Retry: true, Msg: msg} }

func readErr(err error) *Error {
	if errors.Is(err, errTimeout) {
		return uncertain("provider timed out")
	}
	return uncertain("provider response ended early")
}

// readJSON decodes a size-limited body.
func readJSON(b *respBody, limit int64, v any) error {
	raw, err := io.ReadAll(io.LimitReader(b, limit+1))
	if err != nil {
		return readErr(err)
	}
	if int64(len(raw)) > limit {
		return uncertain("provider response too large")
	}
	if json.Unmarshal(raw, v) != nil {
		return uncertain("provider sent malformed JSON")
	}
	return nil
}

// maxLine bounds memory per stream. Reading happens only when the client write
// finished, so a slow client pushes back on the provider through TCP.
const maxLine = 256 << 10

// sse reads server-sent events.
type sse struct {
	b  *respBody
	sc *bufio.Scanner
}

func newSSE(b *respBody) *sse {
	sc := bufio.NewScanner(b)
	sc.Buffer(make([]byte, 4<<10), maxLine)
	return &sse{b, sc}
}

// data returns the next data payload.
func (s *sse) data() (string, error) {
	for s.sc.Scan() {
		if d, ok := strings.CutPrefix(s.sc.Text(), "data:"); ok {
			return strings.TrimPrefix(d, " "), nil
		}
	}
	if err := s.sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return "", uncertain("provider stream chunk too large")
		}
		return "", readErr(err)
	}
	return "", uncertain("provider stream ended early")
}

// oneShot replays a complete non-streaming response as events.
type oneShot struct{ events []Event }

func (o *oneShot) Next() (Event, error) {
	if len(o.events) == 0 {
		return Event{}, io.EOF
	}
	e := o.events[0]
	o.events = o.events[1:]
	return e, nil
}
func (o *oneShot) Close() {}

// peeked returns a stream whose first event was already read, so a failure
// before any output is still a clean failover.
type peeked struct {
	first *Event
	Stream
}

func (p *peeked) Next() (Event, error) {
	if p.first != nil {
		e := *p.first
		p.first = nil
		return e, nil
	}
	return p.Stream.Next()
}

func peek(s Stream) (Stream, error) {
	e, err := s.Next()
	if err != nil {
		s.Close()
		if err == io.EOF {
			err = uncertain("provider sent no output")
		}
		return nil, err
	}
	return &peeked{&e, s}, nil
}
