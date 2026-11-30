package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/Pranitshetty12/budget-safe-llm-gateway/internal/provider"
)

// apiError is an OpenAI-shaped error.
type apiError struct {
	Status        int
	Code, Message string
	RetryAfterSec int64
}

func (e *apiError) Error() string { return e.Message }

func errf(status int, code, format string, a ...any) *apiError {
	return &apiError{Status: status, Code: code, Message: fmt.Sprintf(format, a...)}
}

// chatRequest is the whole supported subset. Unknown fields are rejected.
type chatRequest struct {
	Model               string          `json:"model"`
	Messages            []chatMessage   `json:"messages"`
	MaxTokens           *int64          `json:"max_tokens"`
	MaxCompletionTokens *int64          `json:"max_completion_tokens"`
	Temperature         *float64        `json:"temperature"`
	TopP                *float64        `json:"top_p"`
	Stop                json.RawMessage `json:"stop"`
	Seed                *int64          `json:"seed"`
	N                   *int64          `json:"n"`
	Stream              bool            `json:"stream"`
	StreamOptions       *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`

	stop      []string
	maxOutput int64 // 0 = use the route default
	messages  []provider.Message
}

type chatMessage struct {
	Role    string  `json:"role"`
	Content *string `json:"content"`
}

const maxMessages = 500

func parseChat(raw []byte) (*chatRequest, *apiError) {
	var q chatRequest
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&q); err != nil {
		if f, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
			return nil, errf(400, "unsupported_parameter", "parameter %s is not supported", f)
		}
		if te, ok := err.(*json.UnmarshalTypeError); ok {
			return nil, errf(400, "invalid_parameter", "parameter %q has an unsupported type", te.Field)
		}
		return nil, errf(400, "invalid_json", "request body is not valid JSON")
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errf(400, "invalid_json", "unexpected data after the JSON body")
	}
	bad := func(f string, a ...any) (*chatRequest, *apiError) {
		return nil, errf(400, "invalid_parameter", f, a...)
	}
	if q.Model == "" || len(q.Model) > 200 {
		return bad("model is required")
	}
	if len(q.Messages) == 0 || len(q.Messages) > maxMessages {
		return bad("messages must contain 1 to %d entries", maxMessages)
	}
	for i, m := range q.Messages {
		switch m.Role {
		case "system", "developer", "user", "assistant":
		default:
			return bad("messages[%d].role is not supported", i)
		}
		if m.Content == nil {
			return bad("messages[%d].content must be a string", i)
		}
		q.messages = append(q.messages, provider.Message{Role: m.Role, Content: *m.Content})
	}
	if q.N != nil && *q.N != 1 {
		return nil, errf(400, "unsupported_parameter", "only n=1 is supported")
	}
	if q.MaxTokens != nil && q.MaxCompletionTokens != nil {
		return bad("set only one of max_tokens and max_completion_tokens")
	}
	if p := q.MaxTokens; p != nil || q.MaxCompletionTokens != nil {
		if p == nil {
			p = q.MaxCompletionTokens
		}
		if *p < 1 {
			return bad("the output token limit must be positive")
		}
		q.maxOutput = *p
	}
	if t := q.Temperature; t != nil && (*t < 0 || *t > 2) {
		return bad("temperature must be between 0 and 2")
	}
	if t := q.TopP; t != nil && (*t < 0 || *t > 1) {
		return bad("top_p must be between 0 and 1")
	}
	if q.StreamOptions != nil && !q.Stream {
		return bad("stream_options requires stream=true")
	}
	if len(q.Stop) > 0 && string(q.Stop) != "null" {
		var one string
		if json.Unmarshal(q.Stop, &one) == nil {
			q.stop = []string{one}
		} else if json.Unmarshal(q.Stop, &q.stop) != nil || len(q.stop) > 4 {
			return bad("stop must be a string or up to four strings")
		}
		for _, s := range q.stop {
			if s == "" {
				return bad("stop sequences must not be empty")
			}
		}
	}
	return &q, nil
}

// inputBound is a conservative upper bound on prompt tokens. Byte-level
// tokenizers emit at most one token per UTF-8 byte; the constants cover chat
// formatting. docs/MONEY_MODEL.md lists this as an assumption.
func (q *chatRequest) inputBound() int64 {
	n := int64(256)
	for _, m := range q.messages {
		n += int64(len(m.Content)+len(m.Role)) + 16
	}
	return n
}
