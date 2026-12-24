// Package fake is a scripted model for tests.
package fake

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/hellosyed/harness/provider"
)

// ErrScriptExhausted reports a model call beyond the end of the script.
var ErrScriptExhausted = errors.New("fake: no turns left in the script")

// Turn is one scripted reply. When Stop is empty it is worked out from Parts.
type Turn struct {
	Parts []provider.Part
	Usage provider.Usage
	Stop  provider.StopReason

	Delay    time.Duration // wait before each event
	Err      error         // fail with Err in place of event ErrAt, counted from 0
	ErrAt    int
	EndEarly bool // leave out the stop event, as a dropped connection would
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
	seed uint64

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

// WithSeed changes how replies are split into events, and returns p. The same
// seed always gives the same split.
func (p *Provider) WithSeed(seed uint64) *Provider {
	p.seed = seed
	return p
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
	call := len(p.requests)
	p.requests = append(p.requests, req)
	turn, ok := p.next(call)
	if !ok {
		return nil, ErrScriptExhausted
	}
	random := rand.New(rand.NewPCG(p.seed, uint64(call))) //nolint:gosec // has to be repeatable, not secure
	return &stream{ctx: ctx, turn: turn, events: turn.events(random)}, nil
}

// events splits the text and tool input of t into chunks of random sizes.
func (t Turn) events(random *rand.Rand) []provider.Event {
	stop := provider.StopEndTurn
	// Real providers report the prompt first and the output as it grows.
	prompt := t.Usage
	prompt.Output = 0
	events := []provider.Event{prompt}
	for i, p := range t.Parts {
		switch p := p.(type) {
		case provider.Text:
			for _, chunk := range split(random, p.Text) {
				events = append(events, provider.TextDelta{Text: chunk})
			}
		case provider.Thinking:
			events = append(events, p)
		case provider.ToolCall:
			stop = provider.StopToolUse
			events = append(events, provider.ToolCallStart{Index: i, ID: p.ID, Name: p.Name})
			for _, chunk := range split(random, string(p.Input)) {
				events = append(events, provider.ToolArgsDelta{Index: i, JSON: chunk})
			}
			events = append(events, provider.ToolCallEnd{Index: i})
		}
	}
	events = append(events, t.Usage)
	if t.EndEarly {
		return events
	}
	if t.Stop != "" {
		stop = t.Stop
	}
	return append(events, provider.Stop{Reason: stop})
}

// split cuts s into pieces of one to eight characters.
func split(random *rand.Rand, s string) []string {
	var pieces []string
	for runes := []rune(s); len(runes) > 0; {
		n := min(1+random.IntN(8), len(runes))
		pieces = append(pieces, string(runes[:n]))
		runes = runes[n:]
	}
	return pieces
}

type stream struct {
	ctx    context.Context
	turn   Turn
	events []provider.Event
	sent   int
}

func (s *stream) Next() (provider.Event, error) {
	if s.turn.Delay > 0 {
		timer := time.NewTimer(s.turn.Delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-s.ctx.Done():
		}
	}
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	if s.turn.Err != nil && s.sent == min(s.turn.ErrAt, len(s.events)) {
		return nil, s.turn.Err
	}
	if s.sent == len(s.events) {
		return nil, io.EOF
	}
	s.sent++
	return s.events[s.sent-1], nil
}

func (s *stream) Close() error { return nil }
