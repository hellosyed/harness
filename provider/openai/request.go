package openai

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/hellosyed/harness/internal/wire"
	"github.com/hellosyed/harness/provider"
)

type apiRequest struct {
	Model         string        `json:"model"`
	Messages      []apiMessage  `json:"messages"`
	Tools         []apiTool     `json:"tools,omitempty"`
	MaxTokens     int           `json:"max_completion_tokens,omitempty"`
	Stream        bool          `json:"stream"`
	StreamOptions streamOptions `json:"stream_options"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type apiMessage struct {
	Role       string    `json:"role"`
	Content    *string   `json:"content,omitempty"` // a tool result needs one, even if it is empty
	ToolCalls  []apiCall `json:"tool_calls,omitempty"`
	ToolCallID string    `json:"tool_call_id,omitempty"`
}

type apiCall struct {
	ID       string      `json:"id"`
	Type     string      `json:"type"`
	Function apiFunction `json:"function"`
}

type apiFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type apiTool struct {
	Type     string  `json:"type"`
	Function apiSpec `json:"function"`
}

type apiSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

func newRequest(req provider.Request) (apiRequest, error) {
	out := apiRequest{
		Model:         req.Model,
		MaxTokens:     max(0, req.MaxTokens),
		Stream:        true,
		StreamOptions: streamOptions{IncludeUsage: true},
	}
	if req.System != "" {
		out.Messages = append(out.Messages, apiMessage{Role: "system", Content: &req.System})
	}
	for _, m := range req.Messages {
		msgs, err := messages(m)
		if err != nil {
			return apiRequest{}, err
		}
		out.Messages = append(out.Messages, msgs...)
	}
	for _, t := range req.Tools {
		out.Tools = append(out.Tools, apiTool{Type: "function", Function: apiSpec{
			Name: t.Name, Description: t.Description, Parameters: wire.Schema(t),
		}})
	}
	return out, nil
}

// messages splits m up: each tool result is a message of its own, and what is
// left follows as one message.
func messages(m provider.Message) ([]apiMessage, error) {
	var out []apiMessage
	var texts []string
	rest := apiMessage{Role: string(m.Role)}
	for _, p := range m.Parts {
		switch p := p.(type) {
		case provider.Text:
			if strings.TrimSpace(p.Text) != "" {
				texts = append(texts, p.Text)
			}
		case provider.Thinking: // the API has no place for it
		case provider.ToolCall:
			rest.ToolCalls = append(rest.ToolCalls, apiCall{ID: p.ID, Type: "function", Function: apiFunction{
				Name: p.Name, Arguments: string(wire.InputObject(p.Input)),
			}})
		case provider.ToolResult:
			content := p.Content
			if p.IsError {
				content = "Error: " + content // the API has no field for it
			}
			out = append(out, apiMessage{Role: "tool", ToolCallID: p.CallID, Content: &content})
		default:
			return nil, fmt.Errorf("openai: cannot send a %T", p)
		}
	}
	if len(texts) > 0 {
		// The API also takes a list of texts, but not every server does.
		text := strings.Join(texts, "\n\n")
		rest.Content = &text
	}
	if rest.Content != nil || len(rest.ToolCalls) > 0 {
		out = append(out, rest)
	}
	return out, nil
}
