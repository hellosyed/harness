package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/hellosyed/harness/agent/core"
	"github.com/hellosyed/harness/provider"
	"github.com/hellosyed/harness/provider/fake"
	"github.com/hellosyed/harness/tool"
	"github.com/hellosyed/harness/tool/builtin"
)

func echoCall(id, text string) provider.ToolCall {
	return provider.ToolCall{ID: id, Name: "echo", Input: json.RawMessage(fmt.Sprintf(`{"text":%q}`, text))}
}

func registry(t *testing.T, tools ...tool.Tool) *tool.Registry {
	t.Helper()
	r, err := tool.NewRegistry(tools...)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// recordEffects notes the type of each effect that core asks for.
func recordEffects(into *[]string) Option {
	return func(o *options) {
		o.onEffect = func(e core.Effect) {
			*into = append(*into, strings.TrimPrefix(fmt.Sprintf("%T", e), "core."))
		}
	}
}

func TestEchoRun(t *testing.T) {
	first := fake.Call(echoCall("1", "hi"))
	first.Usage = provider.Usage{Input: 10, Output: 2}
	second := fake.Say("done")
	second.Usage = provider.Usage{Input: 14, Output: 1}
	model := fake.New(first, second)
	tools := registry(t, builtin.Echo())

	var effects []string
	res, err := Run(t.Context(), core.Config{Model: "m"}, model, tools, "say hi", recordEffects(&effects))
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{"CallModel", "RunTools", "CallModel", "Done"}; !reflect.DeepEqual(effects, want) {
		t.Errorf("effects are %v, want %v", effects, want)
	}
	want := &Result{
		Final: provider.Message{Role: provider.RoleAssistant, Parts: []provider.Part{provider.Text{Text: "done"}}},
		Messages: []provider.Message{
			{Role: provider.RoleUser, Parts: []provider.Part{provider.Text{Text: "say hi"}}},
			{Role: provider.RoleAssistant, Parts: []provider.Part{echoCall("1", "hi")}},
			{Role: provider.RoleUser, Parts: []provider.Part{provider.ToolResult{CallID: "1", Content: "hi"}}},
			{Role: provider.RoleAssistant, Parts: []provider.Part{provider.Text{Text: "done"}}},
		},
		Usage:  provider.Usage{Input: 24, Output: 3},
		Reason: core.Completed,
		Stop:   provider.StopEndTurn,
	}
	if !reflect.DeepEqual(res, want) {
		t.Errorf("got  %+v\nwant %+v", res, want)
	}

	requests := model.Requests()
	if len(requests) != 2 {
		t.Fatalf("model was called %d times", len(requests))
	}
	if !reflect.DeepEqual(requests[1].Messages, want.Messages[:3]) {
		t.Errorf("second request carries %+v", requests[1].Messages)
	}
	if !reflect.DeepEqual(requests[0].Tools, tools.Specs()) {
		t.Errorf("model was offered %+v", requests[0].Tools)
	}
}

func TestMaxTurns(t *testing.T) {
	const limit = 3
	model := fake.Forever(fake.Call(echoCall("1", "again")))
	res, err := Run(t.Context(), core.Config{MaxTurns: limit}, model, registry(t, builtin.Echo()), "loop")
	if !errors.Is(err, ErrMaxTurns) {
		t.Errorf("got error %v", err)
	}
	if res.Reason != core.MaxTurns {
		t.Errorf("reason is %q", res.Reason)
	}
	if n := len(model.Requests()); n != limit {
		t.Errorf("model was called %d times, want %d", n, limit)
	}
	// The calls of the last turn still get their results.
	if n := len(res.Messages); n != 1+2*limit {
		t.Errorf("transcript has %d messages, want %d", n, 1+2*limit)
	}
	if want := res.Messages[len(res.Messages)-2]; !reflect.DeepEqual(res.Final, want) {
		t.Errorf("final message is %+v, want %+v", res.Final, want)
	}
}

type funcTool func(context.Context) (tool.Result, error)

func (funcTool) Spec() tool.Spec { return tool.Spec{Name: "func"} }

func (f funcTool) Call(ctx context.Context, _ json.RawMessage) (tool.Result, error) { return f(ctx) }

func TestToolFailuresBecomeResults(t *testing.T) {
	broken := funcTool(func(context.Context) (tool.Result, error) {
		return tool.Result{}, errors.New("disk on fire")
	})
	model := fake.New(
		fake.Call(
			provider.ToolCall{ID: "1", Name: "nope", Input: json.RawMessage(`{}`)},
			provider.ToolCall{ID: "2", Name: "echo", Input: json.RawMessage(`{"text":`)},
			provider.ToolCall{ID: "3", Name: "echo", Input: json.RawMessage(`{}`)},
			provider.ToolCall{ID: "4", Name: "func", Input: json.RawMessage(`{}`)},
			echoCall("5", "fine"),
		),
		fake.Say("sorry"),
	)
	res, err := Run(t.Context(), core.Config{}, model, registry(t, builtin.Echo(), broken), "go")
	if err != nil {
		t.Fatal(err)
	}
	parts := res.Messages[2].Parts
	for i, want := range []string{"unknown tool", "invalid input", "text is required", "disk on fire", "fine"} {
		got := parts[i].(provider.ToolResult)
		if !strings.Contains(got.Content, want) || got.IsError != (i < 4) {
			t.Errorf("result %d is %+v, want %q", i, got, want)
		}
	}
}

func TestToolOutputIsStorable(t *testing.T) {
	binary := funcTool(func(context.Context) (tool.Result, error) {
		return tool.Result{Content: "a\xffb"}, nil
	})
	model := fake.New(fake.Call(provider.ToolCall{ID: "1", Name: "func"}), fake.Say("ok"))
	res, err := Run(t.Context(), core.Config{}, model, registry(t, binary), "go")
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Messages[2].Parts[0].(provider.ToolResult).Content; got != "a\uFFFDb" {
		t.Errorf("content is %q", got)
	}
}

func TestCancelDuringTools(t *testing.T) {
	t.Run("no limit", func(t *testing.T) { testCancelDuringTools(t, 0) })
	// The turn limit is reached at the same moment, but must not hide the cause.
	t.Run("last turn", func(t *testing.T) { testCancelDuringTools(t, 1) })
}

func testCancelDuringTools(t *testing.T, maxTurns int) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stop := funcTool(func(context.Context) (tool.Result, error) {
		cancel()
		return tool.Result{Content: "ran"}, nil
	})
	model := fake.Forever(fake.Call(provider.ToolCall{ID: "1", Name: "func"}, provider.ToolCall{ID: "2", Name: "func"}))
	res, err := Run(ctx, core.Config{MaxTurns: maxTurns}, model, registry(t, stop, builtin.Echo()), "go")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("got error %v", err)
	}
	if len(res.Messages) != 3 || len(model.Requests()) != 1 {
		t.Fatalf("got %d messages after %d model calls", len(res.Messages), len(model.Requests()))
	}
	parts := res.Messages[2].Parts
	if got := parts[0].(provider.ToolResult); got.IsError || got.Content != "ran" {
		t.Errorf("first result is %+v", got)
	}
	if got := parts[1].(provider.ToolResult); !got.IsError || !strings.Contains(got.Content, "not run") {
		t.Errorf("second result is %+v", got)
	}
}

