package openai_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hellosyed/harness/provider"
	"github.com/hellosyed/harness/provider/openai"
)

func serve(t *testing.T, h http.HandlerFunc) *openai.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return openai.New("test-key", openai.WithBaseURL(srv.URL+"/v1/"))
}

func collect(t *testing.T, c *openai.Client, req provider.Request) (provider.Reply, error) {
	t.Helper()
	s, err := c.Stream(t.Context(), req)
	if err != nil {
		return provider.Reply{}, err
	}
	defer s.Close()
	return provider.Collect(s)
}

// replay collects the reply that the chunks amount to.
func replay(t *testing.T, chunks ...string) (provider.Reply, error) {
	t.Helper()
	return collect(t, serve(t, func(w http.ResponseWriter, _ *http.Request) {
		for _, c := range chunks {
			_, _ = io.WriteString(w, "data: "+c+"\n\n")
		}
	}), provider.Request{})
}

const (
	hi   = `{"choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}]}`
	done = "[DONE]"
)

func delta(d string) string { return `{"choices":[{"index":0,"delta":` + d + `}]}` }

func finish(reason string) string {
	return `{"choices":[{"index":0,"delta":{},"finish_reason":"` + reason + `"}]}`
}

func reply(stop provider.StopReason, parts ...provider.Part) provider.Reply {
	return provider.Reply{Message: provider.Message{Role: provider.RoleAssistant, Parts: parts}, Stop: stop}
}

func echo(id, input string) provider.ToolCall {
	return provider.ToolCall{ID: id, Name: "echo", Input: json.RawMessage(input)}
}

// Servers that offer this API differ in the details.
func TestServerDialects(t *testing.T) {
	text := provider.Text{Text: "hi"}
	for name, tc := range map[string]struct {
		chunks []string
		want   provider.Reply
	}{
		"no usage": {[]string{hi, finish("stop"), done}, reply(provider.StopEndTurn, text)},
		"reasoning and unknown fields": {
			[]string{delta(`{"reasoning":"hm","content":null}`), delta(`{"reasoning_content":"hm"}`), hi, `{"moderation":{}}`, finish("stop"), done},
			reply(provider.StopEndTurn, text),
		},
		"other choices": {
			[]string{hi, `{"choices":[{"index":1,"delta":{"content":"no"},"finish_reason":"length"}]}`, finish("stop"), done},
			reply(provider.StopEndTurn, text),
		},
		// Ollama sends each call whole.
		"whole calls": {
			[]string{
				delta(`{"content":"","tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"echo","arguments":"{\"n\":1}"}},{"index":1,"id":"b","type":"function","function":{"name":"echo","arguments":"{}"}}]}`),
				finish("tool_calls"), done,
			},
			reply(provider.StopToolUse, echo("a", `{"n":1}`), echo("b", `{}`)),
		},
		"calls without an index": {
			[]string{
				delta(`{"tool_calls":[{"id":"a","function":{"name":"echo","arguments":"{\"n\":1}"}}]}`),
				delta(`{"tool_calls":[{"id":"b","function":{"name":"echo","arguments":"{\"n\""}}]}`),
				delta(`{"tool_calls":[{"function":{"arguments":":2}"}}]}`),
				finish("tool_calls"), done,
			},
			reply(provider.StopToolUse, echo("a", `{"n":1}`), echo("b", `{"n":2}`)),
		},
		"interleaved calls that repeat their id": {
			[]string{
				delta(`{"tool_calls":[{"index":0,"id":"a","function":{"name":"echo","arguments":"{\"n\""}}]}`),
				delta(`{"tool_calls":[{"index":1,"id":"b","function":{"name":"echo","arguments":"{\"n\""}}]}`),
				delta(`{"tool_calls":[{"index":0,"id":"a","function":{"arguments":":1}"}}]}`),
				delta(`{"tool_calls":[{"index":1,"id":"b","function":{"arguments":":2}"}}]}`),
				finish("tool_calls"), done,
			},
			reply(provider.StopToolUse, echo("a", `{"n":1}`), echo("b", `{"n":2}`)),
		},
		"a new id with every piece": {
			[]string{
				delta(`{"tool_calls":[{"index":0,"id":"a","function":{"name":"echo","arguments":""}}]}`),
				delta(`{"tool_calls":[{"index":0,"id":"x","function":{"arguments":"{\"n\""}}]}`),
				delta(`{"tool_calls":[{"index":0,"id":"y","function":{"arguments":":1}"}}]}`),
				finish("tool_calls"), done,
			},
			reply(provider.StopToolUse, echo("a", `{"n":1}`)),
		},
		"stop after calls": {
			[]string{delta(`{"tool_calls":[{"index":0,"id":"a","function":{"name":"echo"}}]}`), finish("stop"), done},
			reply(provider.StopToolUse, echo("a", `{}`)),
		},
	} {
		got, err := replay(t, tc.chunks...)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %+v, %v\nwant %+v", name, got, err, tc.want)
		}
	}
}

