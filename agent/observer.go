package agent

import (
	"sync"
	"time"

	"github.com/hellosyed/harness/provider"
)

// Observer watches a run. Run calls it while the run waits, so OnEvent should
// return quickly. Calls never overlap, even while tools run in parallel.
type Observer interface{ OnEvent(ev Event) }

// ObserverFunc is a function used as an Observer.
type ObserverFunc func(Event)

// OnEvent implements Observer.
func (f ObserverFunc) OnEvent(ev Event) { f(ev) }

// Event is one of TurnStart, TextDelta, Retry, MessageAdded, ToolStart, ToolEnd,
// Compaction or Done.
type Event interface{ isEvent() }

// TurnStart reports that the model is about to be called. Turns are counted from
// 1, and a summary is not a turn.
type TurnStart struct{ Turn int }

// TextDelta is a piece of the model's text, sent as it arrives. If the reply
// fails later on, its text is not part of the transcript.
type TextDelta struct{ Text string }

// Retry reports that a model call failed and will be repeated after a wait. The
// reply starts over, so text received since the call began no longer counts.
type Retry struct {
	Attempt int // the one that failed, counted from 1
	Err     error
	Wait    time.Duration
}

// MessageAdded reports a message that is now part of the transcript, starting
// with the prompt. Together these messages are Result.Messages.
type MessageAdded struct{ Message provider.Message }

// ToolStart reports that a tool call is about to run. Calls that run together
// are all reported, in order, before the first of them starts.
type ToolStart struct{ Call provider.ToolCall }

// ToolEnd reports the outcome of a tool call.
type ToolEnd struct {
	Call   provider.ToolCall
	Result provider.ToolResult
}

// Compaction reports that Summary took the place of the older part of the
// conversation. When Summary is empty the model gave no usable one, and no
// messages were replaced. Clearing old tool results is not reported.
type Compaction struct{ Summary string }

// Done is the last event of every run. It has what Run is about to return.
type Done struct {
	Result *Result
	Err    error
}

func (TurnStart) isEvent()    {}
func (TextDelta) isEvent()    {}
func (Retry) isEvent()        {}
func (MessageAdded) isEvent() {}
func (ToolStart) isEvent()    {}
func (ToolEnd) isEvent()      {}
func (Compaction) isEvent()   {}
func (Done) isEvent()         {}

// serialObserver passes events on to all observers, one event at a time.
type serialObserver struct {
	mu        sync.Mutex
	observers []Observer
}

func (s *serialObserver) OnEvent(ev Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, obs := range s.observers {
		obs.OnEvent(ev)
	}
}

// observedStream reports text to an observer on its way through.
type observedStream struct {
	provider.Stream
	observer Observer
}

func (s observedStream) Next() (provider.Event, error) {
	ev, err := s.Stream.Next()
	if text, ok := ev.(provider.TextDelta); ok && err == nil {
		s.observer.OnEvent(TextDelta(text))
	}
	return ev, err
}
