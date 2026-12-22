package core_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/syedshariq-a/harness/agent/core"
	"github.com/syedshariq-a/harness/provider"
)

func encode(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func call(id, input string) provider.ToolCall {
	return provider.ToolCall{ID: id, Name: "echo", Input: json.RawMessage(input)}
}

func reply(parts ...provider.Part) core.ModelResult {
	m := provider.Message{Role: provider.RoleAssistant, Parts: parts}
	stop := provider.StopEndTurn
	if len(m.ToolCalls()) > 0 {
		stop = provider.StopToolUse
	}
	return core.ModelResult{
		Message: m,
		Usage:   provider.Usage{Input: 10, Output: 5, CacheRead: 3, CacheWrite: 2},
		Stop:    stop,
	}
}

func results(ids ...string) core.ToolResults {
	var in core.ToolResults
	for _, id := range ids {
		in.Results = append(in.Results, provider.ToolResult{CallID: id, Content: "ok"})
	}
	return in
}

var cfg = core.Config{
	Model: "m", System: "s", MaxTokens: 100, MaxTurns: 10,
	Tools: []provider.ToolSpec{{Name: "echo", InputSchema: json.RawMessage(`{ "type": "object" }`)}},
}

func script() []core.Input {
	return []core.Input{
		core.Start{Prompt: "go"},
		reply(provider.Text{Text: "two calls"}, call("a", `{ "text": "<x>" }`), call("b", `{"text": "cut`)),
		results("a", "b"),
		reply(call("c", `{}`)),
		results("c"),
		reply(provider.Text{Text: "done"}),
	}
}

// advance runs a new state through inputs.
func advance(t *testing.T, inputs ...core.Input) core.State {
	t.Helper()
	var s core.State
	for i, in := range inputs {
		var err error
		if s, _, err = core.Next(cfg, s, in); err != nil {
			t.Fatalf("input %d: %v", i, err)
		}
	}
	return s
}

func TestStateAccounting(t *testing.T) {
	s := advance(t, script()...)
	if s.Turn != 3 || s.ToolCalls != 3 || !s.Finished || len(s.Pending) != 0 || len(s.Messages) != 6 {
		t.Errorf("got %+v", s)
	}
	if want := (provider.Usage{Input: 30, Output: 15, CacheRead: 9, CacheWrite: 6}); s.Usage != want {
		t.Errorf("usage is %+v, want %+v", s.Usage, want)
	}
	if s.ContextTokens != 15 {
		t.Errorf("context is %d tokens, want the 15 of the last call", s.ContextTokens)
	}
}

// A caller that stores the state as JSON after each step must see the same run
// as one that keeps it in memory.
func TestResumeFromJSON(t *testing.T) {
	var kept, stored core.State
	for i, in := range script() {
		var keptEffect, storedEffect core.Effect
		var err error
		if kept, keptEffect, err = core.Next(cfg, kept, in); err != nil {
			t.Fatal(err)
		}

		var loaded core.State
		if err := json.Unmarshal([]byte(encode(t, stored)), &loaded); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(loaded, stored) {
			t.Fatalf("step %d: state changed in storage:\n got %+v\nwant %+v", i, loaded, stored)
		}
		if stored, storedEffect, err = core.Next(cfg, loaded, in); err != nil {
			t.Fatal(err)
		}

		if got, want := encode(t, stored), encode(t, kept); got != want {
			t.Errorf("step %d: state differs:\n got %s\nwant %s", i, got, want)
		}
		if got, want := encode(t, storedEffect), encode(t, keptEffect); got != want {
			t.Errorf("step %d: effect differs:\n got %s\nwant %s", i, got, want)
		}
	}
}

func TestNextLeavesInputsAlone(t *testing.T) {
	s := advance(t, script()[:1]...)
	// Spare capacity is what a careless append would write into.
	roomy := make([]provider.Message, len(s.Messages), 8)
	copy(roomy, s.Messages)
	s.Messages = roomy
	before := encode(t, s)

	first, _, err := core.Next(cfg, s, reply(provider.Text{Text: "first"}))
	if err != nil {
		t.Fatal(err)
	}
	firstBefore := encode(t, first)
	if _, _, err := core.Next(cfg, s, reply(provider.Text{Text: "second"})); err != nil {
		t.Fatal(err)
	}

	if got := encode(t, s); got != before {
		t.Errorf("the input state changed:\n got %s\nwant %s", got, before)
	}
	if got := encode(t, first); got != firstBefore {
		t.Errorf("the first result changed:\n got %s\nwant %s", got, firstBefore)
	}
	if spare := roomy[:2][1]; !reflect.DeepEqual(spare, provider.Message{}) {
		t.Errorf("wrote into the caller's spare capacity: %+v", spare)
	}
}

func TestInvalidInputs(t *testing.T) {
	started := advance(t, script()[:1]...)
	pending := advance(t, script()[:2]...)
	finished := advance(t, script()...)

	user := reply(provider.Text{Text: "x"})
	user.Message.Role = provider.RoleUser

	for name, tc := range map[string]struct {
		state core.State
		in    core.Input
	}{
		"start twice":            {started, core.Start{Prompt: "again"}},
		"empty prompt":           {core.State{}, core.Start{}},
		"model result first":     {core.State{}, reply()},
		"model while pending":    {pending, reply()},
		"model with user role":   {started, user},
		"model with tool result": {started, reply(provider.ToolResult{CallID: "a"})},
		"call with no id":        {started, reply(call("", `{}`))},
		"call id used twice":     {started, reply(call("a", `{}`), call("a", `{}`))},
		"results not asked for":  {started, results("a")},
		"too few results":        {pending, results("a")},
		"too many results":       {pending, results("a", "b", "c")},
		"results out of order":   {pending, results("b", "a")},
		"unknown result id":      {pending, results("a", "z")},
		"after the end":          {finished, core.Start{Prompt: "more"}},
		"compaction":             {started, core.Compacted{Summary: "s"}},
		"nil input":              {started, nil},
	} {
		before := encode(t, tc.state)
		s, effect, err := core.Next(cfg, tc.state, tc.in)
		if !errors.Is(err, core.ErrInvalidInput) {
			t.Errorf("%s: got error %v", name, err)
		}
		if effect != nil {
			t.Errorf("%s: got effect %T", name, effect)
		}
		if got := encode(t, s); got != before {
			t.Errorf("%s: state changed:\n got %s\nwant %s", name, got, before)
		}
	}
}

// The input of a call in a reply that was cut off can be incomplete, even when
// it happens to be valid JSON.
func TestCutOffCallsDoNotRun(t *testing.T) {
	cut := reply(provider.Text{Text: "x"}, call("a", `{}`), call("b", `{"te`))
	cut.Stop = provider.StopMaxTokens

	s := advance(t, core.Start{Prompt: "go"})
	next, effect, err := core.Next(cfg, s, cut)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := effect.(core.CallModel); !ok {
		t.Errorf("effect is %T, want CallModel", effect)
	}
	if len(next.Pending) != 0 || next.ToolCalls != 0 || len(next.Messages) != 3 {
		t.Fatalf("got %+v", next)
	}
	for i, id := range []string{"a", "b"} {
		if r := next.Messages[2].Parts[i].(provider.ToolResult); r.CallID != id || !r.IsError {
			t.Errorf("result %d is %+v", i, r)
		}
	}

	last := cfg
	last.MaxTurns = 1
	_, effect, err = core.Next(last, s, cut)
	if err != nil {
		t.Fatal(err)
	}
	if done, ok := effect.(core.Done); !ok || done.Reason != core.MaxTurns {
		t.Errorf("at the turn limit the effect is %+v", effect)
	}
}
