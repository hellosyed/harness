package agent

import (
	"sync"
	"time"

	"github.com/syedshariq-a/harness/provider"
)

// Observer watches a run. Run calls it while the run waits, so OnEvent should
// return quickly. Calls never overlap, even while tools run in parallel.
type Observer interface{ OnEvent(ev Event) }

// ObserverFunc is a function used as an Observer.
type ObserverFunc func(Event)

// OnEvent implements Observer.
func (f ObserverFunc) OnEvent(ev Event) { f(ev) }

// Event is one of TextDelta, Retry, ToolStart, ToolEnd or Compaction.
type Event interface{ isEvent() }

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

// ToolStart reports that a tool call is about to run.
type ToolStart struct{ Call provider.ToolCall }

// ToolEnd reports the outcome of a tool call.
type ToolEnd struct {
	Call   provider.ToolCall
	Result provider.ToolResult
}

// Compaction reports that Summary took the place of the older part of the
// conversation. When Summary is empty the model gave no usable one, and the
// conversation stayed as it was. Clearing old tool results is not reported.
type Compaction struct{ Summary string }

func (TextDelta) isEvent()  {}
func (Retry) isEvent()      {}
func (ToolStart) isEvent()  {}
func (ToolEnd) isEvent()    {}
func (Compaction) isEvent() {}

// serialObserver keeps calls to an observer from overlapping.
type serialObserver struct {
	mu       sync.Mutex
	observer Observer
}

func (s *serialObserver) OnEvent(ev Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observer.OnEvent(ev)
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
