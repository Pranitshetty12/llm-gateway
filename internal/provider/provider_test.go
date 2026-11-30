package provider

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var opts = Options{FirstByte: 300 * time.Millisecond, Idle: 300 * time.Millisecond, MaxBody: 1 << 20}

func adapterFor(t *testing.T, kind string, h http.HandlerFunc) Adapter {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	a, err := New(kind, srv.URL, "key", Guard{Allow: map[string]bool{"127.0.0.1": true}}.Client(10), opts)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func drain(s Stream) (text, finish string, usageSeen bool, err error) {
	for {
		e, err := s.Next()
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			return text, finish, usageSeen, err
		}
		text += e.Delta
		if e.Finish != "" {
			finish = e.Finish
		}
		usageSeen = usageSeen || e.Usage != nil
	}
}

func body(s string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, s) }
}

// Recorded-format fixtures for both protocols: what must succeed and what must
// be classified as uncertain.
func TestStreams(t *testing.T) {
	oa := `data: {"choices":[{"delta":{"role":"assistant","content":""}}]}` + "\n\n" + `data: {"choices":[{"delta":{"content":"hi"}}]}` + "\n\n"
	oaEnd := `data: {"choices":[{"delta":{},"finish_reason":"length"}]}` + "\n\n"
	oaUse := `data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":3}}}` + "\n\n"
	done := "data: [DONE]\n\n"
	an := `data: {"type":"message_start","message":{"usage":{"input_tokens":5,"output_tokens":1}}}` + "\n\n" +
		`data: {"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"hidden"}}` + "\n\n" +
		`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}` + "\n\n"
	anEnd := `data: {"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":2}}` + "\n\n"
	for _, c := range []struct {
		name, kind, body string
		usage, fails     bool
	}{
		{"openai ok", "openai", oa + oaEnd + oaUse + done, true, false},
		{"openai no usage", "openai", oa + oaEnd + done, false, false},
		{"openai no done", "openai", oa + oaEnd + oaUse, true, true},
		{"openai cut", "openai", oa, false, true},
		{"openai malformed", "openai", oa + "data: {oops\n\n", false, true},
		{"openai error event", "openai", oa + `data: {"error":{"message":"x"}}` + "\n\n", false, true},
		{"openai negative usage", "openai", oa + oaEnd + `data: {"choices":[],"usage":{"prompt_tokens":-5,"completion_tokens":2}}` + "\n\n" + done, false, false},
		{"openai cached above prompt", "openai", oa + oaEnd + `data: {"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":3}}}` + "\n\n" + done, false, false},
		{"openai huge line", "openai", oa + "data: " + strings.Repeat("x", maxLine+1) + "\n\n", false, true},
		{"anthropic ok", "anthropic", an + anEnd + `data: {"type":"message_stop"}` + "\n\n", true, false},
		{"anthropic cut", "anthropic", an, false, true},
		{"anthropic no stop", "anthropic", an + anEnd, true, true},
		{"anthropic error", "anthropic", an + `data: {"type":"error","error":{}}` + "\n\n", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, err := adapterFor(t, c.kind, body(c.body)).Start(context.Background(), &Request{Stream: true, MaxOutput: 5})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			text, finish, usage, err := drain(s)
			if text != "hi" || usage != c.usage || (err != nil) != c.fails {
				t.Fatalf("text=%q usage=%v err=%v", text, usage, err)
			}
			if !c.fails && finish != "length" {
				t.Fatalf("finish=%q", finish)
			}
			var pe *Error
			if c.fails && (!errors.As(err, &pe) || pe.Outcome != Uncertain) {
				t.Fatalf("must be uncertain: %v", err)
			}
		})
	}
}

func TestStatusClassification(t *testing.T) {
	for status, want := range map[int]Outcome{400: Refused, 401: Refused, 429: Refused, 500: Uncertain, 502: Uncertain, 503: Uncertain, 529: Uncertain, 302: Uncertain} {
		var hits atomic.Int32
		a := adapterFor(t, "openai", func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(status)
			io.WriteString(w, "SECRET-PROVIDER-TEXT")
		})
		_, err := a.Start(context.Background(), &Request{MaxOutput: 1})
		var pe *Error
		if !errors.As(err, &pe) || pe.Outcome != want || hits.Load() != 1 {
			t.Errorf("%d: %+v hits=%d", status, err, hits.Load())
		}
		if strings.Contains(err.Error(), "SECRET") {
			t.Error("provider text leaked into an error")
		}
	}
}

func TestNotSentOnlyWhenNoConnection(t *testing.T) {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := l.Addr().String()
	l.Close()
	cl := Guard{Allow: map[string]bool{"127.0.0.1": true}}.Client(1)
	a, _ := New("openai", "http://"+addr, "", cl, opts)
	_, err := a.Start(context.Background(), &Request{MaxOutput: 1})
	var pe *Error
	if !errors.As(err, &pe) || pe.Outcome != NotSent {
		t.Fatalf("refused connection must be NotSent: %v", err)
	}

	// Connected, then cut or silent: never NotSent, and never sent twice.
	for name, h := range map[string]http.HandlerFunc{
		"cut":    func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
		"silent": func(_ http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body); <-r.Context().Done() },
	} {
		var hits atomic.Int32
		a := adapterFor(t, "openai", func(w http.ResponseWriter, r *http.Request) { hits.Add(1); h(w, r) })
		_, err := a.Start(context.Background(), &Request{MaxOutput: 1})
		if !errors.As(err, &pe) || pe.Outcome != Uncertain || hits.Load() != 1 {
			t.Errorf("%s: %v hits=%d", name, err, hits.Load())
		}
	}
}

func TestIdleTimeout(t *testing.T) {
	a := adapterFor(t, "openai", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"hi"}}]}`+"\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	s, err := a.Start(context.Background(), &Request{Stream: true, MaxOutput: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, _, _, err = drain(s); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("want idle timeout, got %v", err)
	}
}

func TestAnthropicRejectsWhatItCannotHonor(t *testing.T) {
	a, _ := New("anthropic", "https://x.test", "", nil, opts)
	seed, hot := int64(1), 1.5
	u := []Message{{"user", "x"}}
	for i, r := range []*Request{{Messages: u, Seed: &seed}, {Messages: u, Temperature: &hot}, {Messages: append(u, Message{"system", "late"})}, {Messages: []Message{{"system", "x"}}}} {
		if a.Check(r) == nil {
			t.Errorf("case %d accepted", i)
		}
	}
	if err := a.Check(&Request{Messages: append([]Message{{"system", "s"}}, u...)}); err != nil {
		t.Error(err)
	}
}

func TestGuard(t *testing.T) {
	g := Guard{Allow: map[string]bool{"mock-a": true}}
	for _, bad := range []string{"", "ftp://x.com", "http://api.openai.com", "https://user:pw@api.openai.com", "https://127.0.0.1", "https://169.254.169.254/latest",
		"https://[::1]/", "https://10.0.0.1", "https://api.openai.com:8443", "https://x.com?a=b", "https://[::ffff:127.0.0.1]/", "https://100.64.0.1"} {
		if g.CheckURL(bad) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	for _, ok := range []string{"https://api.openai.com/v1", "http://mock-a:9000/v1"} {
		if err := g.CheckURL(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	// A public-looking name that resolves to a private address is blocked at dial time.
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true }))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	if _, err := g.Client(1).Get("http://localhost:" + port); err == nil || hit {
		t.Error("dialed a private address")
	}
}
