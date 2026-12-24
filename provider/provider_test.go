package provider_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"testing"

	"github.com/hellosyed/harness/internal/importcheck"
	"github.com/hellosyed/harness/provider"
)

func TestProviderImports(t *testing.T) {
	importcheck.Allow(t, "context", "encoding/json", "errors", "io")
}

func TestJSONRoundTrip(t *testing.T) {
	message := provider.Message{Role: provider.RoleAssistant, Parts: []provider.Part{
		provider.Text{},
		provider.Text{Text: "a <b> & \u2028 \"c\"\n"},
		provider.Thinking{Text: "a <b>\n", Signature: "c2ln+/=="},
		provider.Thinking{Signature: "text left out"},
		provider.Thinking{Redacted: "ZW5j"},
		provider.ToolCall{ID: "1", Name: "spaced", Input: json.RawMessage(`{ "q": "<a&b>",  "n": 1.0 }`)},
		provider.ToolCall{ID: "2", Name: "malformed", Input: json.RawMessage(`{"q": "cut o`)},
		provider.ToolCall{ID: "3", Name: "empty", Input: json.RawMessage{}},
		provider.ToolCall{ID: "4", Name: "nil"},
		provider.ToolCall{ID: "5", Name: "null", Input: json.RawMessage(`null`)},
		provider.ToolResult{CallID: "1", Content: "boom", IsError: true},
		provider.ToolResult{},
	}}
	usage := provider.Usage{Input: 1, Output: 2, CacheRead: 3, CacheWrite: 1 << 60}
	spec := provider.ToolSpec{Name: "t", Description: "d", InputSchema: json.RawMessage(`{ "type": "object" }`)}

	for _, want := range []any{
		message,
		provider.Message{},
		provider.Message{Role: provider.RoleUser, Parts: []provider.Part{}},
		provider.Text{Text: "x"},
		provider.ToolCall{ID: "1", Name: "n", Input: json.RawMessage(`{ }`)},
		provider.ToolResult{CallID: "1", Content: "c", IsError: true},
		spec,
		provider.ToolSpec{},
		usage,
		provider.Request{},
		provider.Request{
			Model: "m", System: "s", MaxTokens: 5,
			Messages: []provider.Message{message},
			Tools:    []provider.ToolSpec{spec},
		},
		provider.Reply{Message: message, Usage: usage, Stop: provider.StopSequence},
		provider.TextDelta{Text: "x"},
		provider.ToolCallStart{Index: 1, ID: "a", Name: "b"},
		provider.ToolArgsDelta{Index: 1, JSON: `{"a`},
		provider.ToolCallEnd{Index: 1},
		provider.Stop{Reason: provider.StopEndTurn},
	} {
		first, err := json.Marshal(want)
		if err != nil {
			t.Errorf("%T: %v", want, err)
			continue
		}
		got := reflect.New(reflect.TypeOf(want))
		if err := json.Unmarshal(first, got.Interface()); err != nil {
			t.Errorf("%T: %v\n%s", want, err, first)
			continue
		}
		if !reflect.DeepEqual(got.Elem().Interface(), want) {
			t.Errorf("%T changed:\n got %#v\nwant %#v", want, got.Elem().Interface(), want)
		}
		second, err := json.Marshal(got.Interface())
		if err != nil || !bytes.Equal(first, second) {
			t.Errorf("%T encodes differently the second time (%v):\n%s\n%s", want, err, first, second)
		}
	}
}

func TestMessageRejectsBadParts(t *testing.T) {
	for _, parts := range [][]provider.Part{{nil}, {&provider.Text{Text: "pointer"}}} {
		if _, err := json.Marshal(provider.Message{Parts: parts}); err == nil {
			t.Errorf("encoded %#v", parts)
		}
	}
	for _, data := range []string{
		`{"parts":[{}]}`,
		`{"parts":[{"image":{}}]}`,
		`{"parts":[{"text":{"text":"a"},"tool_result":{}}]}`,
		`{"parts":[{"thinking":{},"tool_call":{}}]}`,
	} {
		var m provider.Message
		if err := json.Unmarshal([]byte(data), &m); err == nil {
			t.Errorf("decoded %s", data)
		}
	}
}

type events struct {
	list []provider.Event
	end  error
}

func (e *events) Next() (provider.Event, error) {
	if len(e.list) == 0 {
		return nil, e.end
	}
	ev := e.list[0]
	e.list = e.list[1:]
	return ev, nil
}

func (e *events) Close() error { return nil }

func TestCollect(t *testing.T) {
	got, err := provider.Collect(&events{end: io.EOF, list: []provider.Event{
		provider.Usage{Input: 10},
		provider.TextDelta{Text: "let me "},
		provider.TextDelta{Text: "look"},
		provider.ToolCallStart{Index: 1, ID: "a", Name: "grep"},
		provider.ToolCallStart{Index: 2, ID: "b", Name: "now"},
		provider.ToolArgsDelta{Index: 1, JSON: `{"q":`},
		provider.ToolCallEnd{Index: 2},
		provider.ToolArgsDelta{Index: 1, JSON: `"x"}`},
		provider.ToolCallEnd{Index: 1},
		provider.Usage{Input: 10, Output: 7},
		provider.Stop{Reason: provider.StopToolUse},
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := provider.Reply{
		Message: provider.Message{Role: provider.RoleAssistant, Parts: []provider.Part{
			provider.Text{Text: "let me look"},
			provider.ToolCall{ID: "a", Name: "grep", Input: json.RawMessage(`{"q":"x"}`)},
			provider.ToolCall{ID: "b", Name: "now", Input: json.RawMessage(`{}`)},
		}},
		Usage: provider.Usage{Input: 10, Output: 7},
		Stop:  provider.StopToolUse,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestCollectFailures(t *testing.T) {
	boom := errors.New("boom")
	used := provider.Usage{Input: 10, Output: 7}
	start := provider.ToolCallStart{Index: 0, ID: "a", Name: "b"}
	stop := provider.Stop{Reason: provider.StopEndTurn}
	for name, tc := range map[string]struct {
		in   events
		want error // nil accepts any error
	}{
		"no stop":            {events{[]provider.Event{provider.TextDelta{Text: "hi"}}, io.EOF}, provider.ErrIncompleteStream},
		"open tool call":     {events{[]provider.Event{start, stop}, io.EOF}, provider.ErrIncompleteStream},
		"error mid-stream":   {events{[]provider.Event{start}, boom}, boom},
		"started twice":      {events{[]provider.Event{start, start, stop}, io.EOF}, nil},
		"input with no call": {events{[]provider.Event{provider.ToolArgsDelta{}, stop}, io.EOF}, nil},
		"end with no call":   {events{[]provider.Event{provider.ToolCallEnd{}, stop}, io.EOF}, nil},
	} {
		tc.in.list = append([]provider.Event{used}, tc.in.list...)
		got, err := provider.Collect(&tc.in)
		if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
			t.Errorf("%s: got error %v, want %v", name, err, tc.want)
		}
		if !reflect.DeepEqual(got, provider.Reply{Usage: used}) {
			t.Errorf("%s: got %+v, want nothing but the usage", name, got)
		}
	}
}
