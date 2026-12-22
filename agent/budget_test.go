package agent

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/syedshariq-a/harness/agent/core"
	"github.com/syedshariq-a/harness/provider"
	"github.com/syedshariq-a/harness/provider/fake"
	"github.com/syedshariq-a/harness/retry"
	"github.com/syedshariq-a/harness/tool"
	"github.com/syedshariq-a/harness/tool/builtin"
)

func TestBudgetStops(t *testing.T) {
	// Each turn has 100 input tokens, most of them cached, 10 output tokens and
	// two tool calls.
	turn := fake.Call(echoCall("1", "a"), echoCall("2", "b"))
	turn.Usage = provider.Usage{Input: 5, CacheRead: 80, CacheWrite: 15, Output: 10}
	for name, tc := range map[string]struct {
		cfg    core.Config
		turns  int
		reason core.DoneReason
		err    error
	}{
		"turns":                {core.Config{MaxTurns: 3}, 3, core.MaxTurns, ErrMaxTurns},
		"input tokens":         {core.Config{MaxInputTokens: 300}, 3, core.Budget, ErrBudget},
		"input tokens, passed": {core.Config{MaxInputTokens: 201}, 3, core.Budget, ErrBudget},
		"output tokens":        {core.Config{MaxOutputTokens: 40}, 4, core.Budget, ErrBudget},
		"tool calls":           {core.Config{MaxToolCalls: 5}, 3, core.Budget, ErrBudget},
	} {
		model := fake.Forever(turn)
		res, err := Run(t.Context(), tc.cfg, model, registry(t, builtin.Echo()), "go")
		if !errors.Is(err, tc.err) || res.Reason != tc.reason {
			t.Errorf("%s: got reason %q and error %v", name, res.Reason, err)
		}
		if n := len(model.Requests()); n != tc.turns {
			t.Errorf("%s: stopped after %d model calls, want %d", name, n, tc.turns)
		}
		if n := len(res.Messages); n != 1+2*tc.turns {
			t.Fatalf("%s: transcript has %d messages, want %d", name, n, 1+2*tc.turns)
		}
		if !reflect.DeepEqual(res.Final, res.Messages[2*tc.turns-1]) {
			t.Errorf("%s: final message is %+v", name, res.Final)
		}
		// Calls over the limit are answered without being run.
		last := res.Messages[2*tc.turns].Parts
		for _, p := range last {
			if r := p.(provider.ToolResult); r.IsError != (tc.cfg.MaxToolCalls > 0) {
				t.Errorf("%s: last result is %+v", name, r)
			}
		}
	}
}

func TestAnswerAfterLastAllowedCall(t *testing.T) {
	model := fake.New(fake.Call(echoCall("1", "a")), fake.Say("done"))
	res, err := Run(t.Context(), core.Config{MaxToolCalls: 1}, model, registry(t, builtin.Echo()), "go")
	if err != nil || res.Reason != core.Completed {
		t.Errorf("got reason %q and error %v", res.Reason, err)
	}
}

func TestDeadlineStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		start := time.Now()
		wait := funcTool(func(ctx context.Context) (tool.Result, error) {
			select {
			case <-time.After(4 * time.Second):
				return tool.Result{}, nil
			case <-ctx.Done():
				return tool.Result{}, ctx.Err()
			}
		})
		model := fake.Forever(fake.Call(provider.ToolCall{ID: "1", Name: "func"}))
		res, err := Run(ctx, core.Config{}, model, registry(t, wait), "go")
		if !errors.Is(err, context.DeadlineExceeded) || res.Reason != "" {
			t.Errorf("got reason %q and error %v", res.Reason, err)
		}
		if d := time.Since(start); d != 10*time.Second {
			t.Errorf("the run took %v", d)
		}
	})
}

func TestFailedAttemptsCountTowardsBudget(t *testing.T) {
	failed := fake.Turn{Usage: provider.Usage{Input: 100}, Err: provider.ErrIncompleteStream, ErrAt: 1}
	good := fake.Call(echoCall("1", "a"))
	good.Usage = provider.Usage{Input: 100, Output: 1}

	// The second turn uses up the budget with its third attempt.
	model := fake.New(good, failed, failed, good)
	res, err := Run(t.Context(), core.Config{MaxInputTokens: 400}, model,
		registry(t, builtin.Echo()), "go", WithClock(&recordingClock{}))
	if !errors.Is(err, ErrBudget) || len(model.Requests()) != 4 {
		t.Errorf("got error %v after %d model calls", err, len(model.Requests()))
	}
	if want := (provider.Usage{Input: 400, Output: 2}); res.Usage != want {
		t.Errorf("usage is %+v, want %+v", res.Usage, want)
	}

	// They count as well when no attempt succeeds.
	res, err = Run(t.Context(), core.Config{}, fake.Forever(failed), nil, "go", WithClock(&recordingClock{}))
	if !errors.Is(err, retry.ErrExhausted) || res.Usage.Input != 500 {
		t.Errorf("got error %v with usage %+v", err, res.Usage)
	}
}

