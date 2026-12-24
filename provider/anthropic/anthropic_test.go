package anthropic_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hellosyed/harness/provider"
	"github.com/hellosyed/harness/provider/anthropic"
)

func serve(t *testing.T, h http.HandlerFunc) *anthropic.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return anthropic.New("test-key", anthropic.WithBaseURL(srv.URL))
}

func collect(ctx context.Context, c *anthropic.Client) (provider.Reply, error) {
	s, err := c.Stream(ctx, provider.Request{Model: "m"})
	if err != nil {
		return provider.Reply{}, err
	}
	defer s.Close()
	return provider.Collect(s)
}

// replay collects the reply that body, an event stream, amounts to.
func replay(t *testing.T, body string) (provider.Reply, error) {
	t.Helper()
	return collect(t.Context(), serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
}

// events builds a stream from data payloads, naming each event by its type.
func events(t *testing.T, payloads ...string) string {
	t.Helper()
	var b strings.Builder
	for _, p := range payloads {
		var e struct{ Type string }
		if err := json.Unmarshal([]byte(p), &e); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", e.Type, p)
	}
	return b.String()
}

const (
	start     = `{"type":"message_start","message":{"usage":{"input_tokens":5,"output_tokens":1}}}`
	textStart = `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`
	textDelta = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`
	textStop  = `{"type":"content_block_stop","index":0}`
	callStart = `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"a","name":"b","input":{}}}`
	stop      = `{"type":"message_stop"}`
)

func ended(reason string) string {
	return fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%q},"usage":{"output_tokens":9}}`, reason)
}

func hi(reason provider.StopReason) provider.Reply {
	return provider.Reply{
		Message: provider.Message{Role: provider.RoleAssistant, Parts: []provider.Part{provider.Text{Text: "hi"}}},
		Usage:   provider.Usage{Input: 5, Output: 9},
		Stop:    reason,
	}
}

