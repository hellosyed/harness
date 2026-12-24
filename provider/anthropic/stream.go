package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/hellosyed/harness/provider"
	"github.com/hellosyed/harness/sse"
)

// stream turns the API's events into provider events.
type stream struct {
	ctx    context.Context
	body   io.ReadCloser
	events *sse.Reader

	queue  []provider.Event // decoded but not yet returned
	blocks map[int]*block   // content blocks that are open, by index
	usage  provider.Usage
	stop   string
	done   error // what Next returns once the queue is empty
}

type block struct {
	kind     blockKind
	thinking provider.Thinking // so far
}

type blockKind int

const (
	ignoredBlock blockKind = iota // server tools and types yet to come
	textKind
	thinkingKind
	toolUseKind
)

func newStream(ctx context.Context, body io.ReadCloser) *stream {
	return &stream{ctx: ctx, body: body, events: sse.NewReader(body), blocks: map[int]*block{}}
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

// advance reads one event from the API. It returns io.EOF only after
// message_stop, which is what tells a finished reply from a dropped connection.
func (s *stream) advance() error {
	ev, err := s.events.Next()
	switch {
	case errors.Is(err, io.EOF):
		return provider.ErrIncompleteStream
	case errors.Is(err, sse.ErrTooLarge):
		return fmt.Errorf("anthropic: %w", err)
	case err != nil:
		return connectionError(s.ctx, err)
	}
	return s.handle(ev)
}

type apiUsage struct {
	Input      *int64 `json:"input_tokens"`
	Output     *int64 `json:"output_tokens"`
	CacheRead  *int64 `json:"cache_read_input_tokens"`
	CacheWrite *int64 `json:"cache_creation_input_tokens"`
}

type apiEvent struct {
	Index   int `json:"index"`
	Message struct {
		Usage apiUsage `json:"usage"`
	} `json:"message"`
	ContentBlock struct {
		Type      string `json:"type"`
		Text      string `json:"text"`
		Thinking  string `json:"thinking"`
		Signature string `json:"signature"`
		Data      string `json:"data"`
		ID        string `json:"id"`
		Name      string `json:"name"`
	} `json:"content_block"`
	Delta struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		Signature   string `json:"signature"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage apiUsage `json:"usage"`
	Error apiError `json:"error"`
}

func (s *stream) handle(ev sse.Event) error {
	switch ev.Type {
	case "message_start", "content_block_start", "content_block_delta", "content_block_stop",
		"message_delta", "message_stop", "error":
	default:
		return nil // ping, and types added to the API later
	}
	var e apiEvent
	if err := json.Unmarshal([]byte(ev.Data), &e); err != nil {
		return fmt.Errorf("anthropic: malformed %s event: %w", ev.Type, err)
	}

	switch ev.Type {
	case "message_start":
		s.addUsage(e.Message.Usage)
	case "content_block_start":
		s.startBlock(e)
	case "content_block_delta":
		b := s.blocks[e.Index]
		if b == nil {
			return nil
		}
		// Server tools send input_json_delta too, so the block has to match.
		switch {
		case b.kind == textKind && e.Delta.Type == "text_delta":
			s.emit(provider.TextDelta{Text: e.Delta.Text})
		case b.kind == thinkingKind && e.Delta.Type == "thinking_delta":
			b.thinking.Text += e.Delta.Thinking
		case b.kind == thinkingKind && e.Delta.Type == "signature_delta":
			b.thinking.Signature += e.Delta.Signature
		case b.kind == toolUseKind && e.Delta.Type == "input_json_delta":
			s.emit(provider.ToolArgsDelta{Index: e.Index, JSON: e.Delta.PartialJSON})
		}
	case "content_block_stop":
		s.stopBlock(e.Index)
	case "message_delta":
		s.addUsage(e.Usage)
		if e.Delta.StopReason != "" {
			s.stop = e.Delta.StopReason
		}
	case "message_stop":
		return s.finish()
	case "error":
		return &Error{Type: e.Error.Type, Message: e.Error.Message}
	}
	return nil
}

func (s *stream) emit(ev provider.Event) { s.queue = append(s.queue, ev) }

func (s *stream) startBlock(e apiEvent) {
	b := &block{}
	s.blocks[e.Index] = b
	switch start := e.ContentBlock; start.Type {
	case "text":
		b.kind = textKind
		if start.Text != "" {
			s.emit(provider.TextDelta{Text: start.Text})
		}
	case "thinking":
		b.kind = thinkingKind
		b.thinking = provider.Thinking{Text: start.Thinking, Signature: start.Signature}
	case "redacted_thinking":
		b.kind = thinkingKind
		b.thinking = provider.Thinking{Redacted: start.Data}
	case "tool_use":
		b.kind = toolUseKind
		s.emit(provider.ToolCallStart{Index: e.Index, ID: start.ID, Name: start.Name})
	}
}

func (s *stream) stopBlock(index int) {
	b := s.blocks[index]
	if b == nil {
		return
	}
	delete(s.blocks, index)
	switch b.kind {
	case thinkingKind:
		// Without a signature the block was cut off, and the API would not take
		// it back.
		if b.thinking.Signature != "" || b.thinking.Redacted != "" {
			s.emit(b.thinking)
		}
	case toolUseKind:
		s.emit(provider.ToolCallEnd{Index: index})
	default:
	}
}

// addUsage takes over the counts that u has. They are running totals, and an
// event may leave some of them out.
func (s *stream) addUsage(u apiUsage) {
	before := s.usage
	for _, f := range []struct {
		from *int64
		to   *int64
	}{
		{u.Input, &s.usage.Input},
		{u.Output, &s.usage.Output},
		{u.CacheRead, &s.usage.CacheRead},
		{u.CacheWrite, &s.usage.CacheWrite},
	} {
		if f.from != nil {
			*f.to = *f.from
		}
	}
	if s.usage != before {
		s.emit(s.usage)
	}
}

func (s *stream) finish() error {
	var reason provider.StopReason
	switch s.stop {
	case "end_turn", "tool_use", "max_tokens", "stop_sequence":
		reason = provider.StopReason(s.stop)
	case "model_context_window_exceeded":
		reason = provider.StopMaxTokens // cut off as well, only by another limit
	case "refusal":
		return ErrRefused
	case "":
		return provider.ErrIncompleteStream
	default:
		return fmt.Errorf("anthropic: cannot handle stop reason %q", s.stop)
	}
	// The API can leave a tool call open at the end of a reply.
	open := make([]int, 0, len(s.blocks))
	for index := range s.blocks {
		open = append(open, index)
	}
	slices.Sort(open)
	for _, index := range open {
		s.stopBlock(index)
	}
	s.emit(provider.Stop{Reason: reason})
	return io.EOF
}
