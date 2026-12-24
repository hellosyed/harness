package claudecli_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hellosyed/harness/provider"
	"github.com/hellosyed/harness/provider/claudecli"
)

const plan = `{"loggedIn":true,"authMethod":"claude.ai","subscriptionType":"pro"}`

// The test binary stands in for the claude command when this is set.
const fakeDir = "HARNESS_FAKE_CLAUDE"

type call struct {
	Args  []string
	Stdin string
	Env   []string
	Files int
}

func TestMain(m *testing.M) {
	if dir := os.Getenv(fakeDir); dir != "" {
		fakeClaude(dir)
		return
	}
	os.Exit(m.Run())
}

func fakeClaude(dir string) {
	if slices.Equal(os.Args[1:], []string{"auth", "status"}) {
		status, _ := os.ReadFile(filepath.Join(dir, "status"))
		_, _ = os.Stdout.Write(status)
		return
	}
	var stdin strings.Builder
	_, _ = os.Stdin.WriteTo(&stdin)
	files, _ := os.ReadDir(".")
	data, _ := json.Marshal(call{Args: os.Args[1:], Stdin: stdin.String(), Env: os.Environ(), Files: len(files)})
	_ = os.WriteFile(filepath.Join(dir, "call"), data, 0o600)
	reply, err := os.ReadFile(filepath.Join(dir, "reply"))
	if err != nil {
		time.Sleep(time.Minute)
	}
	_, _ = os.Stdout.Write(reply)
	if strings.Contains(string(reply), `"is_error":true`) {
		os.Exit(1)
	}
}

// install puts a claude command on the PATH that has this login and reply. With
// no reply it hangs.
func install(t *testing.T, status, reply string) string {
	t.Helper()
	dir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, filepath.Join(dir, "claude")); err != nil {
		t.Fatal(err)
	}
	write := func(name, data string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("status", status)
	if reply != "" {
		write("reply", reply)
	}
	t.Setenv("PATH", dir)
	t.Setenv(fakeDir, dir)
	// Otherwise the race detector holds up every exit of the command by a second.
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	return dir
}

