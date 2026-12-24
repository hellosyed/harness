package core_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/hellosyed/harness/agent/core"
	"github.com/hellosyed/harness/provider"
)

// checkCases is rapid.Check for at least 1,000 cases, ten times its default.
func checkCases(t *testing.T, prop func(*rapid.T)) {
	t.Helper()
	for range 10 {
		rapid.Check(t, prop)
	}
}

func drawConfig(t *rapid.T) core.Config {
	// Zero, which turns a limit off, has to come up often: runs would rarely get
	// long otherwise.
	limit := func(name string, high int) int {
		if rapid.Bool().Draw(t, "limit "+name) {
			return rapid.IntRange(1, high).Draw(t, name)
		}
		return 0
	}
	return core.Config{
		Model:           "m",
		System:          "s",
		Tools:           []provider.ToolSpec{{Name: "echo", InputSchema: json.RawMessage(`{ "type": "object" }`)}},
		MaxTurns:        limit("turns", 12),
		MaxInputTokens:  int64(limit("input", 40_000)),
		MaxOutputTokens: int64(limit("output", 4_000)),
		MaxToolCalls:    limit("calls", 20),
		CompactAt:       int64(rapid.IntRange(0, 4_000).Draw(t, "compact at")),
		KeepTurns:       rapid.IntRange(0, 4).Draw(t, "keep"),
	}
}

func drawUsage(t *rapid.T) provider.Usage {
	n := func(name string, high int) int64 { return int64(rapid.IntRange(0, high).Draw(t, name)) }
	return provider.Usage{Input: n("input", 2000), Output: n("output", 400), CacheRead: n("read", 3000), CacheWrite: n("write", 500)}
}

// drawAnswer makes up an outcome for the effect. Without calls a reply would
// end the run, so most of them have some.
func drawAnswer(t *rapid.T, step int, effect core.Effect, signed signatures) core.Input {
	switch effect := effect.(type) {
	case core.CallModel:
		m := provider.Message{Role: provider.RoleAssistant}
		if rapid.Bool().Draw(t, "thinking") {
			m.Parts = append(m.Parts, signed.sign(step, effect.Request.Messages))
		}
		if rapid.Bool().Draw(t, "text") {
			m.Parts = append(m.Parts, provider.Text{Text: rapid.String().Draw(t, "reply")})
		}
		stop := provider.StopEndTurn
		if rapid.IntRange(0, 9).Draw(t, "end") > 0 {
			stop = provider.StopToolUse
			for i := range rapid.IntRange(1, 3).Draw(t, "calls") {
				input := rapid.SampledFrom([]string{`{}`, `{ "a": "<&>" }`, `{"cut`, ``}).Draw(t, "input")
				m.Parts = append(m.Parts, call(fmt.Sprintf("%d-%d", step, i), input))
			}
		}
		if rapid.IntRange(0, 9).Draw(t, "cut off") == 0 {
			stop = provider.StopMaxTokens
		}
		in := core.ModelResult{Message: m, Usage: drawUsage(t), Stop: stop}
		if rapid.IntRange(0, 4).Draw(t, "failed attempts") == 0 {
			in.Wasted = drawUsage(t)
		}
		return in
	case core.RunTools:
		var in core.ToolResults
		for _, c := range effect.Calls {
			size := rapid.SampledFrom([]int{0, 21, 99, 100, 4000}).Draw(t, "size")
			in.Results = append(in.Results, provider.ToolResult{
				CallID: c.ID, Content: strings.Repeat("x", size), IsError: rapid.Bool().Draw(t, "failed"),
			})
		}
		return in
	case core.Compact:
		return core.Compacted{Summary: rapid.SampledFrom([]string{"", "summary"}).Draw(t, "summary"), Usage: drawUsage(t)}
	default:
		t.Fatalf("no answer for %T", effect)
		return nil
	}
}

// signatures plays the part of an API that signs the model's thinking. It takes
// thinking back only after the very messages, and the very thinking, that it
// first came after.
type signatures map[string]signature

type signature struct {
	before   []provider.Message // without thinking, which has its own check
	previous string             // signature of the thinking before this one
}

func (s signatures) sign(step int, request []provider.Message) provider.Thinking {
	before, thinking := splitThinking(request)
	record := signature{before: before}
	if len(thinking) > 0 {
		record.previous = thinking[len(thinking)-1].signature
	}
	id := fmt.Sprintf("signature %d", step)
	s[id] = record
	return provider.Thinking{Signature: id}
}

