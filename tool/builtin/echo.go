// Package builtin holds the tools that ship with harness.
package builtin

import (
	"context"

	"github.com/syedshariq-a/harness/tool"
)

type echoInput struct {
	Text string `json:"text"`
}

// Echo returns its input text. It is the smallest useful tool for trying out
// the loop.
func Echo() tool.Tool {
	return tool.New("echo", "Returns the given text unchanged.",
		func(_ context.Context, in echoInput) (string, error) { return in.Text, nil },
		tool.WithConcurrency(tool.Safe))
}
