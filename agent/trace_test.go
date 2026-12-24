package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/hellosyed/harness/agent/core"
	"github.com/hellosyed/harness/provider"
	"github.com/hellosyed/harness/provider/anthropic"
	"github.com/hellosyed/harness/provider/fake"
	"github.com/hellosyed/harness/tool"
	"github.com/hellosyed/harness/tool/builtin"
)

// named is a fake that says which API it stands for.
type named struct{ *fake.Provider }

func (named) Name() string { return "example" }

func record() (*tracetest.SpanRecorder, Option) {
	rec := tracetest.NewSpanRecorder()
	return rec, WithTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
}

// tree writes the spans one per line in the order they started, indented below
// their parents.
func tree(spans []sdktrace.ReadWriteSpan) string {
	depth := map[trace.SpanID]int{}
	var out strings.Builder
	for _, s := range spans {
		if s.Parent().IsValid() {
			depth[s.SpanContext().SpanID()] = depth[s.Parent().SpanID()] + 1
		}
		out.WriteString(strings.Repeat("  ", depth[s.SpanContext().SpanID()]) + s.Name())
		if s.Status().Code == codes.Error {
			out.WriteString(" !" + attr(s, "error.type"))
		}
		out.WriteString("\n")
	}
	return out.String()
}

func attr(s sdktrace.ReadOnlySpan, key attribute.Key) string {
	for _, a := range s.Attributes() {
		if a.Key == key {
			return a.Value.String()
		}
	}
	return ""
}

func TestSpans(t *testing.T) {
	const secret = "the-secret"
	inner := tool.New("inner", "", func(ctx context.Context, _ struct{}) (string, error) {
		// A tool can add spans of its own below that of its call.
		_, span := trace.SpanFromContext(ctx).TracerProvider().Tracer("test").Start(ctx, "query")
		span.End()
		return strings.Repeat(secret, 100), nil
	})
	fails := tool.New("fails", "", func(context.Context, struct{}) (string, error) { return "", errors.New(secret) })
	call := func(id, name string) provider.ToolCall {
		return provider.ToolCall{ID: id, Name: name, Input: json.RawMessage(`{}`)}
	}

	first := fake.Call(call("1", "inner"), call("2", "fails"), call("3", secret))
	first.Usage = provider.Usage{Input: 10, Output: 2}
	busy := fake.Turn{Usage: provider.Usage{Input: 1}, Err: fmt.Errorf("%s: %w", secret, provider.ErrIncompleteStream), ErrAt: 1}
	second := fake.Call(echoCall("4", secret))
	second.Usage = provider.Usage{Input: 100, Output: 3, CacheRead: 30_000, CacheWrite: 7}
	summary := fake.Say(secret)
	summary.Usage = provider.Usage{Input: 50, Output: 5}
	last := fake.Say(secret)
	last.Usage = provider.Usage{Input: 20, Output: 4}

	rec, traced := record()
	res, err := Run(t.Context(), core.Config{Model: "m", System: secret, MaxTokens: 9, CompactAt: 1000, KeepTurns: 1},
		named{fake.New(first, busy, second, summary, last)}, registry(t, inner, fails, builtin.Echo()), secret,
		traced, WithClock(&recordingClock{}))
	if err != nil {
		t.Fatal(err)
	}

	spans := rec.Started()
	const want = `invoke_agent
  turn
    chat m
    execute_tool unknown !tool_error
    execute_tool inner
      query
    execute_tool fails !tool_error
  turn
    chat m
    execute_tool echo
  chat m
  turn
    chat m
`
	if got := tree(spans); got != want {
		t.Fatalf("got\n%swant\n%s", got, want)
	}
	if n := len(rec.Ended()); n != len(spans) {
		t.Errorf("%d of %d spans ended", n, len(spans))
	}
	for i, wantAttrs := range map[int]map[attribute.Key]string{
		0: {
			"gen_ai.operation.name": "invoke_agent", "gen_ai.request.model": "m",
			"gen_ai.usage.input_tokens": "30188", "gen_ai.usage.output_tokens": "14",
			"gen_ai.response.finish_reasons": `["end_turn"]`,
		},
		1: {"harness.turn": "1"},
		3: {"gen_ai.operation.name": "execute_tool", "gen_ai.tool.name": "unknown", "gen_ai.tool.call.id": "3"},
		// The failed attempt counts, and so do tokens from the cache.
		8: {
			"gen_ai.operation.name": "chat", "gen_ai.provider.name": "example", "gen_ai.request.model": "m",
			"gen_ai.request.max_tokens": "9", "gen_ai.request.stream": "true", "gen_ai.response.finish_reasons": `["tool_use"]`,
			"gen_ai.usage.input_tokens": "30108", "gen_ai.usage.output_tokens": "3",
			"gen_ai.usage.cache_read.input_tokens": "30000", "gen_ai.usage.cache_write.input_tokens": "7",
		},
	} {
		for key, want := range wantAttrs {
			if got := attr(spans[i], key); got != want {
				t.Errorf("span %d (%s): %s is %q, want %q", i, spans[i].Name(), key, got, want)
			}
		}
	}
	if kind := spans[2].SpanKind(); kind != trace.SpanKindClient {
		t.Errorf("the model call has kind %v", kind)
	}
	events := spans[8].Events()
	if len(events) != 1 || events[0].Name != "retry" ||
		!slices.Contains(events[0].Attributes, attribute.String("error.type", "incomplete_stream")) {
		t.Errorf("the repeated call has events %+v", events)
	}
	if res.Usage.ContextTokens() != 30188 {
		t.Errorf("usage is %+v", res.Usage)
	}

	// Traces often go to other people than transcripts do.
	for _, s := range spans {
		if data := fmt.Sprintf("%v %v %v %v", s.Name(), s.Attributes(), s.Events(), s.Status()); strings.Contains(data, secret) {
			t.Errorf("content got into a span: %s", data)
		}
	}
}