func (s signatures) verify(t *rapid.T, request []provider.Message) {
	msgs, thinking := splitThinking(request)
	for i, th := range thinking {
		want := s[th.signature]
		if !reflect.DeepEqual(msgs[:th.message], want.before) {
			t.Fatalf("%s: the messages before it changed to %+v\nfrom %+v", th.signature, msgs[:th.message], want.before)
		}
		if i > 0 && thinking[i-1].signature != want.previous {
			t.Fatalf("%s comes after %q, first came after %q", th.signature, thinking[i-1].signature, want.previous)
		}
	}
}

type placedThinking struct {
	message   int
	signature string
}

func splitThinking(msgs []provider.Message) (rest []provider.Message, thinking []placedThinking) {
	for i, m := range msgs {
		var parts []provider.Part
		for _, p := range m.Parts {
			if th, ok := p.(provider.Thinking); ok {
				thinking = append(thinking, placedThinking{i, th.Signature})
			} else {
				parts = append(parts, p)
			}
		}
		rest = append(rest, provider.Message{Role: m.Role, Parts: parts})
	}
	return rest, thinking
}

// play carries out a random run and hands every step to check.
func play(t *rapid.T, check func(cfg core.Config, before core.State, in core.Input, after core.State, effect core.Effect)) {
	cfg := drawConfig(t)
	var s core.State
	var in core.Input = core.Start{Prompt: "the task"}
	signed := signatures{}
	for step := range 60 {
		next, effect, err := core.Next(cfg, s, in)
		if err != nil {
			t.Fatalf("step %d: %v", step, err)
		}
		check(cfg, s, in, next, effect)
		if ask, ok := effect.(core.CallModel); ok {
			signed.verify(t, ask.Request.Messages)
		}
		if _, ok := effect.(core.Done); ok {
			return
		}
		s, in = next, drawAnswer(t, step, effect, signed)
	}
}

// checkPairs fails unless a provider would accept msgs: user and assistant take
// turns, and each call has its one result, in order and ahead of any text, in
// the message that follows.
func checkPairs(t *rapid.T, msgs []provider.Message) {
	var open []provider.ToolCall
	for i, m := range msgs {
		if want := []provider.Role{provider.RoleUser, provider.RoleAssistant}[i%2]; m.Role != want {
			t.Fatalf("message %d is from %q, want %q", i, m.Role, want)
		}
		if m.Role == provider.RoleAssistant {
			open = m.ToolCalls()
			continue
		}
		for j, p := range m.Parts {
			r, ok := p.(provider.ToolResult)
			switch {
			case ok != (j < len(open)):
				t.Fatalf("message %d part %d is a %T, with %d calls to answer", i, j, p, len(open))
			case ok && r.CallID != open[j].ID:
				t.Fatalf("message %d part %d answers %q, want %q", i, j, r.CallID, open[j].ID)
			}
		}
		if len(m.Parts) < len(open) {
			t.Fatalf("message %d has %d results for %d calls", i, len(m.Parts), len(open))
		}
		open = nil
	}
}

// checkHistory compares the conversation with the full transcript: the newest
// turns are whole, and older messages lost nothing but the text of results.
// Thinking is left to signatures.
func checkHistory(t *rapid.T, cfg core.Config, got, full []provider.Message) (cleared bool) {
	got, _ = splitThinking(got)
	full, _ = splitThinking(full)
	if got[0].Parts[0] != full[0].Parts[0] {
		t.Fatalf("the prompt became %+v", got[0])
	}
	keep := 2 * max(1, cfg.KeepTurns)
	offset := len(full) - len(got)
	for i := 1; i < len(got); i++ {
		want := full[offset+i]
		if reflect.DeepEqual(got[i], want) {
			continue
		}
		if i >= len(got)-keep {
			t.Fatalf("message %d of %d changed, though the last %d are kept", i, len(got), keep)
		}
		cleared = true
		for j, p := range want.Parts {
			if r, ok := p.(provider.ToolResult); ok && !reflect.DeepEqual(got[i].Parts[j], p) {
				r.Content = fmt.Sprintf("[cleared: %d bytes]", len(r.Content))
				p = r
			}
			if !reflect.DeepEqual(got[i].Parts[j], p) {
				t.Fatalf("message %d part %d is %+v, want %+v", i, j, got[i].Parts[j], p)
			}
		}
	}
	return cleared
}

