// Package conformance has the tests that every provider must pass, so that the
// agent loop can treat them all alike.
package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"testing"

	"github.com/hellosyed/harness/provider"
)

// Scenario names what the model or its server does in a test.
type Scenario string

// The scenarios that a provider has to be able to play. What they contain is
// in the expectations of Run.
const (
	Text           Scenario = "text"
	ToolCalls      Scenario = "tool_calls"
	CutOff         Scenario = "cut_off"          // by the token limit, inside a tool call
	EndsEarly      Scenario = "ends_early"       // the stream stops without saying why
	ErrorMidStream Scenario = "error_mid_stream" // the server reports that it is overloaded
	Refused        Scenario = "refused"          // the model declines, after some text
	Overloaded     Scenario = "overloaded"       // the request itself fails, for now
	BadRequest     Scenario = "bad_request"      // the request itself fails, for good
	Stalls         Scenario = "stalls"           // nothing more comes after the first text
)

// usage is the same in all complete replies. Most of the prompt was cached.
var usage = provider.Usage{Input: 10, Output: 5, CacheRead: 90, CacheWrite: 20}

func reply(stop provider.StopReason, parts ...provider.Part) provider.Reply {
	return provider.Reply{
		Message: provider.Message{Role: provider.RoleAssistant, Parts: parts},
		Usage:   usage,
		Stop:    stop,
	}
}

func call(id, name, input string) provider.ToolCall {
	return provider.ToolCall{ID: id, Name: name, Input: json.RawMessage(input)}
}

// Replies has the reply that each complete scenario amounts to.
func Replies() map[Scenario]provider.Reply {
	hello := provider.Text{Text: "Hello, wörld."}
	return map[Scenario]provider.Reply{
		Text: reply(provider.StopEndTurn, hello),
		ToolCalls: reply(provider.StopToolUse, provider.Text{Text: "Let me look."},
			call("call_1", "grep", `{"q": "a b"}`), call("call_2", "now", `{}`), call("call_3", "grep", `{"q":"<c>"}`)),
		CutOff: reply(provider.StopMaxTokens, hello, call("call_1", "grep", `{"q": "cu`)),
	}
}

// request is a conversation with everything in it that a run can produce.
func request() provider.Request {
	return provider.Request{
		Model: "example", System: "Be brief.", MaxTokens: 100,
		Tools: []provider.ToolSpec{
			{Name: "grep", Description: "Searches.", InputSchema: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`)},
			{Name: "now"},
		},
		Messages: []provider.Message{
			{Role: provider.RoleUser, Parts: []provider.Part{provider.Text{Text: "task"}, provider.Text{Text: "summary"}}},
			{Role: provider.RoleAssistant, Parts: []provider.Part{
				provider.Thinking{Signature: "c2ln"}, provider.Text{}, call("a", "grep", `{ "q": "x" }`), call("b", "grep", `{"q": "cut`), call("c", "now", ``),
			}},
			{Role: provider.RoleUser, Parts: []provider.Part{
				provider.ToolResult{CallID: "a", Content: "found"},
				provider.ToolResult{CallID: "b", Content: "invalid input", IsError: true},
				provider.ToolResult{CallID: "c"},
			}},
		},
	}
}

// Run tests the provider that open returns for each scenario.
func Run(t *testing.T, open func(*testing.T, Scenario) provider.Provider) {
	t.Helper()
	for scenario, want := range Replies() {
		t.Run(string(scenario), func(t *testing.T) { testReply(t, open(t, scenario), want) })
	}
	for scenario, retryable := range map[Scenario]bool{
		EndsEarly: true, ErrorMidStream: true, Overloaded: true, Refused: false, BadRequest: false,
	} {
		t.Run(string(scenario), func(t *testing.T) {
			got, err := collect(t.Context(), open(t, scenario))
			if err == nil || errors.Is(err, provider.ErrRetryable) != retryable {
				t.Errorf("got error %v, want one with retryable %v", err, retryable)
			}
			if scenario == EndsEarly && !errors.Is(err, provider.ErrIncompleteStream) {
				t.Errorf("got error %v, want ErrIncompleteStream", err)
			}
			if len(got.Message.Parts) > 0 {
				t.Errorf("returned part of a failed reply: %+v", got)
			}
		})
	}
	t.Run("cancel", func(t *testing.T) { testCancel(t, open(t, Stalls)) })
	t.Run("cancelled before", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := collect(ctx, open(t, Text)); !errors.Is(err, context.Canceled) || errors.Is(err, provider.ErrRetryable) {
			t.Errorf("got error %v", err)
		}
	})
}

func collect(ctx context.Context, p provider.Provider) (provider.Reply, error) {
	s, err := p.Stream(ctx, request())
	if err != nil {
		return provider.Reply{}, err
	}
	defer func() { _ = s.Close() }()
	return provider.Collect(s)
}

func testReply(t *testing.T, p provider.Provider, want provider.Reply) {
	t.Helper()
	req := request()
	// Two replies at once, read in turns: streams must not share any state.
	var streams [2]*recorder
	for i := range streams {
		s, err := p.Stream(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		streams[i] = &recorder{Stream: s}
	}
	for !streams[0].ended || !streams[1].ended {
		for _, s := range streams {
			if !s.ended {
				_, _ = s.Next()
			}
		}
	}
	for i, s := range streams {
		if !errors.Is(s.err, io.EOF) {
			t.Fatalf("stream %d ended with %v", i, s.err)
		}
		if _, err := s.Stream.Next(); !errors.Is(err, io.EOF) {
			t.Errorf("stream %d: after the end, Next returns %v", i, err)
		}
		got, err := provider.Collect(&replay{events: s.events})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("stream %d:\ngot  %+v\nwant %+v", i, got, want)
		}
		text := func(ev provider.Event) bool { _, ok := ev.(provider.TextDelta); return ok }
		if first := slices.IndexFunc(s.events, text); first < 0 || !slices.ContainsFunc(s.events[first+1:], text) {
			t.Errorf("stream %d: the text came in one piece", i)
		}
	}
	if !reflect.DeepEqual(req, request()) {
		t.Errorf("the request was changed to %+v", req)
	}
}

func testCancel(t *testing.T, p provider.Provider) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, err := p.Stream(ctx, request())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for err == nil {
		var ev provider.Event
		if ev, err = s.Next(); err == nil {
			if _, ok := ev.(provider.TextDelta); ok {
				cancel()
			}
		}
	}
	if !errors.Is(err, context.Canceled) || errors.Is(err, provider.ErrRetryable) {
		t.Errorf("got error %v", err)
	}
}

// recorder keeps the events of a stream.
type recorder struct {
	provider.Stream
	events []provider.Event
	ended  bool
	err    error
}

func (r *recorder) Next() (provider.Event, error) {
	ev, err := r.Stream.Next()
	if err != nil {
		r.ended, r.err = true, err
		return nil, err
	}
	r.events = append(r.events, ev)
	return ev, nil
}

// replay is a stream of events that are already there.
type replay struct{ events []provider.Event }

func (r *replay) Next() (provider.Event, error) {
	if len(r.events) == 0 {
		return nil, io.EOF
	}
	ev := r.events[0]
	r.events = r.events[1:]
	return ev, nil
}

func (r *replay) Close() error { return nil }
