package provider

import (
	"encoding/json"
	"errors"
)

// Role is the author of a message.
type Role string

// The roles a message can have. Tool results travel in user messages.
const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// Message is one entry of the transcript.
type Message struct {
	Role  Role   `json:"role"`
	Parts []Part `json:"parts"`
}

// Part is one of Text, Thinking, ToolCall or ToolResult.
type Part interface{ isPart() }

// Text is plain text from the user or the model.
type Text struct {
	Text string `json:"text"`
}

// Thinking is reasoning that the model wants to see again in later requests. It
// is only good for the provider it came from, which checks the signature, so it
// has to go back unchanged. Text is often empty. When the provider keeps the
// reasoning to itself altogether, Redacted has it in encrypted form and the
// other fields are empty.
type Thinking struct {
	Text      string `json:"text"`
	Signature string `json:"signature"`
	Redacted  string `json:"redacted"`
}

// ToolCall is the model's request to run a tool. Input is what the model
// wrote, which is not always valid JSON.
type ToolCall struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// ToolResult answers the ToolCall whose ID is CallID.
type ToolResult struct {
	CallID  string `json:"call_id"`
	Content string `json:"content"`
	IsError bool   `json:"is_error"`
}

func (Text) isPart()       {}
func (Thinking) isPart()   {}
func (ToolCall) isPart()   {}
func (ToolResult) isPart() {}

// ToolCalls returns the tool calls in m, in order.
func (m Message) ToolCalls() []ToolCall {
	var calls []ToolCall
	for _, p := range m.Parts {
		if c, ok := p.(ToolCall); ok {
			calls = append(calls, c)
		}
	}
	return calls
}

// ToolSpec describes a tool to the model.
type ToolSpec struct {
	Name        string
	Description string
	InputSchema json.RawMessage
}

// Raw JSON is stored as a JSON string, not inlined. Inlining would fail on the
// malformed input a model can produce, and would rewrite whitespace and escapes
// in input that is well formed.

type toolCallJSON struct {
	ID    string  `json:"id"`
	Name  string  `json:"name"`
	Input *string `json:"input"`
}

// MarshalJSON implements json.Marshaler.
func (c ToolCall) MarshalJSON() ([]byte, error) {
	return json.Marshal(toolCallJSON{ID: c.ID, Name: c.Name, Input: rawToString(c.Input)})
}

// UnmarshalJSON implements json.Unmarshaler.
func (c *ToolCall) UnmarshalJSON(data []byte) error {
	var w toolCallJSON
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*c = ToolCall{ID: w.ID, Name: w.Name, Input: stringToRaw(w.Input)}
	return nil
}

type toolSpecJSON struct {
	Name        string  `json:"name"`
	Description string  `json:"description"`
	InputSchema *string `json:"input_schema"`
}

// MarshalJSON implements json.Marshaler.
func (s ToolSpec) MarshalJSON() ([]byte, error) {
	return json.Marshal(toolSpecJSON{Name: s.Name, Description: s.Description, InputSchema: rawToString(s.InputSchema)})
}

// UnmarshalJSON implements json.Unmarshaler.
func (s *ToolSpec) UnmarshalJSON(data []byte) error {
	var w toolSpecJSON
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*s = ToolSpec{Name: w.Name, Description: w.Description, InputSchema: stringToRaw(w.InputSchema)}
	return nil
}

func rawToString(raw json.RawMessage) *string {
	if raw == nil {
		return nil
	}
	s := string(raw)
	return &s
}

func stringToRaw(s *string) json.RawMessage {
	if s == nil {
		return nil
	}
	return json.RawMessage(*s)
}

// partJSON wraps each part with exactly one field set, which names its type.
type partJSON struct {
	Text       *Text       `json:"text,omitempty"`
	Thinking   *Thinking   `json:"thinking,omitempty"`
	ToolCall   *ToolCall   `json:"tool_call,omitempty"`
	ToolResult *ToolResult `json:"tool_result,omitempty"`
}

type messageJSON struct {
	Role  Role       `json:"role"`
	Parts []partJSON `json:"parts"`
}

// MarshalJSON implements json.Marshaler.
func (m Message) MarshalJSON() ([]byte, error) {
	w := messageJSON{Role: m.Role}
	if m.Parts != nil {
		w.Parts = make([]partJSON, len(m.Parts))
	}
	for i, p := range m.Parts {
		switch p := p.(type) {
		case Text:
			w.Parts[i].Text = &p
		case Thinking:
			w.Parts[i].Thinking = &p
		case ToolCall:
			w.Parts[i].ToolCall = &p
		case ToolResult:
			w.Parts[i].ToolResult = &p
		default:
			return nil, errors.New("provider: message part must be a Text, Thinking, ToolCall or ToolResult value")
		}
	}
	return json.Marshal(w)
}

// UnmarshalJSON implements json.Unmarshaler.
func (m *Message) UnmarshalJSON(data []byte) error {
	var w messageJSON
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	out := Message{Role: w.Role}
	if w.Parts != nil {
		out.Parts = make([]Part, len(w.Parts))
	}
	for i, p := range w.Parts {
		types := 0
		if p.Text != nil {
			out.Parts[i] = *p.Text
			types++
		}
		if p.Thinking != nil {
			out.Parts[i] = *p.Thinking
			types++
		}
		if p.ToolCall != nil {
			out.Parts[i] = *p.ToolCall
			types++
		}
		if p.ToolResult != nil {
			out.Parts[i] = *p.ToolResult
			types++
		}
		if types != 1 {
			return errors.New("provider: message part must have exactly one known type")
		}
	}
	*m = out
	return nil
}
