package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hellosyed/harness/agent/core"
	"github.com/hellosyed/harness/provider"
	"github.com/hellosyed/harness/provider/anthropic"
	"github.com/hellosyed/harness/provider/fake"
	"github.com/hellosyed/harness/retry"
	"github.com/hellosyed/harness/tool/builtin"
)

// recordingClock notes the waits and lets no time pass.
type recordingClock struct{ waits []time.Duration }

func (c *recordingClock) Sleep(ctx context.Context, d time.Duration) error {
	c.waits = append(c.waits, d)
	return ctx.Err()
}

// api stands in for the Anthropic API. It gives each request the next answer,
// and the last answer to all requests after that.
type api struct {
	answers []http.HandlerFunc
	bodies  []string // of the requests so far
}

func (a *api) start(t *testing.T) provider.Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		answer := a.answers[min(len(a.bodies), len(a.answers)-1)]
		a.bodies = append(a.bodies, string(body))
		answer(w, r)
	}))
	t.Cleanup(srv.Close)
	return anthropic.New("k", anthropic.WithBaseURL(srv.URL))
}

func status(code int, header ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for i := 0; i < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		w.WriteHeader(code)
	}
}

// sse answers with a stream of events, each given as its type and data.
func sse(events ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for i := 0; i < len(events); i += 2 {
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", events[i], events[i+1])
		}
	}
}

func sayHello() http.HandlerFunc {
	return sse(
		"content_block_start", `{"index":0,"content_block":{"type":"text","text":"hello"}}`,
		"content_block_stop", `{"index":0}`,
		"message_delta", `{"delta":{"stop_reason":"end_turn"}}`,
		"message_stop", `{}`,
	)
}

// transcript is that of a run answered with nothing but text.
func transcript(prompt, answer string) []provider.Message {
	return []provider.Message{
		{Role: provider.RoleUser, Parts: []provider.Part{provider.Text{Text: prompt}}},
		{Role: provider.RoleAssistant, Parts: []provider.Part{provider.Text{Text: answer}}},
	}
}

func TestRetry529ThenSuccess(t *testing.T) {
	server := &api{answers: []http.HandlerFunc{status(529), status(529), sayHello()}}
	clock := &recordingClock{}
	// Attempts are not turns, so a limit of one turn leaves room for them.
	res, err := Run(t.Context(), core.Config{Model: "m", MaxTurns: 1}, server.start(t), nil, "hi", WithClock(clock))
	if err != nil {
		t.Fatal(err)
	}
	if want := transcript("hi", "hello"); !reflect.DeepEqual(res.Messages, want) {
		t.Errorf("got  %+v\nwant %+v", res.Messages, want)
	}
	if len(server.bodies) != 3 || len(clock.waits) != 2 {
		t.Fatalf("got %d requests and %d waits", len(server.bodies), len(clock.waits))
	}
	if server.bodies[1] != server.bodies[0] || server.bodies[2] != server.bodies[0] {
		t.Errorf("requests differ: %q", server.bodies)
	}
}

func TestNoRetryOn400(t *testing.T) {
	server := &api{answers: []http.HandlerFunc{status(400), sayHello()}}
	clock := &recordingClock{}
	_, err := Run(t.Context(), core.Config{}, server.start(t), nil, "hi", WithClock(clock))
	var apiErr *anthropic.Error
	if !errors.As(err, &apiErr) || apiErr.Status != 400 || errors.Is(err, retry.ErrExhausted) {
		t.Errorf("got error %v", err)
	}
	if len(server.bodies) != 1 || len(clock.waits) != 0 {
		t.Errorf("got %d requests and waits %v", len(server.bodies), clock.waits)
	}
}

func TestRetryAfterHonored(t *testing.T) {
	// Longer than any backoff, which must not cut it short.
	server := &api{answers: []http.HandlerFunc{status(429, "Retry-After", "90"), sayHello()}}
	clock := &recordingClock{}
	if _, err := Run(t.Context(), core.Config{}, server.start(t), nil, "hi", WithClock(clock)); err != nil {
		t.Fatal(err)
	}
	if want := []time.Duration{90 * time.Second}; !reflect.DeepEqual(clock.waits, want) {
		t.Errorf("waited %v, want %v", clock.waits, want)
	}
}