func TestModelErrorEndsRun(t *testing.T) {
	model := fake.New(fake.Call(echoCall("1", "hi")))
	res, err := Run(t.Context(), core.Config{}, model, registry(t, builtin.Echo()), "go")
	if !errors.Is(err, fake.ErrScriptExhausted) {
		t.Errorf("got error %v", err)
	}
	if len(res.Messages) != 3 || res.Reason != "" {
		t.Errorf("got %+v", res)
	}
}

func TestObserver(t *testing.T) {
	first := fake.Call(echoCall("1", "hi"))
	first.Parts = append([]provider.Part{provider.Text{Text: "let me see what echo says"}}, first.Parts...)
	model := fake.New(first, fake.Call(provider.ToolCall{ID: "2", Name: "nope"}), fake.Say("it says hi"))

	var got []string
	chunks := 0
	res, err := Run(t.Context(), core.Config{}, model, registry(t, builtin.Echo()), "go",
		WithObserver(ObserverFunc(func(ev Event) {
			switch ev := ev.(type) {
			case TurnStart:
				got = append(got, fmt.Sprintf("turn:%d", ev.Turn))
			case MessageAdded:
				got = append(got, "message:"+string(ev.Message.Role))
			case Done:
				got = append(got, "done")
			case TextDelta:
				chunks++
				if n := len(got); n > 0 && strings.HasPrefix(got[n-1], "text:") {
					got[n-1] += ev.Text
					return
				}
				got = append(got, "text:"+ev.Text)
			case ToolStart:
				got = append(got, "start:"+ev.Call.ID)
			case ToolEnd:
				got = append(got, fmt.Sprintf("end:%s:%v", ev.Result.CallID, ev.Result.IsError))
			}
		})))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"message:user",
		"turn:1", "text:let me see what echo says", "message:assistant", "start:1", "end:1:false", "message:user",
		"turn:2", "message:assistant", "start:2", "end:2:true", "message:user",
		"turn:3", "text:it says hi", "message:assistant",
		"done",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	if chunks <= 2 {
		t.Errorf("text came in %d chunks, not as it arrived", chunks)
	}
	if res.Stop != provider.StopEndTurn {
		t.Errorf("stop is %q", res.Stop)
	}
}

