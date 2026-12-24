package provider

// Event is one of TextDelta, Thinking, ToolCallStart, ToolArgsDelta, ToolCallEnd, Usage,
// Wasted or Stop.
type Event interface{ isEvent() }

// TextDelta carries the next piece of the model's text.
type TextDelta struct {
	Text string `json:"text"`
}

// ToolCallStart opens a tool call. Index identifies the call within the stream.
type ToolCallStart struct {
	Index int    `json:"index"`
	ID    string `json:"id"`
	Name  string `json:"name"`
}

// ToolArgsDelta carries the next fragment of a tool call's input. A fragment
// is not valid JSON on its own.
type ToolArgsDelta struct {
	Index int    `json:"index"`
	JSON  string `json:"json"`
}

// ToolCallEnd closes a tool call, whose input is now complete.
type ToolCallEnd struct {
	Index int `json:"index"`
}

// Wasted holds the tokens of attempts that the provider threw away and made
// again by itself. They cost as much as others, but the conversation did not
// grow by them, so they are not part of Usage.
type Wasted struct {
	Usage Usage `json:"usage"`
}

// Stop says why the model stopped. A reply without one is incomplete.
type Stop struct {
	Reason StopReason `json:"reason"`
}

func (TextDelta) isEvent()     {}
func (ToolCallStart) isEvent() {}
func (ToolArgsDelta) isEvent() {}
func (ToolCallEnd) isEvent()   {}
func (Wasted) isEvent()        {}
func (Stop) isEvent()          {}

// As an event, Thinking is a complete block. It is not sent piece by piece,
// because it is of no use before its signature has arrived.
func (Thinking) isEvent() {}

// As an event, Usage is the running total for the call so far, so each one
// replaces the last.
func (Usage) isEvent() {}
