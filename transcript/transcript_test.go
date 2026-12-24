package transcript_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hellosyed/harness/agent"
	"github.com/hellosyed/harness/agent/core"
	"github.com/hellosyed/harness/provider"
	"github.com/hellosyed/harness/provider/fake"
	"github.com/hellosyed/harness/retry"
	"github.com/hellosyed/harness/tool"
	"github.com/hellosyed/harness/transcript"
)

func big(name string) tool.Tool {
	return tool.New(name, "", func(context.Context, struct{}) (string, error) {
		return strings.Repeat("<é>\n", 5000), nil
	}, tool.WithConcurrency(tool.Safe))
}

func TestTranscriptRoundTrip(t *testing.T) {
	call := func(id, name, input string) provider.ToolCall {
		return provider.ToolCall{ID: id, Name: name, Input: json.RawMessage(input)}
	}
	first := fake.Call(
		call("1", "big", `{ }`), call("2", "big", `{}`), call("3", "big", `{}`), call("4", "big", `{}`), // over 64 KB
		call("5", "nope", `{"cut": "o`),
	)
	first.Parts = append([]provider.Part{
		provider.Thinking{Signature: "c2ln+/=="}, provider.Thinking{Redacted: "ZW5j"}, provider.Text{Text: "a <b> & \u2028 \"c\"\n"},
	}, first.Parts...)
	first.Usage = provider.Usage{Input: 10, Output: 1}
	second := fake.Call(call("6", "big", `{}`))
	second.Usage = provider.Usage{Input: 3, CacheRead: 50_000, CacheWrite: 1}
	busy := fake.Turn{Err: provider.ErrIncompleteStream}
	model := fake.New(first, second, fake.Say("the gist"), busy, fake.Say("done"))

	tools, err := tool.NewRegistry(big("big"))
	if err != nil {
		t.Fatal(err)
	}
	var file bytes.Buffer
	w := transcript.NewWriter(&file)
	res, err := agent.Run(t.Context(), core.Config{CompactAt: 1000, KeepTurns: 1}, model, tools, "go",
		agent.WithObserver(w), agent.WithRetry(retry.Policy{Base: time.Nanosecond}))
	if err != nil || w.Err() != nil {
		t.Fatal(err, w.Err())
	}
	written := file.String()

	entries, err := transcript.Read(&file)
	if err != nil {
		t.Fatal(err)
	}
	if got := transcript.Messages(entries); !reflect.DeepEqual(got, res.Messages) {
		t.Errorf("read back %+v\nwant %+v", got, res.Messages)
	}
	kinds := make([]string, 0, len(entries))
	for i, line := range strings.Split(strings.TrimSuffix(written, "\n"), "\n") {
		var fields map[string]any
		if err := json.Unmarshal([]byte(line), &fields); err != nil {
			t.Fatalf("line %d: %v", i+1, err)
		}
		for kind := range fields {
			kinds = append(kinds, kind)
		}
		again, err := json.Marshal(entries[i])
		if err != nil || string(again) != line {
			t.Errorf("line %d encodes differently the second time (%v)", i+1, err)
		}
	}
	if got, want := strings.Join(kinds, " "),
		"message turn message message turn message message compaction turn retry message done"; got != want {
		t.Fatalf("wrote %s\nwant  %s", got, want)
	}
	if got := entries[7].Compaction.Summary; got != "the gist" {
		t.Errorf("summary is %q", got)
	}
	if got := *entries[9].Retry; got.Attempt != 1 || got.Error != provider.ErrIncompleteStream.Error() {
		t.Errorf("retry is %+v", got)
	}
	want := transcript.Done{Reason: core.Completed, Stop: provider.StopEndTurn, Usage: res.Usage}
	if got := *entries[11].Done; got != want {
		t.Errorf("done is %+v, want %+v", got, want)
	}
}

func TestFailedRun(t *testing.T) {
	var file bytes.Buffer
	_, err := agent.Run(t.Context(), core.Config{}, fake.New(), nil, "go", agent.WithObserver(transcript.NewWriter(&file)))
	if err == nil {
		t.Fatal("the run did not fail")
	}
	entries, readErr := transcript.Read(&file)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if last := entries[len(entries)-1].Done; last == nil || last.Error != err.Error() || last.Reason != "" {
		t.Errorf("ends with %+v", last)
	}
}

func TestReadDamaged(t *testing.T) {
	const good = `{"turn":{"number":1}}` + "\n"
	for name, tail := range map[string]string{
		"cut off":       `{"message":{"role":"us`,
		"no fields":     `{}`,
		"unknown entry": `{"image":{}}`,
		"two at once":   `{"turn":{"number":2},"compaction":{"summary":""}}`,
		"bad message":   `{"message":{"role":"user","parts":[{}]}}`,
	} {
		entries, err := transcript.Read(strings.NewReader(good + tail))
		if err == nil || len(entries) != 1 || entries[0].Turn.Number != 1 {
			t.Errorf("%s: got %d entries and error %v", name, len(entries), err)
		}
	}
	if entries, err := transcript.Read(strings.NewReader("")); err != nil || entries != nil {
		t.Errorf("nothing: got %v, %v", entries, err)
	}
}

type fullDisk struct{ room int }

func (d *fullDisk) Write(p []byte) (int, error) {
	if d.room == 0 {
		d.room = 9 // it has room again, but by then a line is missing
		return 0, io.ErrShortWrite
	}
	d.room--
	return len(p), nil
}

func TestWriterStopsAtTheFirstError(t *testing.T) {
	disk := &fullDisk{room: 1}
	w := transcript.NewWriter(disk)
	for range 3 {
		w.OnEvent(agent.TurnStart{Turn: 1})
	}
	if !errors.Is(w.Err(), io.ErrShortWrite) || disk.room != 9 {
		t.Errorf("got error %v, and room for %d more", w.Err(), disk.room)
	}
}
