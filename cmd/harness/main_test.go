package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hellosyed/harness/provider"
)

const (
	head = "event: message_start\ndata: {\"message\":{\"usage\":{\"input_tokens\":1}}}\n\n"
	tail = "event: message_stop\ndata: {}\n\n"
)

func text(s string) string {
	return "event: content_block_start\ndata: {\"index\":0,\"content_block\":{\"type\":\"text\"}}\n\n" +
		fmt.Sprintf("event: content_block_delta\ndata: {\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", s)
}

func call(input string) string {
	return "event: content_block_start\ndata: {\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"a\",\"name\":\"read_file\"}}\n\n" +
		fmt.Sprintf("event: content_block_delta\ndata: {\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":%q}}\n\n", input)
}

func end(reason string) string {
	return fmt.Sprintf("event: message_delta\ndata: {\"delta\":{\"stop_reason\":%q}}\n\n", reason) + tail
}

// env connects the way main does, only with these variables.
func env(vars map[string]string) connector {
	return func(name, model string) (provider.Provider, error) {
		return newProvider(context.Background(), name, model, func(name string) string { return vars[name] })
	}
}

func anthropicAt(url string) connector {
	return env(map[string]string{"ANTHROPIC_API_KEY": "k", "ANTHROPIC_BASE_URL": url})
}

// serve answers each request with the next reply.
func serve(t *testing.T, replies ...string) string {
	t.Helper()
	next := make(chan string, len(replies))
	for _, r := range replies {
		next <- r
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case reply := <-next:
			_, _ = io.WriteString(w, reply)
		default:
			http.Error(w, "no replies left", http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// The server holds back the end of its reply until the first words have been
// printed, so this can only pass if text is printed as it arrives.
func TestTextIsPrintedAsItArrives(t *testing.T) {
	printed := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, head+text("first"))
		w.(http.Flusher).Flush()
		select {
		case <-printed:
			_, _ = io.WriteString(w, text(" second")+end("end_turn"))
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	r, w := io.Pipe()
	var stderr bytes.Buffer
	code := make(chan int, 1)
	go func() {
		code <- run(ctx, []string{"hi"}, w, &stderr, anthropicAt(srv.URL))
		_ = w.Close()
	}()
	first := make([]byte, len("first"))
	if _, err := io.ReadFull(r, first); err != nil || string(first) != "first" {
		t.Fatalf("read %q, %v", first, err)
	}
	close(printed)
	rest, _ := io.ReadAll(r)
	if string(rest) != " second\n" {
		t.Errorf("then read %q", rest)
	}
	if c := <-code; c != 0 {
		t.Errorf("exit code %d: %s", c, stderr.String())
	}
}

func TestRun(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "note"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	for name, tc := range map[string]struct {
		args    []string
		replies []string
		code    int
		stdout  string
		stderr  string // a part of it
	}{
		"tool call": {
			args:    []string{"say", "hi"},
			replies: []string{head + text("Let me see.") + call(`{"path":"note"}`) + end("tool_use"), head + text("It said hi.\n") + end("end_turn")},
			stdout:  "Let me see.\nIt said hi.\n",
			stderr:  `[read_file] "{\"path\":\"note\"}"` + "\n",
		},
		"failed tool call": {
			args:    []string{"x"},
			replies: []string{head + call(`{"path":"../x"}`) + end("tool_use"), head + text("Sorry.") + end("end_turn")},
			stdout:  "Sorry.\n",
			stderr:  `[read_file] "{\"path\":\"../x\"}" failed: "../x is outside`,
		},
		"cut off":    {args: []string{"x"}, replies: []string{head + text("It is") + end("max_tokens")}, stdout: "It is\n", stderr: "cut off"},
		"turn limit": {args: []string{"-max-turns", "1", "x"}, replies: []string{head + call(`{"path":"note"}`) + end("tool_use")}, code: 1, stderr: "turn limit"},
		"budget": {
			args:    []string{"-max-input-tokens", "1", "x"},
			replies: []string{head + call(`{"path":"note"}`) + end("tool_use")},
			code:    1,
			stderr:  "budget used up after 1 input tokens, 0 output tokens and 1 tool calls",
		},
		"timeout": {args: []string{"-timeout", "1ns", "x"}, code: 1, stderr: "deadline exceeded"},
		"summary": {
			args: []string{"-compact-at", "10", "-keep-turns", "1", "x"},
			replies: []string{
				head + call(`{"path":"note"}`) + end("tool_use"),
				strings.Replace(head, ":1}", ":11}", 1) + call(`{"path":"note"}`) + end("tool_use"),
				head + text("the gist") + end("end_turn"),
				head + text("Done.") + end("end_turn"),
			},
			stdout: "Done.\n",
			stderr: "by a summary",
		},
		"retry": {
			args:    []string{"x"},
			replies: []string{head + text("It is"), head + text("It is done.") + end("end_turn")},
			stdout:  "It is\nIt is done.\n",
			stderr:  "attempt 1 failed, starting the reply over in",
		},
		"API error":   {args: []string{"x"}, code: 1, stderr: "HTTP 400"},
		"wrong root":  {args: []string{"-root", "nope", "x"}, code: 1, stderr: "nope"},
		"no prompt":   {code: 2, stderr: "Usage:"},
		"wrong flag":  {args: []string{"-nope"}, code: 2, stderr: "-nope"},
		"asked usage": {args: []string{"-h"}, stderr: "Usage:"},
	} {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), tc.args, &stdout, &stderr, anthropicAt(serve(t, tc.replies...)))
		if code != tc.code || stdout.String() != tc.stdout || !strings.Contains(stderr.String(), tc.stderr) {
			t.Errorf("%s: exit code %d\nstdout: %q\nstderr: %q", name, code, stdout.String(), stderr.String())
		}
	}
}

func TestMissingSettings(t *testing.T) {
	for want, args := range map[string][]string{
		"ANTHROPIC_API_KEY": {"x"},
		"OPENAI_API_KEY":    {"-provider", "openai", "-model", "m", "x"},
		"needs a -model":    {"-provider", "openai", "x"},
		`"nope"`:            {"-provider", "nope", "x"},
	} {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), args, &stdout, &stderr, env(nil))
		if code != 2 || !strings.Contains(stderr.String(), want) {
			t.Errorf("%v: exit code %d, stderr %q", args, code, stderr.String())
		}
	}
}

// A local server needs no key.
func TestOpenAI(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("note", []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	chunk := func(delta, reason string) string {
		return fmt.Sprintf("data: {\"choices\":[{\"delta\":%s,\"finish_reason\":%q}]}\n\n", delta, reason)
	}
	url := serve(t,
		chunk(`{"tool_calls":[{"id":"a","function":{"name":"read_file","arguments":"{\"path\":\"note\"}"}}]}`, "tool_calls")+"data: [DONE]\n\n",
		chunk(`{"content":"It says hi."}`, "stop")+"data: [DONE]\n\n")

	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"-provider", "openai", "-model", "m", "x"}, &stdout, &stderr, env(map[string]string{"OPENAI_BASE_URL": url}))
	if code != 0 || stdout.String() != "It says hi.\n" || !strings.Contains(stderr.String(), "[read_file]") {
		t.Errorf("exit code %d\nstdout: %q\nstderr: %q", code, stdout.String(), stderr.String())
	}
}
