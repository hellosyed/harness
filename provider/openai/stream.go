package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/syedshariq-a/harness/provider"
	"github.com/syedshariq-a/harness/sse"
)

// stream turns the chunks of the API into provider events.
type stream struct {
	ctx    context.Context
	body   io.ReadCloser
	events *sse.Reader

	queue   []provider.Event // decoded but not yet returned
	calls   []openCall       // tool calls so far; a call's place is its index in our events
	finish  string
	refused bool
	done    error // what Next returns once the queue is empty
}

type openCall struct {
	index int // the one the server uses
	id    string
}

func newStream(ctx context.Context, body io.ReadCloser) *stream {
	return &stream{ctx: ctx, body: body, events: sse.NewReader(body)}
}

func (s *stream) Close() error { return s.body.Close() }

func (s *stream) Next() (provider.Event, error) {
	for len(s.queue) == 0 {
		if s.done != nil {
			return nil, s.done
		}
		s.done = s.advance()
	}
	ev := s.queue[0]
	s.queue = s.queue[1:]
	return ev, nil
}

// advance reads one chunk. It returns io.EOF only after [DONE], which is what
// tells a finished reply from a dropped connection. The finish reason is not
// enough, because the usage comes after it.
func (s *stream) advance() error {
	ev, err := s.events.Next()
	switch {
	case errors.Is(err, io.EOF):
		return provider.ErrIncompleteStream
	case errors.Is(err, sse.ErrTooLarge):
		return fmt.Errorf("openai: %w", err)
	case err != nil:
		return connectionError(s.ctx, err)
	case ev.Data == "[DONE]":
		return s.end()
	}
	return s.handle(ev.Data)
}

type apiChunk struct {
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Content   string         `json:"content"`
			Refusal   string         `json:"refusal"`
			ToolCalls []apiCallDelta `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		Prompt     int64 `json:"prompt_tokens"`
		Completion int64 `json:"completion_tokens"`
		Details    struct {
			Cached     int64 `json:"cached_tokens"`
			CacheWrite int64 `json:"cache_write_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error json.RawMessage `json:"error"`
}

type apiCallDelta struct {
	Index    int         `json:"index"`
	ID       string      `json:"id"`
	Function apiFunction `json:"function"`
}

func (s *stream) handle(data string) error {
	var c apiChunk
	if err := json.Unmarshal([]byte(data), &c); err != nil {
		return fmt.Errorf("openai: malformed chunk: %w", err)
	}
	if len(c.Error) > 0 && string(c.Error) != "null" {
		return newError(0, c.Error)
	}
	for _, choice := range c.Choices {
		if choice.Index != 0 {
			continue // only one was asked for
		}
		if choice.Delta.Content != "" {
			s.emit(provider.TextDelta{Text: choice.Delta.Content})
		}
		s.refused = s.refused || choice.Delta.Refusal != ""
		for _, d := range choice.Delta.ToolCalls {
			s.toolCall(d)
		}
		if choice.FinishReason != "" {
			s.finish = choice.FinishReason
		}
	}
	if u := c.Usage; u != nil {
		// Here the prompt includes the cached tokens, in ours it does not.
		s.emit(provider.Usage{
			Input:      max(0, u.Prompt-u.Details.Cached-u.Details.CacheWrite),
			Output:     u.Completion,
			CacheRead:  u.Details.Cached,
			CacheWrite: u.Details.CacheWrite,
		})
	}
	return nil
}

func (s *stream) emit(ev provider.Event) { s.queue = append(s.queue, ev) }

// toolCall takes in a piece of a tool call. The first piece has the id and the
// name. Some servers give parallel calls the same index, so another id with a
// name also starts another call. An id alone does not, since servers may send a
// new one with every piece.
func (s *stream) toolCall(d apiCallDelta) {
	at := -1
	for i, c := range s.calls {
		if c.index == d.Index {
			at = i // the latest one with this index
		}
	}
	if at < 0 || (d.Function.Name != "" && d.ID != "" && d.ID != s.calls[at].id) {
		at = len(s.calls)
		s.calls = append(s.calls, openCall{index: d.Index, id: d.ID})
		s.emit(provider.ToolCallStart{Index: at, ID: d.ID, Name: d.Function.Name})
	}
	if d.Function.Arguments != "" {
		s.emit(provider.ToolArgsDelta{Index: at, JSON: d.Function.Arguments})
	}
}

func (s *stream) end() error {
	var reason provider.StopReason
	switch s.finish {
	case "stop":
		reason = provider.StopEndTurn
		if len(s.calls) > 0 {
			reason = provider.StopToolUse // some servers do not tell the two apart
		}
	case "tool_calls":
		reason = provider.StopToolUse
	case "length":
		reason = provider.StopMaxTokens
	case "content_filter":
		return ErrRefused
	case "":
		return provider.ErrIncompleteStream
	default:
		return fmt.Errorf("openai: cannot handle finish reason %q", s.finish)
	}
	if s.refused {
		return ErrRefused
	}
	// Nothing marks the end of a single call.
	for i := range s.calls {
		s.emit(provider.ToolCallEnd{Index: i})
	}
	s.emit(provider.Stop{Reason: reason})
	return io.EOF
}
