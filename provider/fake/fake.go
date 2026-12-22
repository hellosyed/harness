// Package fake is a scripted model for tests.
package fake

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"

	"github.com/syedshariq-a/harness/provider"
)

// ErrScriptExhausted reports a model call beyond the end of the script.
var ErrScriptExhausted = errors.New("fake: no turns left in the script")

// Turn is one scripted reply. When Stop is empty it is worked out from Parts.
type Turn struct {
	Parts []provider.Part
	Usage provider.Usage
	Stop  provider.StopReason
}

// Say is a turn that answers with text.
func Say(text string) Turn {
	return Turn{Parts: []provider.Part{provider.Text{Text: text}}}
}

// Call is a turn that asks for tools.
func Call(calls ...provider.ToolCall) Turn {
	var t Turn
	for _, c := range calls {
		t.Parts = append(t.Parts, c)
	}
	return t
}

// Provider replays a script, one turn per call.
type Provider struct {
	next func(call int) (Turn, bool)

	mu       sync.Mutex
	requests []provider.Request
}

// New returns a provider that plays the turns in order and then fails with
// ErrScriptExhausted.
func New(turns ...Turn) *Provider {
	return &Provider{next: func(call int) (Turn, bool) {
		if call >= len(turns) {
			return Turn{}, false
		}
		return turns[call], true
	}}
}

// Forever returns a provider that answers every call with the same turn.
func Forever(turn Turn) *Provider {
	return &Provider{next: func(int) (Turn, bool) { return turn, true }}
}

// Requests returns the requests received so far.
func (p *Provider) Requests() []provider.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.requests)
}

// Stream implements provider.Provider.
func (p *Provider) Stream(ctx context.Context, req provider.Request) (provider.Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	turn, ok := p.next(len(p.requests))
	p.requests = append(p.requests, req)
	if !ok {
		return nil, ErrScriptExhausted
	}
	return &stream{ctx: ctx, events: turn.events()}, nil
}

// events sends every part whole.
func (t Turn) events() []provider.Event {
	var events []provider.Event
	stop := provider.StopEndTurn
	for i, p := range t.Parts {
		switch p := p.(type) {
		case provider.Text:
			events = append(events, provider.TextDelta(p))
		case provider.ToolCall:
			stop = provider.StopToolUse
			events = append(events,
				provider.ToolCallStart{Index: i, ID: p.ID, Name: p.Name},
				provider.ToolArgsDelta{Index: i, JSON: string(p.Input)},
				provider.ToolCallEnd{Index: i})
		}
	}
	if t.Stop != "" {
		stop = t.Stop
	}
	return append(events, t.Usage, provider.Stop{Reason: stop})
}

type stream struct {
	ctx    context.Context
	events []provider.Event
}

func (s *stream) Next() (provider.Event, error) {
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	if len(s.events) == 0 {
		return nil, io.EOF
	}
	ev := s.events[0]
	s.events = s.events[1:]
	return ev, nil
}

func (s *stream) Close() error { return nil }