func TestBrokenStreams(t *testing.T) {
	for name, tc := range map[string]struct {
		chunks    []string
		want      error // nil accepts any error
		retryable bool
	}{
		"nothing":          {nil, provider.ErrIncompleteStream, true},
		"no finish reason": {[]string{hi, done}, provider.ErrIncompleteStream, true},
		"no done":          {[]string{hi, finish("stop")}, provider.ErrIncompleteStream, true},
		"error object":     {[]string{hi, `{"error":{"message":"m","code":500}}`, done}, nil, true},
		"error text":       {[]string{hi, `{"error":"m"}`}, nil, true},
		"out of credit":    {[]string{hi, `{"error":{"code":"credit_balance_exhausted"}}`}, nil, false},
		"refusal":          {[]string{delta(`{"refusal":"I can't"}`), finish("stop"), done}, openai.ErrRefused, false},
		"content filter":   {[]string{hi, finish("content_filter"), done}, openai.ErrRefused, false},
		"unknown reason":   {[]string{hi, finish("brand_new"), done}, nil, false},
		"malformed JSON":   {[]string{hi, `{"choices":`}, nil, false},
	} {
		_, err := replay(t, tc.chunks...)
		if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) || errors.Is(err, provider.ErrRetryable) != tc.retryable {
			t.Errorf("%s: got error %v", name, err)
		}
	}
}

func TestHTTPErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		status    int
		header    map[string]string
		body      string
		retryable bool
		wait      time.Duration
		text      string // a part of the message
	}{
		"bad request":  {status: 400, body: `{"error":{"message":"why","type":"invalid_request_error","param":null,"code":null}}`, text: "HTTP 400: invalid_request_error: why"},
		"rate limit":   {status: 429, header: map[string]string{"Retry-After": "7"}, body: `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded"}}`, retryable: true, wait: 7 * time.Second, text: "rate_limit_exceeded"},
		"quota":        {status: 429, body: `{"error":{"type":"insufficient_quota","code":"brand_new"}}`, text: "insufficient_quota"},
		"spend limit":  {status: 429, body: `{"error":{"type":"x","code":"project_spend_limit_exceeded"}}`, text: "project_spend_limit_exceeded"},
		"asked not to": {status: 503, header: map[string]string{"X-Should-Retry": "false"}, text: "Service Unavailable"},
		"from a proxy": {status: 502, body: "<html>", retryable: true, text: "HTTP 502: Bad Gateway"},
		"only a text":  {status: 404, body: `{"error":"no such model"}`, text: "HTTP 404: no such model"},
	} {
		_, err := collect(t, serve(t, func(w http.ResponseWriter, _ *http.Request) {
			for k, v := range tc.header {
				w.Header().Set(k, v)
			}
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}), provider.Request{})
		var apiErr *openai.Error
		if !errors.As(err, &apiErr) || apiErr.Status != tc.status || apiErr.RetryAfter() != tc.wait {
			t.Errorf("%s: got error %#v", name, err)
			continue
		}
		if errors.Is(err, provider.ErrRetryable) != tc.retryable || !strings.Contains(err.Error(), tc.text) {
			t.Errorf("%s: got error %v, retryable %v", name, err, !tc.retryable)
		}
	}
}