func TestAnthropicFixture(t *testing.T) {
	fixture, err := os.ReadFile("../../testdata/anthropic/text_and_two_tools.sse")
	if err != nil {
		t.Fatal(err)
	}
	got, err := replay(t, string(fixture))
	if err != nil {
		t.Fatal(err)
	}
	want := provider.Reply{
		Message: provider.Message{Role: provider.RoleAssistant, Parts: []provider.Part{
			provider.Thinking{Text: "Two cities, two calls.", Signature: "RXhhbXBsZQ=="},
			provider.Text{Text: "I'll check both cities."},
			provider.ToolCall{ID: "toolu_01Paris", Name: "get_weather", Input: json.RawMessage(`{"location": "Paris"}`)},
			provider.ToolCall{ID: "toolu_01Tokyo", Name: "get_weather", Input: json.RawMessage(`{"location": "Tokyo"}`)},
		}},
		// 89 output tokens, not 2+89: the counts are running totals.
		Usage: provider.Usage{Input: 472, Output: 89, CacheRead: 1200, CacheWrite: 30},
		Stop:  provider.StopToolUse,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestUnknownAndPingEvents(t *testing.T) {
	got, err := replay(t, events(t,
		`{"type":"ping"}`, start, textStart,
		`{"type":"brand_new_event","index":0,"delta":{"type":"text_delta","text":"no"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"brand_new_delta","text":"no"}}`,
		textDelta, `{"type":"ping"}`, textStop,
		// Server tools send input_json_delta as well.
		`{"type":"content_block_start","index":1,"content_block":{"type":"server_tool_use","id":"s","name":"web_search"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{}"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":null}}`,
		ended("end_turn"),
		`{"type":"message_delta","delta":{}}`,
		stop, `{"type":"ping"}`,
	)+"event: not_json\ndata: ???\n\n")
	if err != nil {
		t.Fatal(err)
	}
	if want := hi(provider.StopEndTurn); !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestThinking(t *testing.T) {
	block := func(index int, content string, deltas ...string) []string {
		out := []string{fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":%s}`, index, content)}
		for _, d := range deltas {
			out = append(out, fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":%s}`, index, d))
		}
		return append(out, fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, index))
	}
	const empty = `{"type":"thinking","thinking":"","signature":""}`
	got, err := replay(t, events(t, slices.Concat([]string{start},
		// By default the API leaves the text out.
		block(0, empty, `{"type":"thinking_delta","thinking":""}`, `{"type":"signature_delta","signature":"c2ln"}`),
		block(1, `{"type":"redacted_thinking","data":"ZW5j"}`),
		block(2, `{"type":"text","text":"hi"}`),
		block(3, empty, `{"type":"thinking_delta","thinking":"a"}`, `{"type":"thinking_delta","thinking":"b"}`, `{"type":"signature_delta","signature":"c2ln"}`),
		block(4, empty, `{"type":"thinking_delta","thinking":"cut off"}`),
		[]string{ended("max_tokens"), stop})...))
	if err != nil {
		t.Fatal(err)
	}
	want := []provider.Part{
		provider.Thinking{Signature: "c2ln"},
		provider.Thinking{Redacted: "ZW5j"},
		provider.Text{Text: "hi"},
		provider.Thinking{Text: "ab", Signature: "c2ln"},
	}
	if !reflect.DeepEqual(got.Message.Parts, want) {
		t.Errorf("got  %+v\nwant %+v", got.Message.Parts, want)
	}
}

func TestStreamEndsEarly(t *testing.T) {
	for name, payloads := range map[string][]string{
		"nothing":         nil,
		"mid-text":        {start, textStart, textDelta},
		"before the stop": {start, textStart, textDelta, textStop, ended("end_turn")},
		"no stop reason":  {start, textStart, textDelta, textStop, stop},
	} {
		_, err := replay(t, events(t, payloads...))
		if !errors.Is(err, provider.ErrIncompleteStream) || !errors.Is(err, provider.ErrRetryable) {
			t.Errorf("%s: got error %v", name, err)
		}
	}
}

func TestConnectionDropsMidStream(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, events(t, start, textStart, textDelta))
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})
	if _, err := collect(t.Context(), c); !errors.Is(err, provider.ErrRetryable) {
		t.Errorf("got error %v", err)
	}
}

func TestErrorEvent(t *testing.T) {
	_, err := replay(t, events(t, start, textStart, textDelta,
		`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`))
	var apiErr *anthropic.Error
	if !errors.As(err, &apiErr) || apiErr.Type != "overloaded_error" || !errors.Is(err, provider.ErrRetryable) {
		t.Errorf("got error %v", err)
	}
}

func TestStopReasons(t *testing.T) {
	for reason, want := range map[string]provider.StopReason{
		"end_turn":                      provider.StopEndTurn,
		"max_tokens":                    provider.StopMaxTokens,
		"stop_sequence":                 provider.StopSequence,
		"model_context_window_exceeded": provider.StopMaxTokens,
	} {
		got, err := replay(t, events(t, start, textStart, textDelta, textStop, ended(reason), stop))
		if err != nil || !reflect.DeepEqual(got, hi(want)) {
			t.Errorf("%s: got %+v, %v", reason, got, err)
		}
	}
	for reason, want := range map[string]error{
		"refusal":                   anthropic.ErrRefused,
		"schema_enforcement_failed": nil,
		"brand_new_reason":          nil,
	} {
		_, err := replay(t, events(t, start, textStart, textDelta, textStop, ended(reason), stop))
		if err == nil || errors.Is(err, provider.ErrRetryable) || (want != nil && !errors.Is(err, want)) {
			t.Errorf("%s: got error %v", reason, err)
		}
	}
}

func TestToolCallLeftOpen(t *testing.T) {
	got, err := replay(t, events(t, start, callStart, ended("tool_use"), stop))
	if err != nil {
		t.Fatal(err)
	}
	if calls := got.Message.ToolCalls(); len(calls) != 1 || string(calls[0].Input) != `{}` {
		t.Errorf("got %+v", got)
	}
}

func TestHTTPErrors(t *testing.T) {
	const body = `{"type":"error","error":{"type":"some_error","message":"why"}}`
	for status, retryable := range map[int]bool{
		400: false, 401: false, 403: false, 404: false, 413: false,
		408: true, 409: true, 429: true, 500: true, 502: true, 529: true,
	} {
		for _, body := range []string{body, "<html>proxy</html>", ""} {
			_, err := collect(t.Context(), serve(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, body)
			}))
			var apiErr *anthropic.Error
			if !errors.As(err, &apiErr) || apiErr.Status != status {
				t.Errorf("%d: got error %v", status, err)
				continue
			}
			if errors.Is(err, provider.ErrRetryable) != retryable {
				t.Errorf("%d: retryable is %v", status, !retryable)
			}
			if strings.HasPrefix(body, "{") && (apiErr.Type != "some_error" || apiErr.Message != "why") {
				t.Errorf("%d: got %+v", status, apiErr)
			}
		}
	}
}

func TestRetryHeaders(t *testing.T) {
	for name, tc := range map[string]struct {
		status      int
		after       string
		shouldRetry string
		wait        time.Duration
		retryable   bool
	}{
		"seconds":        {status: 429, after: "42", wait: 42 * time.Second, retryable: true},
		"none":           {status: 429, retryable: true},
		"negative":       {status: 429, after: "-1", retryable: true},
		"date":           {status: 429, after: "Wed, 21 Oct 2026 07:28:00 GMT", retryable: true},
		"overflow":       {status: 429, after: "9223372036854775807", retryable: true},
		"asked not to":   {status: 500, shouldRetry: "false"},
		"no use in that": {status: 400, shouldRetry: "true"},
	} {
		_, err := collect(t.Context(), serve(t, func(w http.ResponseWriter, _ *http.Request) {
			if tc.after != "" {
				w.Header().Set("Retry-After", tc.after)
			}
			if tc.shouldRetry != "" {
				w.Header().Set("X-Should-Retry", tc.shouldRetry)
			}
			w.WriteHeader(tc.status)
		}))
		var apiErr *anthropic.Error
		if !errors.As(err, &apiErr) || apiErr.RetryAfter() != tc.wait || errors.Is(err, provider.ErrRetryable) != tc.retryable {
			t.Errorf("%s: got error %v, wait %v", name, err, apiErr.RetryAfter())
		}
	}
}

