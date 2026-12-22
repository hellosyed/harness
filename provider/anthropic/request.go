package anthropic

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/syedshariq-a/harness/provider"
)

type apiRequest struct {
	Model     string       `json:"model"`
	MaxTokens int          `json:"max_tokens"`
	System    string       `json:"system,omitempty"`
	Messages  []apiMessage `json:"messages"`
	Tools     []apiTool    `json:"tools,omitempty"`
	Stream    bool         `json:"stream"`
}

type apiMessage struct {
	Role    provider.Role `json:"role"`
	Content []any         `json:"content"`
}

type apiTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type textBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolUseBlock struct {
	Type  string          `json:"type"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type toolResultBlock struct {
	Type      string `json:"type"`
	ToolUseID string `json:"tool_use_id"`
	Content   string `json:"content"`
	IsError   bool   `json:"is_error,omitempty"`
}

func newRequest(req provider.Request) (apiRequest, error) {
	out := apiRequest{
		Model:     req.Model,
		MaxTokens: req.MaxTokens,
		System:    req.System,
		Stream:    true,
	}
	if out.MaxTokens <= 0 {
		out.MaxTokens = DefaultMaxTokens
	}
	for _, t := range req.Tools {
		schema := t.InputSchema
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		out.Tools = append(out.Tools, apiTool{Name: t.Name, Description: t.Description, InputSchema: schema})
	}
	for _, m := range req.Messages {
		msg := apiMessage{Role: m.Role}
		for _, p := range m.Parts {
			switch p := p.(type) {
			case provider.Text:
				// The API can refuse text without content, which models do write
				// ahead of a tool call.
				if strings.TrimSpace(p.Text) != "" {
					msg.Content = append(msg.Content, textBlock{Type: "text", Text: p.Text})
				}
			case provider.ToolCall:
				msg.Content = append(msg.Content, toolUseBlock{Type: "tool_use", ID: p.ID, Name: p.Name, Input: inputObject(p.Input)})
			case provider.ToolResult:
				msg.Content = append(msg.Content, toolResultBlock{Type: "tool_result", ToolUseID: p.CallID, Content: p.Content, IsError: p.IsError})
			default:
				return apiRequest{}, fmt.Errorf("anthropic: cannot send a %T", p)
			}
		}
		// A reply that was only thinking has nothing left to send.
		if len(msg.Content) > 0 {
			out.Messages = append(out.Messages, msg)
		}
	}
	return out, nil
}

// inputObject returns input if it is a JSON object, which is all the API takes.
// Otherwise it wraps the text the model wrote, so that the model can see its
// mistake.
func inputObject(input json.RawMessage) json.RawMessage {
	if json.Valid(input) && bytes.HasPrefix(bytes.TrimLeft(input, " \t\r\n"), []byte("{")) {
		return input
	}
	wrapped, err := json.Marshal(map[string]string{"invalid_input": string(input)})
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return wrapped
}