func TestPropCoreInvariants(t *testing.T) {
	seen := map[string]int{} // guards against scripts that never get anywhere
	checkCases(t, func(t *rapid.T) {
		var full []provider.Message
		var spent provider.Usage
		summaries := 0
		play(t, func(cfg core.Config, before core.State, in core.Input, s core.State, effect core.Effect) {
			switch in := in.(type) {
			case core.ModelResult:
				full = append(full, in.Message)
				spent = spent.Add(in.Usage).Add(in.Wasted)
			case core.Compacted:
				spent = spent.Add(in.Usage)
				if in.Summary != "" {
					summaries++
					seen[fmt.Sprintf("summary %d", min(summaries, 2))]++
				}
			}
			newest := s.Messages[len(s.Messages)-1]
			if _, ok := in.(core.Compacted); !ok && newest.Role == provider.RoleUser {
				full = append(full, newest)
			}

			if s.Usage != spent {
				t.Fatalf("usage is %+v, want %+v", s.Usage, spent)
			}
			if cfg.MaxToolCalls > 0 && s.ToolCalls > cfg.MaxToolCalls {
				t.Fatalf("%d tool calls, over the limit of %d", s.ToolCalls, cfg.MaxToolCalls)
			}
			cleared := checkHistory(t, cfg, s.Messages, full)
			if cleared {
				seen["clearing"]++
			}
			_, left := splitThinking(s.Messages)
			_, all := splitThinking(full)
			switch {
			case !cleared && summaries == 0 && len(left) != len(all):
				t.Fatalf("%d of %d thinking parts are left, though nothing was compacted", len(left), len(all))
			case cleared && len(left) > 0:
				seen["thinking after clearing"]++
			case summaries > 0 && len(left) > 0:
				seen["thinking after a summary"]++
			}
			checkPairs(t, s.Messages)

			_, compacting := effect.(core.Compact)
			if s.Compacting != compacting {
				t.Fatalf("compacting is %v with effect %T", s.Compacting, effect)
			}
			switch effect := effect.(type) {
			case core.CallModel:
				if !reflect.DeepEqual(effect.Request.Messages, s.Messages) {
					t.Fatalf("the request differs from the conversation")
				}
			case core.RunTools:
				if !reflect.DeepEqual(effect.Calls, s.Pending) || len(s.Pending) == 0 {
					t.Fatalf("asked to run %+v with %+v pending", effect.Calls, s.Pending)
				}
				return
			case core.Compact:
				checkPairs(t, effect.Request.Messages)
			case core.Done:
				seen[string(effect.Reason)]++
				if !s.Finished || len(s.Pending) > 0 {
					t.Fatalf("done with state %+v", s)
				}
				if effect.Reason != core.Completed && newest.Role != provider.RoleUser {
					t.Fatalf("stopped before the last calls got their results")
				}
				return
			}

			// Another model call is due. If every limit still has room before it, no
			// limit can be passed by more than that one call.
			if len(s.Pending) > 0 {
				t.Fatalf("%T with %d calls pending", effect, len(s.Pending))
			}
			if newest.Role != provider.RoleUser {
				t.Fatalf("%T after a message from %q", effect, newest.Role)
			}
			if (cfg.MaxTurns > 0 && s.Turn >= cfg.MaxTurns) ||
				(cfg.MaxInputTokens > 0 && spent.Input+spent.CacheRead+spent.CacheWrite >= cfg.MaxInputTokens) ||
				(cfg.MaxOutputTokens > 0 && spent.Output >= cfg.MaxOutputTokens) {
				t.Fatalf("%T at turn %d with %+v used, limits %+v", effect, s.Turn, spent, cfg)
			}
		})
	})
	for _, want := range []string{"clearing", "summary 1", "summary 2", "thinking after clearing", "thinking after a summary", "completed", "max_turns", "budget"} {
		if seen[want] == 0 {
			t.Errorf("no run got as far as %q", want)
		}
	}
	t.Log(seen)
}

func TestPropDeterministic(t *testing.T) {
	cases := 0
	checkCases(t, func(t *rapid.T) {
		cases++
		encode := func(v any) string {
			data, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			return string(data)
		}
		play(t, func(cfg core.Config, before core.State, in core.Input, after core.State, effect core.Effect) {
			// Once more from the same state, and from a copy that was stored.
			var stored core.State
			if err := json.Unmarshal([]byte(encode(before)), &stored); err != nil {
				t.Fatal(err)
			}
			for _, s := range []core.State{before, stored} {
				again, effectAgain, err := core.Next(cfg, s, in)
				if err != nil {
					t.Fatal(err)
				}
				if got, want := encode(again), encode(after); got != want {
					t.Fatalf("state differs:\n got %s\nwant %s", got, want)
				}
				if got, want := encode(effectAgain), encode(effect); got != want {
					t.Fatalf("effect differs:\n got %s\nwant %s", got, want)
				}
			}
		})
	})
	if cases < 1000 {
		t.Errorf("only %d cases ran", cases)
	}
}
