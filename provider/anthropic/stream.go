package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/syedshariq-a/harness/provider"
	"github.com/syedshariq-a/harness/sse"
)

// stream turns the API's events into provider events.
type stream struct {
	ctx    context.Context
	body   io.ReadCloser
	events *sse.Reader

	queue  []provider.Event  // decoded but not yet returned
	blocks map[int]blockKind // content blocks that are open, by index
	usage  provider.Usage
	stop   string
	done   error // what Next returns once the queue is empty
}

type blockKind int

const (
	ignoredBlock blockKind = iota // thinking, server tools and types yet to come
	textKind
	toolUseKind
)

func newStream(ctx context.Context, body io.ReadCloser) *stream {
	return &stream{ctx: ctx, body: body, events: sse.NewReader(body), blocks: map[int]blockKind{}}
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
		Type string `json:"type"`
		Text string `json:"text"`
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"content_block"`
	Delta struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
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
		// Server tools send input_json_delta too, so the block has to match.
		switch kind := s.blocks[e.Index]; {
		case kind == textKind && e.Delta.Type == "text_delta":
			s.emit(provider.TextDelta{Text: e.Delta.Text})
		case kind == toolUseKind && e.Delta.Type == "input_json_delta":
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
	switch e.ContentBlock.Type {
	case "text":
		s.blocks[e.Index] = textKind
		if e.ContentBlock.Text != "" {
			s.emit(provider.TextDelta{Text: e.ContentBlock.Text})
		}
	case "tool_use":
		s.blocks[e.Index] = toolUseKind
		s.emit(provider.ToolCallStart{Index: e.Index, ID: e.ContentBlock.ID, Name: e.ContentBlock.Name})
	default:
		s.blocks[e.Index] = ignoredBlock
	}
}

func (s *stream) stopBlock(index int) {
	if s.blocks[index] == toolUseKind {
		s.emit(provider.ToolCallEnd{Index: index})
	}
	delete(s.blocks, index)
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
