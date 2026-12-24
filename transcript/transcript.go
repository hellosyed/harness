// Package transcript stores what happened in a run as JSON Lines: one entry per
// line, written as it happens, so that a run that crashes leaves all but its
// last moment behind.
package transcript

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/hellosyed/harness/agent"
	"github.com/hellosyed/harness/agent/core"
	"github.com/hellosyed/harness/provider"
)

// Entry is one line of a transcript. Exactly one of its fields is set.
type Entry struct {
	Turn       *Turn             `json:"turn,omitempty"`
	Message    *provider.Message `json:"message,omitempty"`
	Retry      *Retry            `json:"retry,omitempty"`
	Compaction *Compaction       `json:"compaction,omitempty"`
	Done       *Done             `json:"done,omitempty"`
}

// Turn says that the model was called.
type Turn struct {
	Number int `json:"number"` // counted from 1
}

// Retry says that a model call failed and was repeated.
type Retry struct {
	Attempt int    `json:"attempt"` // the one that failed, counted from 1
	Error   string `json:"error"`
	WaitMS  int64  `json:"wait_ms"`
}

// Compaction says that Summary took the place of the older part of the
// conversation, or that the model gave no usable summary if it is empty.
type Compaction struct {
	Summary string `json:"summary"`
}

// Done says how the run ended.
type Done struct {
	Reason core.DoneReason     `json:"reason"` // empty if the run failed
	Stop   provider.StopReason `json:"stop"`   // of the last reply
	Usage  provider.Usage      `json:"usage"`
	Error  string              `json:"error"`
}

// Writer is an agent.Observer that writes a transcript. Text that is still
// arriving and the progress of tools are left out, since the messages that
// follow have all of it.
type Writer struct {
	w   io.Writer
	err error
}

// NewWriter returns a Writer that writes to w, without buffering.
func NewWriter(w io.Writer) *Writer { return &Writer{w: w} }

// OnEvent implements agent.Observer.
func (w *Writer) OnEvent(ev agent.Event) {
	var e Entry
	switch ev := ev.(type) {
	case agent.TurnStart:
		e.Turn = &Turn{Number: ev.Turn}
	case agent.MessageAdded:
		e.Message = &ev.Message
	case agent.Retry:
		e.Retry = &Retry{Attempt: ev.Attempt, Error: ev.Err.Error(), WaitMS: ev.Wait.Milliseconds()}
	case agent.Compaction:
		e.Compaction = &Compaction{Summary: ev.Summary}
	case agent.Done:
		e.Done = &Done{Reason: ev.Result.Reason, Stop: ev.Result.Stop, Usage: ev.Result.Usage}
		if ev.Err != nil {
			e.Done.Error = ev.Err.Error()
		}
	default:
		return
	}
	// A transcript with a hole in it would pass for a complete one.
	if w.err != nil {
		return
	}
	line, err := json.Marshal(e)
	if err == nil {
		_, err = w.w.Write(append(line, '\n'))
	}
	if err != nil {
		w.err = fmt.Errorf("transcript: %w", err)
	}
}

// Err returns the error that made the Writer stop writing, if any.
func (w *Writer) Err() error { return w.err }

// Read returns the entries of a transcript. If the transcript breaks off or is
// damaged, it returns the entries up to there and an error.
func Read(r io.Reader) ([]Entry, error) {
	var entries []Entry
	// Not a bufio.Scanner: a line can hold several tool results of any size.
	for dec := json.NewDecoder(r); ; {
		var e Entry
		err := dec.Decode(&e)
		if errors.Is(err, io.EOF) {
			return entries, nil
		}
		if err == nil && e.fields() != 1 {
			err = errors.New("not an entry of a known type")
		}
		if err != nil {
			return entries, fmt.Errorf("transcript: entry %d: %w", len(entries)+1, err)
		}
		entries = append(entries, e)
	}
}

func (e Entry) fields() int {
	n := 0
	for _, set := range []bool{e.Turn != nil, e.Message != nil, e.Retry != nil, e.Compaction != nil, e.Done != nil} {
		if set {
			n++
		}
	}
	return n
}

// Messages returns the messages in entries. For the transcript of one run they
// are its agent.Result.Messages.
func Messages(entries []Entry) []provider.Message {
	var msgs []provider.Message
	for _, e := range entries {
		if e.Message != nil {
			msgs = append(msgs, *e.Message)
		}
	}
	return msgs
}
