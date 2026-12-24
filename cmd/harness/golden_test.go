package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hellosyed/harness/provider"
	"github.com/hellosyed/harness/provider/fake"
	"github.com/hellosyed/harness/transcript"
)

var update = flag.Bool("update", false, "write the golden files instead of comparing with them")

// uploadScript answers a question about testdata/shop. With a summary, the model
// is asked for one before the last turn.
func uploadScript(summary ...fake.Turn) *fake.Provider {
	turn := func(input int64, text string, calls ...provider.ToolCall) fake.Turn {
		t := fake.Call(calls...)
		t.Parts = append([]provider.Part{provider.Thinking{Signature: "ZXhhbXBsZQ=="}, provider.Text{Text: text}}, t.Parts...)
		t.Usage = provider.Usage{Input: input, Output: 40}
		return t
	}
	call := func(id, name, input string) provider.ToolCall {
		return provider.ToolCall{ID: id, Name: name, Input: json.RawMessage(input)}
	}
	turns := []fake.Turn{
		turn(900, "I'll check what the docs say and where the code sets the limit.",
			call("1", "read_file", `{"path":"README.md"}`), call("2", "grep", `{"pattern":"MaxUpload"}`)),
		turn(1300, "The two disagree, so I'll look at the code itself.",
			call("3", "read_file", `{"path":"server/limits.go"}`), call("4", "read_file", `{"path":"server/uploads.go"}`)),
		turn(1600, "That file is called upload.go.", call("5", "read_file", `{"path":"server/upload.go"}`)),
	}
	turns = append(turns, summary...)
	return fake.New(append(turns, turn(1900,
		"The real limit is 8 MB: server/limits.go sets MaxUpload to 8 << 20, and server/upload.go enforces it.\n\n"+
			"README.md says 5 MB, which is out of date."))...)
}

// TestGoldenCLI compares everything that a run prints, and its transcript, with
// the files in testdata/golden. To accept a change, run it with -update and look
// at the diff.
func TestGoldenCLI(t *testing.T) {
	gist := fake.Say("README.md gives 5 MB as the upload limit, server/limits.go has MaxUpload = 8 << 20.")
	gist.Usage = provider.Usage{Input: 700, Output: 30}
	for name, tc := range map[string]struct {
		args  []string
		model *fake.Provider
	}{
		"answer":     {nil, uploadScript()},
		"compaction": {[]string{"-compact-at", "1500", "-keep-turns", "1"}, uploadScript(gist)},
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "transcript.jsonl")
			args := append([]string{"-root", "testdata/shop", "-transcript", file}, tc.args...)
			var terminal bytes.Buffer // shows both kinds of output, in order
			code := run(t.Context(), append(args, "How large can an upload be?"), &terminal, &terminal,
				func(string, string) (provider.Provider, error) { return tc.model, nil })
			if code != 0 {
				t.Errorf("exit code %d", code)
			}
			written, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			golden(t, name+".txt", terminal.Bytes())
			golden(t, name+".jsonl", written)
		})
	}
}

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	file := filepath.Join("testdata", "golden", name)
	if *update {
		if err := os.WriteFile(file, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s has changed; if that is right, run the test with -update.\ngot:\n%s\nwant:\n%s", file, got, want)
	}
}

func TestLogFiles(t *testing.T) {
	dir := t.TempDir()
	logs := func(name string) []string {
		return []string{"-root", "testdata/shop", "-transcript", filepath.Join(dir, name+".jsonl"), "-trace", filepath.Join(dir, name+".json"), "x"}
	}
	start := func(args []string, model *fake.Provider) (code int, stderr string) {
		var out, errs bytes.Buffer
		code = run(t.Context(), args, &out, &errs, func(string, string) (provider.Provider, error) { return model, nil })
		return code, errs.String()
	}

	// A run that fails is the one whose logs are needed most.
	if code, stderr := start(logs("failed"), fake.New(fake.Call(provider.ToolCall{ID: "1", Name: "list_dir", Input: json.RawMessage(`{}`)}))); code != 1 {
		t.Errorf("exit code %d: %s", code, stderr)
	}
	f, err := os.Open(filepath.Join(dir, "failed.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	entries, err := transcript.Read(f)
	if err != nil {
		t.Fatal(err)
	}
	if last := entries[len(entries)-1].Done; last == nil || !strings.Contains(last.Error, fake.ErrScriptExhausted.Error()) {
		t.Errorf("the transcript ends with %+v", entries[len(entries)-1])
	}
	spans, err := os.ReadFile(filepath.Join(dir, "failed.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"invoke_agent"`, `"turn"`, `"chat claude-opus-5-6"`, `"execute_tool list_dir"`} {
		if !bytes.Contains(spans, []byte(`"Name":`+want)) {
			t.Errorf("no span is called %s", want)
		}
	}
	for _, name := range []string{"failed.jsonl", "failed.json"} {
		if info, err := os.Stat(filepath.Join(dir, name)); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v, %v", name, info.Mode(), err)
		}
	}

	// Nothing is overwritten, and the model is not called for nothing.
	model := fake.New(fake.Say("hi"))
	if code, stderr := start(logs("failed"), model); code != 1 || !strings.Contains(stderr, "exists") || len(model.Requests()) > 0 {
		t.Errorf("exit code %d after %d model calls: %s", code, len(model.Requests()), stderr)
	}
}

// A mistake in one name must not leave the other file behind, where it would
// stop the next try.
func TestFailedStartLeavesNoFiles(t *testing.T) {
	dir := t.TempDir()
	first, taken := filepath.Join(dir, "run.jsonl"), filepath.Join(dir, "spans.json")
	if err := os.WriteFile(taken, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code := run(t.Context(), []string{"-root", "testdata/shop", "-transcript", first, "-trace", taken, "x"}, &out, &out,
		func(string, string) (provider.Provider, error) { return fake.New(fake.Say("hi")), nil })
	if code != 1 || !strings.Contains(out.String(), "exists") {
		t.Errorf("exit code %d: %s", code, out.String())
	}
	if _, err := os.Stat(first); !os.IsNotExist(err) {
		t.Errorf("the transcript is still there (%v)", err)
	}
	if data, err := os.ReadFile(taken); err != nil || string(data) != "keep" {
		t.Errorf("the file that was there has %q, %v", data, err)
	}
}

type fullDisk struct{}

func (fullDisk) Write([]byte) (int, error) { return 0, os.ErrClosed }

func TestFirstError(t *testing.T) {
	w := &firstError{w: fullDisk{}}
	_, _ = w.Write([]byte("x"))
	if w.err == nil || !strings.HasPrefix(w.err.Error(), "trace: ") {
		t.Errorf("got error %v", w.err)
	}
}