func TestConnectionRefused(t *testing.T) {
	srv := httptest.NewServer(nil)
	srv.Close()
	_, err := collect(t.Context(), anthropic.New("k", anthropic.WithBaseURL(srv.URL)))
	if !errors.Is(err, provider.ErrRetryable) {
		t.Errorf("got error %v", err)
	}
}

func TestCancelMidStream(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, events(t, start, textStart, textDelta))
		w.(http.Flusher).Flush()
		cancel()
		<-r.Context().Done()
	})
	_, err := collect(ctx, c)
	if !errors.Is(err, context.Canceled) || errors.Is(err, provider.ErrRetryable) {
		t.Errorf("got error %v", err)
	}
}

func TestKeyDoesNotFollowRedirects(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("followed a redirect to another host")
	}))
	defer other.Close()
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	})
	if _, err := collect(t.Context(), c); err == nil {
		t.Error("got no error")
	}
}

func TestRequest(t *testing.T) {
	var header http.Header
	var path, body string
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		header, path, body = r.Header, r.Method+" "+r.URL.Path, string(data)
		_, _ = io.WriteString(w, events(t, start, ended("end_turn"), stop))
	})
	send := func(req provider.Request) {
		t.Helper()
		s, err := c.Stream(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if _, err := provider.Collect(s); err != nil {
			t.Fatal(err)
		}
	}

	send(provider.Request{
		Model: "m", System: "s", MaxTokens: 7,
		Tools: []provider.ToolSpec{
			{Name: "grep", Description: "d", InputSchema: json.RawMessage(`{"type":"object","properties":{}}`)},
			{Name: "now"},
		},
		Messages: []provider.Message{
			{Role: provider.RoleUser, Parts: []provider.Part{provider.Text{Text: "go"}}},
			{Role: provider.RoleAssistant, Parts: []provider.Part{
				provider.Text{},
				provider.Text{Text: "\n\n"},
				provider.Thinking{Signature: "c2ln"},
				provider.Thinking{Redacted: "ZW5j"},
				provider.Thinking{Text: "from another provider"},
				provider.ToolCall{ID: "1", Name: "grep", Input: json.RawMessage(`{"q": "x"}`)},
				provider.ToolCall{ID: "2", Name: "grep", Input: json.RawMessage(`{"q": "cut`)},
				provider.ToolCall{ID: "3", Name: "grep", Input: json.RawMessage(`[1]`)},
			}},
			{Role: provider.RoleUser, Parts: []provider.Part{
				provider.ToolResult{CallID: "1", Content: "found"},
				provider.ToolResult{CallID: "2", Content: "bad", IsError: true},
				provider.ToolResult{CallID: "3"},
			}},
			{Role: provider.RoleAssistant}, // an empty reply
		},
	})
	if path != "POST /v1/messages" {
		t.Errorf("sent %s", path)
	}
	for name, want := range map[string]string{
		"X-Api-Key": "test-key", "Anthropic-Version": "2026-10-21", "Content-Type": "application/json",
	} {
		if got := header.Get(name); got != want {
			t.Errorf("%s is %q, want %q", name, got, want)
		}
	}
	const want = `{
		"model": "m", "max_tokens": 7, "system": "s", "stream": true,
		"tools": [
			{"name": "grep", "description": "d", "input_schema": {"type": "object", "properties": {}}},
			{"name": "now", "input_schema": {"type": "object"}}
		],
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "go"}]},
			{"role": "assistant", "content": [
				{"type": "thinking", "thinking": "", "signature": "c2ln"},
				{"type": "redacted_thinking", "data": "ZW5j"},
				{"type": "tool_use", "id": "1", "name": "grep", "input": {"q": "x"}},
				{"type": "tool_use", "id": "2", "name": "grep", "input": {"invalid_input": "{\"q\": \"cut"}},
				{"type": "tool_use", "id": "3", "name": "grep", "input": {"invalid_input": "[1]"}}
			]},
			{"role": "user", "content": [
				{"type": "tool_result", "tool_use_id": "1", "content": "found"},
				{"type": "tool_result", "tool_use_id": "2", "content": "bad", "is_error": true},
				{"type": "tool_result", "tool_use_id": "3", "content": ""}
			]}
		]
	}`
	var gotJSON, wantJSON any
	if err := json.Unmarshal([]byte(body), &gotJSON); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &wantJSON); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotJSON, wantJSON) {
		t.Errorf("sent %s", body)
	}

	send(provider.Request{Model: "m"})
	if !strings.Contains(body, fmt.Sprintf(`"max_tokens":%d`, anthropic.DefaultMaxTokens)) ||
		strings.Contains(body, "system") || strings.Contains(body, "tools") {
		t.Errorf("sent %s", body)
	}
}
