package provider

import (
	"encoding/json"
	"errors"
	"io"
)

// Reply is a complete model reply, assembled from a stream.
type Reply struct {
	Message Message    `json:"message"`
	Usage   Usage      `json:"usage"`
	Stop    StopReason `json:"stop"`
	// Wasted is what the provider's own failed attempts used, on top of Usage.
	Wasted Usage `json:"wasted,omitzero"`
}

// Collect reads s to its end and assembles the reply. On error the
// message is empty, so that a failed attempt cannot leak into a transcript, but
// Usage and Wasted still say what the attempt had used by then.
// It does not close s.
func Collect(s Stream) (Reply, error) {
	var (
		reply = Reply{Message: Message{Role: RoleAssistant}}
		parts []Part
		open  = map[int]int{} // stream index of an open call to its place in parts
	)
	for {
		ev, err := s.Next()
		if errors.Is(err, io.EOF) {
			if reply.Stop == "" || len(open) > 0 {
				return Reply{Usage: reply.Usage, Wasted: reply.Wasted}, ErrIncompleteStream
			}
			reply.Message.Parts = parts
			return reply, nil
		}
		if err != nil {
			return Reply{Usage: reply.Usage, Wasted: reply.Wasted}, err
		}

		switch ev := ev.(type) {
		case TextDelta:
			if n := len(parts); n > 0 {
				if t, ok := parts[n-1].(Text); ok {
					parts[n-1] = Text{Text: t.Text + ev.Text}
					continue
				}
			}
			parts = append(parts, Text(ev))
		case Thinking:
			parts = append(parts, ev)
		case ToolCallStart:
			if _, ok := open[ev.Index]; ok {
				return Reply{Usage: reply.Usage, Wasted: reply.Wasted}, errors.New("provider: tool call started twice")
			}
			open[ev.Index] = len(parts)
			parts = append(parts, ToolCall{ID: ev.ID, Name: ev.Name})
		case ToolArgsDelta:
			at, ok := open[ev.Index]
			if !ok {
				return Reply{Usage: reply.Usage, Wasted: reply.Wasted}, errors.New("provider: tool input outside a tool call")
			}
			call := parts[at].(ToolCall)
			call.Input = append(call.Input, ev.JSON...)
			parts[at] = call
		case ToolCallEnd:
			at, ok := open[ev.Index]
			if !ok {
				return Reply{Usage: reply.Usage, Wasted: reply.Wasted}, errors.New("provider: tool call ended without a start")
			}
			// A tool without parameters may be called with no input at all.
			if call := parts[at].(ToolCall); len(call.Input) == 0 {
				call.Input = json.RawMessage("{}")
				parts[at] = call
			}
			delete(open, ev.Index)
		case Usage:
			reply.Usage = ev
		case Wasted:
			reply.Wasted = ev.Usage
		case Stop:
			reply.Stop = ev.Reason
		default:
			return Reply{Usage: reply.Usage, Wasted: reply.Wasted}, errors.New("provider: unknown event type")
		}
	}
}