// However a run ends, the events add up to what Run returns, and Done comes
// last and only once.
func TestEventsMatchTheResult(t *testing.T) {
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	loop := fake.Forever(fake.Call(echoCall("1", "hi")))
	for name, tc := range map[string]struct {
		ctx     context.Context
		cfg     core.Config
		model   provider.Provider
		prompt  string
		wantErr error
	}{
		"answer":        {model: fake.New(fake.Call(echoCall("1", "hi")), fake.Say("hi")), prompt: "go"},
		"compaction":    {cfg: core.Config{CompactAt: 1000, KeepTurns: 1}, model: compactingScript(fake.Say("the gist")), prompt: "go"},
		"turn limit":    {cfg: core.Config{MaxTurns: 2}, model: loop, prompt: "go", wantErr: ErrMaxTurns},
		"budget":        {cfg: core.Config{MaxToolCalls: 2}, model: loop, prompt: "go", wantErr: ErrBudget},
		"model failure": {model: fake.New(fake.Call(echoCall("1", "hi"))), prompt: "go", wantErr: fake.ErrScriptExhausted},
		"cancelled":     {ctx: cancelled, model: loop, prompt: "go", wantErr: context.Canceled},
		"no prompt":     {model: loop, wantErr: core.ErrInvalidInput},
	} {
		if tc.ctx == nil {
			tc.ctx = t.Context()
		}
		var all, second []Event
		var messages []provider.Message
		res, err := Run(tc.ctx, tc.cfg, tc.model, registry(t, builtin.Echo()), tc.prompt,
			WithObserver(ObserverFunc(func(ev Event) {
				all = append(all, ev)
				if m, ok := ev.(MessageAdded); ok {
					messages = append(messages, m.Message)
				}
			})),
			WithObserver(ObserverFunc(func(ev Event) { second = append(second, ev) })))
		if !errors.Is(err, tc.wantErr) {
			t.Errorf("%s: got error %v, want %v", name, err, tc.wantErr)
		}
		if !reflect.DeepEqual(messages, res.Messages) {
			t.Errorf("%s: events have the messages %+v\nwant %+v", name, messages, res.Messages)
		}
		if !reflect.DeepEqual(all, second) {
			t.Errorf("%s: the second observer got other events", name)
		}
		for i, ev := range all {
			done, ok := ev.(Done)
			if ok != (i == len(all)-1) || (ok && (done.Result != res || !errors.Is(done.Err, tc.wantErr))) {
				t.Errorf("%s: event %d of %d is %+v", name, i+1, len(all), ev)
			}
		}
	}
}

// retrying is a provider that made every call twice by itself.
type retrying struct{ provider.Provider }

func (p retrying) Stream(ctx context.Context, req provider.Request) (provider.Stream, error) {
	s, err := p.Provider.Stream(ctx, req)
	return &retryingStream{Stream: s}, err
}

type retryingStream struct {
	provider.Stream
	told bool
}

func (s *retryingStream) Next() (provider.Event, error) {
	if !s.told {
		s.told = true
		return provider.Wasted{Usage: provider.Usage{Input: 1000}}, nil
	}
	return s.Stream.Next()
}

// Such attempts cost tokens, but they do not fill the context, so they must not
// lead to a summary.
func TestProviderRetriesDoNotFillTheContext(t *testing.T) {
	first, second, last := fake.Call(echoCall("1", "hi")), fake.Call(echoCall("2", "hi")), fake.Say("done")
	first.Usage, second.Usage, last.Usage = provider.Usage{Input: 600}, provider.Usage{Input: 700}, provider.Usage{Input: 800}
	model := fake.New(first, second, last)
	res, err := Run(t.Context(), core.Config{Model: "m", CompactAt: 1500, KeepTurns: 1}, retrying{model}, registry(t, builtin.Echo()), "go")
	if err != nil {
		t.Fatal(err)
	}
	if n := len(model.Requests()); n != 3 {
		t.Errorf("%d model calls, want 3 and no summary", n)
	}
	if want := (provider.Usage{Input: 2100 + 3000}); res.Usage != want {
		t.Errorf("got usage %+v, want %+v", res.Usage, want)
	}
}
