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
}

// ErrIncompleteStream reports a stream that ended before the reply did.
var ErrIncompleteStream = errors.New("provider: stream ended before the reply was complete")

// Collect reads s to its end and assembles the reply. On error it returns no
// part of the reply, so that a failed attempt cannot leak into a transcript.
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
				return Reply{}, ErrIncompleteStream
			}
			reply.Message.Parts = parts
			return reply, nil
		}
		if err != nil {
			return Reply{}, err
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
		case ToolCallStart:
			if _, ok := open[ev.Index]; ok {
				return Reply{}, errors.New("provider: tool call started twice")
			}
			open[ev.Index] = len(parts)
			parts = append(parts, ToolCall{ID: ev.ID, Name: ev.Name})
		case ToolArgsDelta:
			at, ok := open[ev.Index]
			if !ok {
				return Reply{}, errors.New("provider: tool input outside a tool call")
			}
			call := parts[at].(ToolCall)
			call.Input = append(call.Input, ev.JSON...)
			parts[at] = call
		case ToolCallEnd:
			at, ok := open[ev.Index]
			if !ok {
				return Reply{}, errors.New("provider: tool call ended without a start")
			}
			// A tool without parameters may be called with no input at all.
			if call := parts[at].(ToolCall); len(call.Input) == 0 {
				call.Input = json.RawMessage("{}")
				parts[at] = call
			}
			delete(open, ev.Index)
		case Usage:
			reply.Usage = ev
		case Stop:
			reply.Stop = ev.Reason
		default:
			return Reply{}, errors.New("provider: unknown event type")
		}
	}
}