func TestSpansOfFailedRuns(t *testing.T) {
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	overloaded := fake.Turn{Usage: provider.Usage{Input: 7}, Err: &anthropic.Error{Status: 400, Type: "bad_thing"}, ErrAt: 1}
	loop := fake.Forever(fake.Call(echoCall("1", "hi")))
	for name, tc := range map[string]struct {
		ctx    context.Context
		cfg    core.Config
		model  *fake.Provider
		prompt string
		want   string
	}{
		"model": {t.Context(), core.Config{}, fake.New(overloaded), "go", "invoke_agent !bad_thing\n  turn !bad_thing\n    chat  !bad_thing\n"},
		"summary": {
			t.Context(),
			core.Config{CompactAt: 1000, KeepTurns: 1},
			compactingScript(overloaded), "go",
			"invoke_agent !bad_thing\n" + strings.Repeat("  turn\n    chat \n    execute_tool echo\n", 3) + "  chat  !bad_thing\n",
		},
		"cancelled":  {cancelled, core.Config{}, loop, "go", "invoke_agent !canceled\n  turn !canceled\n    chat  !canceled\n"},
		"turn limit": {t.Context(), core.Config{MaxTurns: 1}, loop, "go", "invoke_agent !max_turns\n  turn\n    chat \n    execute_tool echo\n"},
		"no prompt":  {t.Context(), core.Config{}, loop, "", "invoke_agent !_OTHER\n"},
	} {
		rec, traced := record()
		if _, err := Run(tc.ctx, tc.cfg, tc.model, registry(t, builtin.Echo()), tc.prompt, traced); err == nil {
			t.Errorf("%s: the run did not fail", name)
		}
		if got := tree(rec.Started()); got != tc.want {
			t.Errorf("%s: got\n%swant\n%s", name, got, tc.want)
		}
		if started, ended := len(rec.Started()), len(rec.Ended()); started != ended {
			t.Errorf("%s: %d of %d spans ended", name, ended, started)
		}
		if name == "model" && attr(rec.Started()[0], "gen_ai.usage.input_tokens") != "7" {
			t.Errorf("%s: the tokens of the failed call are missing", name)
		}
	}
}
