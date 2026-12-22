// Package builtin holds the tools that ship with harness.
package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/syedshariq-a/harness/tool"
)

// Echo returns its input text. It is the smallest useful tool for trying out
// the loop.
type Echo struct{}

// Spec implements tool.Tool.
func (Echo) Spec() tool.Spec {
	return tool.Spec{
		Name:        "echo",
		Description: "Returns the given text unchanged.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`),
	}
}

// Call implements tool.Tool.
func (Echo) Call(_ context.Context, input json.RawMessage) (tool.Result, error) {
	var in struct {
		Text *string `json:"text"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return tool.Result{}, fmt.Errorf("invalid input: %w", err)
	}
	if in.Text == nil {
		return tool.Result{}, errors.New("invalid input: text is required")
	}
	return tool.Result{Content: *in.Text}, nil
}
