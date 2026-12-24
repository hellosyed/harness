package anthropic

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/hellosyed/harness/internal/wire"
	"github.com/hellosyed/harness/provider"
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

// thinkingBlock always has its text, because the API wants the field even when
// it is empty.
type thinkingBlock struct {
	Type      string `json:"type"`
	Thinking  string `json:"thinking"`
	Signature string `json:"signature"`
}

type redactedBlock struct {
	Type string `json:"type"`
	Data string `json:"data"`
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
		out.Tools = append(out.Tools, apiTool{Name: t.Name, Description: t.Description, InputSchema: wire.Schema(t)})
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
			case provider.Thinking:
				// Thinking without a signature did not come from this API.
				if p.Redacted != "" {
					msg.Content = append(msg.Content, redactedBlock{Type: "redacted_thinking", Data: p.Redacted})
				} else if p.Signature != "" {
					msg.Content = append(msg.Content, thinkingBlock{Type: "thinking", Thinking: p.Text, Signature: p.Signature})
				}
			case provider.ToolCall:
				msg.Content = append(msg.Content, toolUseBlock{Type: "tool_use", ID: p.ID, Name: p.Name, Input: wire.InputObject(p.Input)})
			case provider.ToolResult:
				msg.Content = append(msg.Content, toolResultBlock{Type: "tool_result", ToolUseID: p.CallID, Content: p.Content, IsError: p.IsError})
			default:
				return apiRequest{}, fmt.Errorf("anthropic: cannot send a %T", p)
			}
		}
		// The API refuses messages without content.
		if len(msg.Content) > 0 {
			out.Messages = append(out.Messages, msg)
		}
	}
	return out, nil
}
