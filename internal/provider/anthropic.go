package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/Pranitshetty12/llm-gateway/internal/ledger"
)

// anthropic speaks the Messages API.
type anthropic struct{ base }

// Check rejects what the Messages API cannot honor instead of dropping it.
func (a *anthropic) Check(r *Request) error {
	if r.Seed != nil {
		return errors.New("seed is not supported by this provider")
	}
	if r.Temperature != nil && *r.Temperature > 1 {
		return errors.New("temperature above 1 is not supported by this provider")
	}
	seen := false
	for _, m := range r.Messages {
		if m.Role == "user" || m.Role == "assistant" {
			seen = true
		} else if seen {
			return errors.New("system messages must come first for this provider")
		}
	}
	if !seen {
		return errors.New("at least one user message is required by this provider")
	}
	return nil
}

type anRequest struct {
	Model       string    `json:"model"`
	System      string    `json:"system,omitempty"`
	Messages    []Message `json:"messages"`
	MaxTokens   int64     `json:"max_tokens"` // includes thinking tokens
	Temperature *float64  `json:"temperature,omitempty"`
	TopP        *float64  `json:"top_p,omitempty"`
	Stop        []string  `json:"stop_sequences,omitempty"`
	Stream      bool      `json:"stream,omitempty"`
}

type anUsage struct {
	Input      *int64 `json:"input_tokens"`
	Cached     int64  `json:"cache_read_input_tokens"`
	CacheWrite int64  `json:"cache_creation_input_tokens"`
	Output     *int64 `json:"output_tokens"`
}

func (u *anUsage) usage() *ledger.Usage {
	if u == nil || u.Input == nil || u.Output == nil {
		return nil
	}
	out := ledger.Usage{Input: *u.Input, Cached: u.Cached, CacheWrite: u.CacheWrite, Output: *u.Output}
	if !out.Valid() {
		return nil
	}
	return &out
}

func anFinish(s string) string {
	switch s {
	case "":
		return ""
	case "max_tokens", "model_context_window_exceeded":
		return "length"
	case "refusal":
		return "content_filter"
	}
	return "stop"
}

func (a *anthropic) Start(ctx context.Context, r *Request) (Stream, error) {
	body := anRequest{Model: r.UpstreamModel, MaxTokens: r.MaxOutput, Temperature: r.Temperature, TopP: r.TopP, Stop: r.Stop, Stream: r.Stream}
	var system []string
	for _, m := range r.Messages {
		if m.Role == "user" || m.Role == "assistant" {
			body.Messages = append(body.Messages, m)
		} else {
			system = append(system, m.Content)
		}
	}
	body.System = strings.Join(system, "\n\n")
	b, err := a.post(ctx, "/messages", body, map[string]string{"X-Client-Request-Id": r.AttemptID, "X-Api-Key": a.key, "Anthropic-Version": "2023-06-01"})
	if err != nil {
		return nil, err
	}
	if r.Stream {
		return peek(&anStream{sse: newSSE(b)})
	}
	defer b.Close()
	var resp struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Stop  string   `json:"stop_reason"`
		Usage *anUsage `json:"usage"`
	}
	if err := readJSON(b, a.o.MaxBody, &resp); err != nil {
		return nil, err
	}
	if resp.Stop == "" {
		return nil, uncertain("provider sent an unexpected response")
	}
	var text strings.Builder
	for _, c := range resp.Content {
		if c.Type == "text" {
			text.WriteString(c.Text)
		}
	}
	return &oneShot{[]Event{{Delta: text.String(), Finish: anFinish(resp.Stop), Usage: resp.Usage.usage()}}}, nil
}

type anStream struct {
	*sse
	input anUsage // from message_start; output arrives cumulatively in message_delta
	done  bool
}

func (s *anStream) Close() { s.b.Close() }

func (s *anStream) Next() (Event, error) {
	for !s.done {
		d, err := s.data()
		if err != nil {
			return Event{}, err
		}
		var c struct {
			Type    string `json:"type"`
			Message struct {
				Usage *anUsage `json:"usage"`
			} `json:"message"`
			Delta struct {
				Type string `json:"type"`
				Text string `json:"text"`
				Stop string `json:"stop_reason"`
			} `json:"delta"`
			Usage *anUsage `json:"usage"`
		}
		if json.Unmarshal([]byte(d), &c) != nil {
			return Event{}, uncertain("provider sent a malformed stream chunk")
		}
		switch c.Type {
		case "message_start":
			if c.Message.Usage != nil {
				s.input = *c.Message.Usage
			}
		case "content_block_delta":
			if c.Delta.Type == "text_delta" && c.Delta.Text != "" {
				return Event{Delta: c.Delta.Text}, nil
			}
		case "message_delta":
			e := Event{Finish: anFinish(c.Delta.Stop)}
			// Usage counts as final only together with a stop reason.
			if c.Usage != nil && e.Finish != "" {
				u := *c.Usage
				if u.Input == nil {
					u.Input, u.Cached, u.CacheWrite = s.input.Input, s.input.Cached, s.input.CacheWrite
				}
				e.Usage = u.usage()
			}
			if e.Finish != "" || e.Usage != nil {
				return e, nil
			}
		case "message_stop":
			s.done = true
		case "error":
			return Event{}, uncertain("provider reported a stream error")
		}
	}
	return Event{}, io.EOF
}