// Failed attempts add to the usage, but not to the size of the context.
func TestFailedAttemptsDoNotCompact(t *testing.T) {
	failed := fake.Turn{Usage: provider.Usage{Input: 100}, Err: provider.ErrIncompleteStream, ErrAt: 1}
	good := fake.Call(echoCall("1", "a"))
	good.Usage = provider.Usage{Input: 100}

	var effects []string
	_, err := Run(t.Context(), core.Config{CompactAt: 150, KeepTurns: 1}, fake.New(good, failed, failed, good, fake.Say("done")),
		registry(t, builtin.Echo()), "go", WithClock(&recordingClock{}), recordEffects(&effects))
	if err != nil || slices.Contains(effects, "Compact") {
		t.Errorf("got error %v after %v", err, effects)
	}
}

// The real adapter learns the input tokens first.
func TestFailedAttemptUsageFromAPI(t *testing.T) {
	broken := sse("message_start", `{"message":{"usage":{"input_tokens":7,"cache_read_input_tokens":3,"output_tokens":1}}}`)
	server := &api{answers: []http.HandlerFunc{broken, sayHello()}}
	res, err := Run(t.Context(), core.Config{}, server.start(t), nil, "hi", WithClock(&recordingClock{}))
	if want := (provider.Usage{Input: 7, CacheRead: 3, Output: 1}); err != nil || res.Usage != want {
		t.Errorf("got error %v with usage %+v, want %+v", err, res.Usage, want)
	}
}

// compactingScript has three turns with tool calls, the last of which takes the
// context over 1,000 tokens, then a summary, then the answer.
func compactingScript(summary ...fake.Turn) *fake.Provider {
	var turns []fake.Turn
	for i := range 3 {
		turn := fake.Call(echoCall(strconv.Itoa(i), strings.Repeat("x", 200)))
		turn.Usage = provider.Usage{Input: 100}
		turns = append(turns, turn)
	}
	turns[2].Usage.Input = 2000
	return fake.New(append(append(turns, summary...), fake.Say("done"))...)
}

func TestCompaction(t *testing.T) {
	summary := fake.Say("the gist")
	summary.Usage = provider.Usage{Input: 50, Output: 5}
	cut := fake.Say("the gi")
	cut.Stop = provider.StopMaxTokens
	broken := fake.Turn{Usage: provider.Usage{Input: 9}, Err: provider.ErrIncompleteStream, ErrAt: 1}

	for name, tc := range map[string]struct {
		turns   []fake.Turn
		summary string
		sent    int // messages in the last request
		usage   provider.Usage
	}{
		"summarized":      {[]fake.Turn{summary}, "the gist", 3, provider.Usage{Input: 2250, Output: 5}},
		"second attempt":  {[]fake.Turn{broken, summary}, "the gist", 3, provider.Usage{Input: 2259, Output: 5}},
		"cut-off summary": {[]fake.Turn{cut}, "", 7, provider.Usage{Input: 2200}},
	} {
		var text strings.Builder
		var compactions []Compaction
		model := compactingScript(tc.turns...)
		res, err := Run(t.Context(), core.Config{CompactAt: 1000, KeepTurns: 1}, model, registry(t, builtin.Echo()), "go",
			WithClock(&recordingClock{}),
			WithObserver(ObserverFunc(func(ev Event) {
				switch ev := ev.(type) {
				case TextDelta:
					text.WriteString(ev.Text)
				case Compaction:
					compactions = append(compactions, ev)
				}
			})))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if text.String() != "done" {
			t.Errorf("%s: reported the text %q", name, text.String())
		}
		if want := []Compaction{{Summary: tc.summary}}; !reflect.DeepEqual(compactions, want) {
			t.Errorf("%s: got events %+v", name, compactions)
		}
		if res.Usage != tc.usage {
			t.Errorf("%s: usage is %+v, want %+v", name, res.Usage, tc.usage)
		}
		requests := model.Requests()
		if n := len(requests[len(requests)-1].Messages); n != tc.sent {
			t.Errorf("%s: the last request has %d messages, want %d", name, n, tc.sent)
		}
		// The caller still gets everything that was said.
		if len(res.Messages) != 8 {
			t.Fatalf("%s: transcript has %d messages, want 8", name, len(res.Messages))
		}
		for i := 2; i < 7; i += 2 {
			if r := res.Messages[i].Parts[0].(provider.ToolResult); r.Content != strings.Repeat("x", 200) {
				t.Errorf("%s: message %d has %q", name, i, r.Content)
			}
		}
	}
}

func TestSummaryFailureEndsRun(t *testing.T) {
	boom := errors.New("boom")
	model := compactingScript(fake.Turn{Usage: provider.Usage{Input: 9}, Err: boom, ErrAt: 1})
	res, err := Run(t.Context(), core.Config{CompactAt: 1000, KeepTurns: 1}, model, registry(t, builtin.Echo()), "go")
	if !errors.Is(err, boom) || len(res.Messages) != 7 || res.Usage.Input != 2209 {
		t.Errorf("got error %v with %+v", err, res)
	}
}
