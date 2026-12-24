package core_test

import (
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/hellosyed/harness/agent/core"
	"github.com/hellosyed/harness/provider"
)

// compactCfg compacts above 1,000 tokens and keeps two turns.
var compactCfg = core.Config{Model: "m", System: "s", MaxTokens: 100, CompactAt: 1000, KeepTurns: 2}

// raw is the tool output of a turn. It is 400 bytes, or about 100 tokens.
func raw(turn int) string { return strings.Repeat(strconv.Itoa(turn%10), 400) }

// grow runs a new state through turns that each make two calls, one of which
// fails. The model reports a context of the given size in the last of them.
func grow(t *testing.T, cfg core.Config, turns int, context int64) (core.State, core.Effect) {
	t.Helper()
	s, effect, err := core.Next(cfg, core.State{}, core.Start{Prompt: "the task"})
	for turn := 1; turn <= turns && err == nil; turn++ {
		a, b := fmt.Sprintf("%da", turn), fmt.Sprintf("%db", turn)
		in := reply(provider.Text{Text: "turn " + a}, call(a, `{"n":1}`), call(b, `{"n":2}`))
		in.Usage = provider.Usage{Input: 1}
		if turn == turns {
			// Most of a cached prompt is not in Input.
			in.Usage = provider.Usage{Input: 1, CacheRead: context - 2, CacheWrite: 1}
		}
		if s, effect, err = core.Next(cfg, s, in); err != nil {
			break
		}
		if _, ok := effect.(core.RunTools); !ok {
			t.Fatalf("turn %d: effect is %T, want RunTools", turn, effect)
		}
		s, effect, err = core.Next(cfg, s, core.ToolResults{Results: []provider.ToolResult{
			{CallID: a, Content: raw(turn)}, {CallID: b, Content: raw(turn), IsError: true},
		}})
	}
	if err != nil {
		t.Fatal(err)
	}
	return s, effect
}

func TestClearingKeepsPairs(t *testing.T) {
	off := compactCfg
	off.CompactAt = 0
	full, _ := grow(t, off, 4, 1100)
	s, effect := grow(t, compactCfg, 4, 1100)

	if _, ok := effect.(core.CallModel); !ok {
		t.Fatalf("effect is %T, want CallModel", effect)
	}
	if got := effect.(core.CallModel).Request.Messages; !reflect.DeepEqual(got, s.Messages) {
		t.Errorf("the request has %+v", got)
	}
	want := append([]provider.Message(nil), full.Messages...)
	for turn := 1; turn <= 2; turn++ { // two of the four are kept
		want[2*turn] = provider.Message{Role: provider.RoleUser, Parts: []provider.Part{
			provider.ToolResult{CallID: fmt.Sprintf("%da", turn), Content: "[cleared: 400 bytes]"},
			provider.ToolResult{CallID: fmt.Sprintf("%db", turn), Content: "[cleared: 400 bytes]", IsError: true},
		}}
	}
	if !reflect.DeepEqual(s.Messages, want) {
		t.Errorf("got  %+v\nwant %+v", s.Messages, want)
	}
}

func TestCompactionThreshold(t *testing.T) {
	// Clearing two turns frees about 380 tokens.
	for context, want := range map[int64]string{
		1000: "nothing", 1001: "clear", 1380: "clear", 1381: "summarize",
	} {
		s, effect := grow(t, compactCfg, 4, context)
		got := "nothing"
		if _, ok := effect.(core.Compact); ok {
			got = "summarize"
		} else if s.Messages[2].Parts[0].(provider.ToolResult).Content != raw(1) {
			got = "clear"
		}
		if got != want {
			t.Errorf("at %d tokens: %s, want %s", context, got, want)
		}
	}
}

// The model has not seen the results of the newest turn, so they must survive
// whatever KeepTurns says.
func TestNewestTurnIsAlwaysKept(t *testing.T) {
	for _, keep := range []int{-1, 0, 1} {
		cfg := compactCfg
		cfg.KeepTurns = keep
		s, _ := grow(t, cfg, 3, 1100)
		if got := s.Messages[6].Parts[0].(provider.ToolResult).Content; got != raw(3) {
			t.Errorf("KeepTurns %d: the newest result is %q", keep, got)
		}
		if got := s.Messages[4].Parts[0].(provider.ToolResult).Content; got == raw(2) {
			t.Errorf("KeepTurns %d: the result before it was not cleared", keep)
		}
	}
	// With nothing old enough to summarize, the run just goes on.
	if _, effect := grow(t, compactCfg, 2, 1e6); reflect.TypeOf(effect) != reflect.TypeFor[core.CallModel]() {
		t.Errorf("effect is %T, want CallModel", effect)
	}
}