func TestConnectionFailures(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "data: "+hi+"\n\n")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})
	if _, err := collect(t, c, provider.Request{}); !errors.Is(err, provider.ErrRetryable) {
		t.Errorf("dropped: got error %v", err)
	}
	srv := httptest.NewServer(nil)
	srv.Close()
	if _, err := collect(t, openai.New("", openai.WithBaseURL(srv.URL)), provider.Request{}); !errors.Is(err, provider.ErrRetryable) {
		t.Errorf("refused: got error %v", err)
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
	if _, err := collect(t, c, provider.Request{}); err == nil {
		t.Error("got no error")
	}
}

func TestRequest(t *testing.T) {
	var header http.Header
	var path, body string
	handler := func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		header, path, body = r.Header, r.Method+" "+r.URL.Path, string(data)
		_, _ = io.WriteString(w, "data: "+finish("stop")+"\n\ndata: [DONE]\n\n")
	}
	check := func(want string) {
		t.Helper()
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
	}

	_, err := collect(t, serve(t, handler), provider.Request{
		Model: "m", System: "s", MaxTokens: 7,
		Tools: []provider.ToolSpec{
			{Name: "grep", Description: "d", InputSchema: json.RawMessage(`{"type":"object","properties":{}}`)},
			{Name: "now"},
		},
		Messages: []provider.Message{
			{Role: provider.RoleUser, Parts: []provider.Part{provider.Text{Text: "go"}, provider.Text{Text: "on"}}},
			{Role: provider.RoleAssistant, Parts: []provider.Part{
				provider.Text{Text: "\n\n"},
				provider.Thinking{Text: "from another provider", Signature: "c2ln"},
				provider.ToolCall{ID: "1", Name: "grep", Input: json.RawMessage(`{"q": "x"}`)},
				provider.ToolCall{ID: "2", Name: "grep", Input: json.RawMessage(`{"q": "cut`)},
			}},
			{Role: provider.RoleUser, Parts: []provider.Part{
				provider.ToolResult{CallID: "1"},
				provider.ToolResult{CallID: "2", Content: "bad", IsError: true},
				provider.Text{Text: "more"},
			}},
			{Role: provider.RoleAssistant, Parts: []provider.Part{provider.Thinking{Signature: "c2ln"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if path != "POST /v1/chat/completions" || header.Get("Authorization") != "Bearer test-key" {
		t.Errorf("sent %s with %v", path, header)
	}
	check(`{
		"model": "m", "max_completion_tokens": 7, "stream": true, "stream_options": {"include_usage": true},
		"tools": [
			{"type": "function", "function": {"name": "grep", "description": "d", "parameters": {"type": "object", "properties": {}}}},
			{"type": "function", "function": {"name": "now", "parameters": {"type": "object"}}}
		],
		"messages": [
			{"role": "system", "content": "s"},
			{"role": "user", "content": "go\n\non"},
			{"role": "assistant", "tool_calls": [
				{"id": "1", "type": "function", "function": {"name": "grep", "arguments": "{\"q\": \"x\"}"}},
				{"id": "2", "type": "function", "function": {"name": "grep", "arguments": "{\"invalid_input\":\"{\\\"q\\\": \\\"cut\"}"}}
			]},
			{"role": "tool", "tool_call_id": "1", "content": ""},
			{"role": "tool", "tool_call_id": "2", "content": "Error: bad"},
			{"role": "user", "content": "more"}
		]
	}`)

	srv := httptest.NewServer(http.HandlerFunc(handler))
	defer srv.Close()
	if _, err := collect(t, openai.New("", openai.WithBaseURL(srv.URL)), provider.Request{
		Model: "m", Messages: []provider.Message{{Role: provider.RoleUser, Parts: []provider.Part{provider.Text{Text: "go"}}}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := header["Authorization"]; ok {
		t.Error("sent an empty key")
	}
	check(`{"model": "m", "stream": true, "stream_options": {"include_usage": true}, "messages": [{"role": "user", "content": "go"}]}`)
}