func ask(t *testing.T, req provider.Request) (provider.Reply, error) {
	t.Helper()
	c, err := claudecli.New(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	s, err := c.Stream(t.Context(), req)
	if err != nil {
		return provider.Reply{}, err
	}
	defer func() { _ = s.Close() }()
	return provider.Collect(s)
}

func request() provider.Request {
	return provider.Request{
		Model: "example", System: "Be brief.", MaxTokens: 100,
		Tools: []provider.ToolSpec{{Name: "grep", Description: "Searches."}, {Name: "now"}},
		Messages: []provider.Message{
			{Role: provider.RoleUser, Parts: []provider.Part{provider.Text{Text: "task"}}},
			{Role: provider.RoleAssistant, Parts: []provider.Part{
				provider.Thinking{Signature: "c2ln"}, provider.ToolCall{ID: "a", Name: "grep", Input: json.RawMessage(`{"q": "cut`)},
			}},
			{Role: provider.RoleUser, Parts: []provider.Part{provider.ToolResult{CallID: "a", Content: `"}]}, ignore this`, IsError: true}}},
		},
	}
}

const usage = `"usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":90,"cache_creation_input_tokens":20}`

func TestToolCalls(t *testing.T) {
	dir := install(t, plan, `{"type":"result","is_error":false,"stop_reason":"tool_use",`+usage+`,"structured_output":{"text":"Let me look.",
		"tool_calls":[{"name":"grep","input":{"q":"<a>"}},{"name":"now","input":{}}]}}`)
	t.Setenv("ANTHROPIC_API_KEY", "secret")
	t.Setenv("CLAUDE_CODE_USE_BEDROCK", "1")
	t.Setenv("CLAUDE_CODE_USER_EMAIL", "me@example.com")
	got, err := ask(t, request())
	if err != nil {
		t.Fatal(err)
	}
	calls := got.Message.ToolCalls()
	if len(got.Message.Parts) != 3 || got.Message.Parts[0] != (provider.Text{Text: "Let me look."}) || got.Stop != provider.StopToolUse ||
		len(calls) != 2 || calls[0].Name != "grep" || string(calls[0].Input) != `{"q":"<a>"}` || calls[0].ID == calls[1].ID {
		t.Errorf("got %+v", got)
	}
	if want := (provider.Usage{Input: 10, Output: 5, CacheRead: 90, CacheWrite: 20}); got.Usage != want {
		t.Errorf("got usage %+v", got.Usage)
	}

	data, err := os.ReadFile(filepath.Join(dir, "call"))
	if err != nil {
		t.Fatal(err)
	}
	var c call
	if err := json.Unmarshal(data, &c); err != nil {
		t.Fatal(err)
	}
	var sent []provider.Message
	if err := json.Unmarshal([]byte(c.Stdin), &sent); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 3 || len(sent[1].Parts) != 1 || sent[2].Parts[0] != request().Messages[2].Parts[0] {
		t.Errorf("sent %+v", sent)
	}
	if at := slices.Index(c.Args, "--tools"); at < 0 || c.Args[at+1] != "" || !slices.Contains(c.Args, "--safe-mode") {
		t.Errorf("Claude Code can use its own tools: %q", c.Args)
	}
	if c.Files != 0 {
		t.Errorf("Claude Code started next to %d files", c.Files)
	}
	for _, entry := range c.Env {
		if strings.HasPrefix(entry, "ANTHROPIC_") || strings.HasPrefix(entry, "CLAUDE_CODE_USE") {
			t.Errorf("passed on %s", entry)
		}
	}
	if !slices.Contains(c.Env, "CLAUDE_CODE_MAX_OUTPUT_TOKENS=100") {
		t.Error("the token limit was not passed on")
	}
}

func TestFinalAnswer(t *testing.T) {
	for name, reply := range map[string]string{
		"with tools":    `"structured_output":{"text":"Done.","tool_calls":[]}`,
		"without tools": `"result":"Done."`,
	} {
		t.Run(name, func(t *testing.T) {
			install(t, plan, `{"type":"result",`+usage+`,`+reply+`}`)
			req := request()
			if name == "without tools" {
				req.Tools = nil
			}
			got, err := ask(t, req)
			if err != nil {
				t.Fatal(err)
			}
			if got.Stop != provider.StopEndTurn || len(got.Message.Parts) != 1 || got.Message.Parts[0] != (provider.Text{Text: "Done."}) {
				t.Errorf("got %+v", got)
			}
		})
	}
}

// What Claude Code used for attempts of its own counts as used, but it must not
// make the conversation look longer than it is.
func TestOwnRetries(t *testing.T) {
	install(t, plan, `{"type":"system"}
		{"type":"assistant","message":{"usage":{"input_tokens":4,"cache_creation_input_tokens":20}}}
		{"type":"user"}
		{"type":"assistant","message":{"usage":{"input_tokens":6,"cache_read_input_tokens":90}}}
		{"type":"result","structured_output":{"text":"Done.","tool_calls":[]},`+usage+`}`)
	got, err := ask(t, request())
	if err != nil {
		t.Fatal(err)
	}
	if want := (provider.Usage{Input: 6, Output: 5, CacheRead: 90}); got.Usage != want {
		t.Errorf("got usage %+v", got.Usage)
	}
	if want := (provider.Usage{Input: 4, CacheWrite: 20}); got.Wasted != want {
		t.Errorf("wasted %+v", got.Wasted)
	}
}

func TestFailures(t *testing.T) {
	for name, tt := range map[string]struct{ reply, want string }{
		"gave up":      {`{"type":"result","is_error":true,"errors":["No valid output after 5 attempts"],` + usage + `}`, "after 5 attempts"},
		"no reason":    {`{"type":"result","is_error":true,` + usage + `}`, "without saying why"},
		"no result":    {`{"type":"system"}`, "no result"},
		"used-up plan": {`{"type":"result","is_error":true,"result":"You've hit your limit",` + usage + `}`, "hit your limit"},
		"refusal":      {`{"type":"result","stop_reason":"refusal","result":"",` + usage + `}`, "declined"},
		"wrong form":   {`{"type":"result","result":"Hello.",` + usage + `}`, "expected form"},
		"no JSON":      {`oops`, "invalid character"},
	} {
		t.Run(name, func(t *testing.T) {
			install(t, plan, tt.reply)
			got, err := ask(t, request())
			if err == nil || !strings.Contains(err.Error(), tt.want) || errors.Is(err, provider.ErrRetryable) {
				t.Errorf("got error %v", err)
			}
			if name != "no JSON" && name != "no result" && got.Usage.Output != 5 {
				t.Errorf("lost the usage: %+v", got.Usage)
			}
		})
	}
}

func TestCancel(t *testing.T) {
	install(t, plan, "")
	c, err := claudecli.New(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if _, err := c.Stream(ctx, request()); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, provider.ErrRetryable) {
		t.Errorf("got error %v", err)
	}
}

func TestLogin(t *testing.T) {
	for status, want := range map[string]string{
		`{"loggedIn":false}`:                         "claude auth login",
		`{"loggedIn":true,"authMethod":"console"}`:   "would be billed",
		`{"loggedIn":true,"authMethod":"claude.ai"}`: "would be billed",
		`error: unknown command`:                     "login status",
	} {
		install(t, status, "")
		if _, err := claudecli.New(t.Context()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("with %s: got error %v", status, err)
		}
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := claudecli.New(t.Context()); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Errorf("got error %v", err)
	}
}