func TestMidStreamFailureDiscarded(t *testing.T) {
	// One complete tool call, and a second one that is cut off.
	partial := []string{
		"content_block_start", `{"index":0,"content_block":{"type":"text","text":"let me"}}`,
		"content_block_stop", `{"index":0}`,
		"content_block_start", `{"index":1,"content_block":{"type":"tool_use","id":"1","name":"echo"}}`,
		"content_block_delta", `{"index":1,"delta":{"type":"input_json_delta","partial_json":"{\"text\":\"a\"}"}}`,
		"content_block_stop", `{"index":1}`,
		"content_block_start", `{"index":2,"content_block":{"type":"tool_use","id":"2","name":"echo"}}`,
		"content_block_delta", `{"index":2,"delta":{"type":"input_json_delta","partial_json":"{\"te"}}`,
	}
	overloaded := []string{"error", `{"error":{"type":"overloaded_error","message":"busy"}}`}
	for name, failure := range map[string]http.HandlerFunc{
		"error event": sse(slices.Concat(partial, overloaded)...),
		"early end":   sse(partial...),
		"dropped connection": func(w http.ResponseWriter, r *http.Request) {
			sse(partial...)(w, r)
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := &api{answers: []http.HandlerFunc{failure, sayHello()}}
			var events []string
			res, err := Run(t.Context(), core.Config{}, server.start(t), registry(t, builtin.Echo()), "hi",
				WithClock(&recordingClock{}),
				WithObserver(ObserverFunc(func(ev Event) {
					events = append(events, strings.TrimPrefix(fmt.Sprintf("%T", ev), "agent."))
				})))
			if err != nil {
				t.Fatal(err)
			}
			if want := transcript("hi", "hello"); !reflect.DeepEqual(res.Messages, want) {
				t.Errorf("got  %+v\nwant %+v", res.Messages, want)
			}
			// No tool ran, not even the one whose call was complete.
			want := []string{"MessageAdded", "TurnStart", "TextDelta", "Retry", "TextDelta", "MessageAdded", "Done"}
			if !reflect.DeepEqual(events, want) {
				t.Errorf("got events %v, want %v", events, want)
			}
			if len(server.bodies) != 2 || server.bodies[1] != server.bodies[0] {
				t.Errorf("sent %q", server.bodies)
			}
		})
	}
}

func TestRetriesExhausted(t *testing.T) {
	call := sse(
		"content_block_start", `{"index":0,"content_block":{"type":"tool_use","id":"1","name":"echo"}}`,
		"content_block_delta", `{"index":0,"delta":{"type":"input_json_delta","partial_json":"{\"text\":\"a\"}"}}`,
		"content_block_stop", `{"index":0}`,
		"message_delta", `{"delta":{"stop_reason":"tool_use"}}`,
		"message_stop", `{}`,
	)
	server := &api{answers: []http.HandlerFunc{call, status(529)}}
	clock := &recordingClock{}
	var retries []Retry
	res, err := Run(t.Context(), core.Config{}, server.start(t), registry(t, builtin.Echo()), "hi", WithClock(clock),
		WithObserver(ObserverFunc(func(ev Event) {
			if r, ok := ev.(Retry); ok {
				retries = append(retries, r)
			}
		})))
	var apiErr *anthropic.Error
	if !errors.Is(err, retry.ErrExhausted) || !errors.Is(err, provider.ErrRetryable) ||
		!errors.As(err, &apiErr) || apiErr.Status != 529 {
		t.Errorf("got error %v", err)
	}
	if n := len(server.bodies) - 1; n != 5 {
		t.Errorf("made %d attempts, want 5", n)
	}
	if len(retries) != 4 || len(clock.waits) != 4 {
		t.Fatalf("got %d retry events and %d waits, want 4 of each", len(retries), len(clock.waits))
	}
	for i, r := range retries {
		if r.Attempt != i+1 || r.Wait != clock.waits[i] || !errors.As(r.Err, &apiErr) {
			t.Errorf("event %d is %+v, waited %v", i, r, clock.waits[i])
		}
	}
	// The steps before the failure are kept.
	if len(res.Messages) != 3 {
		t.Errorf("got transcript %+v", res.Messages)
	}
}

func TestWithRetry(t *testing.T) {
	model := fake.Forever(fake.Turn{EndEarly: true})
	clock := &recordingClock{}
	_, err := Run(t.Context(), core.Config{}, model, nil, "hi", WithClock(clock), WithRetry(retry.Policy{MaxAttempts: 1}))
	if !errors.Is(err, retry.ErrExhausted) || !errors.Is(err, provider.ErrIncompleteStream) {
		t.Errorf("got error %v", err)
	}
	if n := len(model.Requests()); n != 1 || len(clock.waits) != 0 {
		t.Errorf("made %d attempts with waits %v", n, clock.waits)
	}
}

func TestCancelWhileWaiting(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	model := fake.New(fake.Call(provider.ToolCall{ID: "1", Name: "echo", Input: json.RawMessage(`{"text":"a"}`)}), fake.Turn{EndEarly: true})
	res, err := Run(ctx, core.Config{}, model, registry(t, builtin.Echo()), "hi",
		WithRetry(retry.Policy{Base: time.Hour, Cap: time.Hour}),
		WithObserver(ObserverFunc(func(ev Event) {
			if _, ok := ev.(Retry); ok {
				cancel()
			}
		})))
	if !errors.Is(err, context.Canceled) || errors.Is(err, provider.ErrRetryable) {
		t.Errorf("got error %v", err)
	}
	if len(res.Messages) != 3 || len(model.Requests()) != 2 {
		t.Errorf("got %d messages after %d model calls", len(res.Messages), len(model.Requests()))
	}
}