func TestNoCompactWithPending(t *testing.T) {
	s, _ := grow(t, compactCfg, 4, 900)
	in := reply(call("5a", `{}`))
	in.Usage = provider.Usage{Input: 1e6}
	before := s.Messages
	s, effect, err := core.Next(compactCfg, s, in)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := effect.(core.RunTools); !ok || len(s.Pending) != 1 || s.Compacting {
		t.Fatalf("effect is %T with state %+v", effect, s)
	}
	if !reflect.DeepEqual(s.Messages[:len(before)], before) {
		t.Error("old results were cleared while a call was pending")
	}
	s, effect, err = core.Next(compactCfg, s, results("5a"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := effect.(core.Compact); !ok || len(s.Pending) != 0 || !s.Compacting {
		t.Errorf("once the result is in, the effect is %T", effect)
	}
}

func TestSummarizeKeepsLastTurns(t *testing.T) {
	off := compactCfg
	off.CompactAt = 0
	full, _ := grow(t, off, 4, 5000)
	s, effect := grow(t, compactCfg, 4, 5000)
	ask, ok := effect.(core.Compact)
	if !ok {
		t.Fatalf("effect is %T, want Compact", effect)
	}
	if len(ask.Request.Messages) != 1 || ask.Request.Messages[0].Role != provider.RoleUser || ask.Request.Tools != nil {
		t.Fatalf("request is %+v", ask.Request)
	}
	record := ask.Request.Messages[0].Parts[0].(provider.Text).Text
	for _, want := range []string{"the task", "turn 1a", "turn 2a", `{"n":1}`, "[tool error 2b]", raw(1), raw(2)} {
		if !strings.Contains(record, want) {
			t.Errorf("the model does not get to see %.20q", want)
		}
	}
	if strings.Contains(record, "turn 3a") {
		t.Error("a turn that is kept is summarized too")
	}

	turns := s.Turn
	s, effect, err := core.Next(compactCfg, s, core.Compacted{Summary: "first summary", Usage: provider.Usage{Input: 7, Output: 3}})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := effect.(core.CallModel); !ok || s.Compacting || s.Turn != turns {
		t.Fatalf("effect is %T with state %+v", effect, s)
	}
	if got, want := s.Usage, full.Usage.Add(provider.Usage{Input: 7, Output: 3}); got != want {
		t.Errorf("usage is %+v, want %+v", got, want)
	}
	if !reflect.DeepEqual(s.Messages[1:], full.Messages[5:]) {
		t.Errorf("kept %+v\nwant %+v", s.Messages[1:], full.Messages[5:])
	}
	checkFirst := func(s core.State, summary string) {
		t.Helper()
		first := s.Messages[0]
		if first.Role != provider.RoleUser || len(first.Parts) != 2 || first.Parts[0] != (provider.Text{Text: "the task"}) ||
			!strings.HasSuffix(first.Parts[1].(provider.Text).Text, "\n"+summary) {
			t.Errorf("the first message is %+v", first)
		}
	}
	checkFirst(s, "first summary")

	// A second summary takes in the first and replaces it.
	in := reply(call("5a", `{}`))
	in.Usage = provider.Usage{Input: 5000}
	if s, _, err = core.Next(compactCfg, s, in); err != nil {
		t.Fatal(err)
	}
	if s, effect, err = core.Next(compactCfg, s, results("5a")); err != nil {
		t.Fatal(err)
	}
	if ask, ok = effect.(core.Compact); !ok {
		t.Fatalf("effect is %T, want Compact", effect)
	}
	if record := ask.Request.Messages[0].Parts[0].(provider.Text).Text; !strings.Contains(record, "first summary") {
		t.Error("the second summary does not get to see the first")
	}
	if s, _, err = core.Next(compactCfg, s, core.Compacted{Summary: "second summary"}); err != nil {
		t.Fatal(err)
	}
	checkFirst(s, "second summary")
	if len(s.Messages) != 5 {
		t.Errorf("%d messages are left, want 5", len(s.Messages))
	}
}

func TestBlankSummaryChangesNothing(t *testing.T) {
	s, _ := grow(t, compactCfg, 4, 5000)
	next, effect, err := core.Next(compactCfg, s, core.Compacted{Summary: " \n"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := effect.(core.CallModel); !ok || !reflect.DeepEqual(next.Messages, s.Messages) {
		t.Errorf("effect is %T with messages %+v", effect, next.Messages)
	}
}

func TestSummaryCountsTowardsBudget(t *testing.T) {
	cfg := compactCfg
	cfg.MaxOutputTokens = 50
	s, _ := grow(t, cfg, 4, 5000)
	s, effect, err := core.Next(cfg, s, core.Compacted{Summary: "s", Usage: provider.Usage{Output: 50}})
	if err != nil {
		t.Fatal(err)
	}
	done, ok := effect.(core.Done)
	if !ok || done.Reason != core.Budget || !s.Finished {
		t.Fatalf("effect is %+v", effect)
	}
	if calls := done.Final.ToolCalls(); len(calls) != 2 || calls[0].ID != "4a" {
		t.Errorf("final message is %+v", done.Final)
	}
}

func TestCompactingRefusesOtherInputs(t *testing.T) {
	s, _ := grow(t, compactCfg, 4, 5000)
	for _, in := range []core.Input{reply(provider.Text{Text: "x"}), results("4a"), core.Start{Prompt: "x"}} {
		if _, _, err := core.Next(compactCfg, s, in); !errors.Is(err, core.ErrInvalidInput) {
			t.Errorf("%T: got error %v", in, err)
		}
	}
}

// The API refuses thinking whose earlier messages have changed.
func TestCompactionDropsThinking(t *testing.T) {
	thinking := provider.Thinking{Signature: "s"}
	think := func(cfg core.Config, s core.State, id string, context int64) (core.State, core.State, core.Effect) {
		t.Helper()
		in := reply(thinking, call(id, `{}`))
		in.Usage = provider.Usage{Input: context}
		before, _, err := core.Next(cfg, s, in)
		if err != nil {
			t.Fatal(err)
		}
		after, effect, err := core.Next(cfg, before, results(id))
		if err != nil {
			t.Fatal(err)
		}
		return before, after, effect
	}
	has := func(s core.State) bool { return strings.Contains(encode(t, s.Messages), `"thinking"`) }

	s, _ := grow(t, compactCfg, 3, 900)
	if _, after, _ := think(compactCfg, s, "4a", 900); !has(after) {
		t.Error("lost without compaction")
	}
	before, after, _ := think(compactCfg, s, "4a", 1001)
	if has(after) {
		t.Error("kept after clearing")
	}
	if !has(before) {
		t.Error("the old state lost its thinking")
	}

	// Results this small are not cleared, so only the summary changes anything.
	cfg := core.Config{CompactAt: 1000, KeepTurns: 1}
	s = advance(t, core.Start{Prompt: "go"})
	_, s, _ = think(cfg, s, "1", 900)
	_, s, effect := think(cfg, s, "2", 5000)
	ask, ok := effect.(core.Compact)
	if !ok {
		t.Fatalf("effect is %T, want Compact", effect)
	}
	if strings.Contains(encode(t, ask.Request), `"thinking"`) {
		t.Error("the request for a summary has thinking in it")
	}
	for summary, want := range map[string]bool{"": true, "the gist": false} {
		next, _, err := core.Next(cfg, s, core.Compacted{Summary: summary})
		if err != nil {
			t.Fatal(err)
		}
		if has(next) != want {
			t.Errorf("with summary %q: thinking is there: %v, want %v", summary, !want, want)
		}
	}
}

// Older states share their messages with newer ones, so clearing has to copy.
func TestClearingLeavesOldStatesAlone(t *testing.T) {
	s, _ := grow(t, compactCfg, 3, 900)
	in := reply(call("4a", `{}`))
	in.Usage = provider.Usage{Input: 1001}
	s, _, err := core.Next(compactCfg, s, in)
	if err != nil {
		t.Fatal(err)
	}
	before := encode(t, s)
	next, _, err := core.Next(compactCfg, s, results("4a"))
	if err != nil {
		t.Fatal(err)
	}
	if encode(t, next.Messages[2]) == encode(t, s.Messages[2]) {
		t.Fatal("nothing was cleared")
	}
	if got := encode(t, s); got != before {
		t.Errorf("the old state changed:\n got %s\nwant %s", got, before)
	}
}
