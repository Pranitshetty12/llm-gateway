package provider

import (
	"context"
	"encoding/json"
	"io"

	"github.com/Pranitshetty12/budget-safe-llm-gateway/internal/ledger"
)

// openAI speaks the Chat Completions protocol.
type openAI struct{ base }

func (a *openAI) Check(*Request) error { return nil } // the gateway subset maps one to one

type oaRequest struct {
	Model    string    `json:"model"`
	Messages []Message `json:"messages"`
	// max_completion_tokens bounds visible plus reasoning tokens.
	MaxTokens   int64          `json:"max_completion_tokens"`
	Temperature *float64       `json:"temperature,omitempty"`
	TopP        *float64       `json:"top_p,omitempty"`
	Stop        []string       `json:"stop,omitempty"`
	Seed        *int64         `json:"seed,omitempty"`
	Stream      bool           `json:"stream,omitempty"`
	Options     *streamOptions `json:"stream_options,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type oaUsage struct {
	Prompt     *int64 `json:"prompt_tokens"`
	Completion *int64 `json:"completion_tokens"`
	Details    *struct {
		Cached int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

// usage returns nil unless every billable count is present and sane.
func (u *oaUsage) usage() *ledger.Usage {
	if u == nil || u.Prompt == nil || u.Completion == nil {
		return nil
	}
	out := ledger.Usage{Input: *u.Prompt, Output: *u.Completion}
	if u.Details != nil {
		out.Cached = u.Details.Cached
		out.Input -= out.Cached
	}
	if !out.Valid() {
		return nil
	}
	return &out
}

func oaFinish(s string) string {
	switch s {
	case "", "stop", "length", "content_filter":
		return s
	}
	return "stop"
}

func (a *openAI) Start(ctx context.Context, r *Request) (Stream, error) {
	body := oaRequest{Model: r.UpstreamModel, Messages: r.Messages, MaxTokens: r.MaxOutput, Temperature: r.Temperature,
		TopP: r.TopP, Stop: r.Stop, Seed: r.Seed, Stream: r.Stream}
	if r.Stream {
		body.Options = &streamOptions{true}
	}
	hdr := map[string]string{"X-Client-Request-Id": r.AttemptID}
	if a.key != "" {
		hdr["Authorization"] = "Bearer " + a.key
	}
	b, err := a.post(ctx, "/chat/completions", body, hdr)
	if err != nil {
		return nil, err
	}
	if r.Stream {
		return peek(&oaStream{sse: newSSE(b)})
	}
	defer b.Close()
	var resp struct {
		Choices []struct {
			Message struct {
				Content *string `json:"content"`
			} `json:"message"`
			Finish string `json:"finish_reason"`
		} `json:"choices"`
		Usage *oaUsage `json:"usage"`
	}
	if err := readJSON(b, a.o.MaxBody, &resp); err != nil {
		return nil, err
	}
	if len(resp.Choices) != 1 || resp.Choices[0].Message.Content == nil {
		return nil, uncertain("provider sent an unexpected response")
	}
	c := resp.Choices[0]
	return &oneShot{[]Event{{Delta: *c.Message.Content, Finish: oaFinish(c.Finish), Usage: resp.Usage.usage()}}}, nil
}

type oaStream struct {
	*sse
	done bool
}

func (s *oaStream) Close() { s.b.Close() }

func (s *oaStream) Next() (Event, error) {
	for !s.done {
		d, err := s.data()
		if err != nil {
			return Event{}, err
		}
		if d == "[DONE]" {
			s.done = true
			break
		}
		var c struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
				Finish string `json:"finish_reason"`
			} `json:"choices"`
			Usage *oaUsage        `json:"usage"`
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal([]byte(d), &c) != nil {
			return Event{}, uncertain("provider sent a malformed stream chunk")
		}
		if len(c.Error) > 0 {
			return Event{}, uncertain("provider reported a stream error")
		}
		e := Event{Usage: c.Usage.usage()}
		if len(c.Choices) > 0 {
			e.Delta, e.Finish = c.Choices[0].Delta.Content, oaFinish(c.Choices[0].Finish)
		}
		if e.Delta == "" && e.Finish == "" && e.Usage == nil {
			continue // role-only chunk: not output yet, so failover stays possible
		}
		return e, nil
	}
	return Event{}, io.EOF
}
