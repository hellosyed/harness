//go:build live

package conformance_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hellosyed/harness/agent"
	"github.com/hellosyed/harness/agent/core"
	"github.com/hellosyed/harness/provider"
	"github.com/hellosyed/harness/provider/anthropic"
	"github.com/hellosyed/harness/provider/claudecli"
	"github.com/hellosyed/harness/provider/openai"
	"github.com/hellosyed/harness/tool"
)

// TestLive has a real model call a tool and use its result. It costs money
// unless the server is your own, so it needs the build tag "live" and skips
// every provider whose settings are missing.
func TestLive(t *testing.T) {
	env := func(t *testing.T, name string) string {
		t.Helper()
		value := os.Getenv(name)
		if value == "" {
			t.Skipf("%s is not set", name)
		}
		return value
	}
	t.Run("anthropic", func(t *testing.T) {
		testLive(t, anthropic.New(env(t, "ANTHROPIC_API_KEY")), env(t, "ANTHROPIC_MODEL"))
	})
	t.Run("claude-cli", func(t *testing.T) {
		model := env(t, "CLAUDE_CLI_MODEL")
		c, err := claudecli.New(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		testLive(t, c, model)
	})
	t.Run("openai", func(t *testing.T) {
		url := env(t, "OPENAI_BASE_URL")
		testLive(t, openai.New(os.Getenv("OPENAI_API_KEY"), openai.WithBaseURL(url)), env(t, "OPENAI_MODEL"))
	})
}

func testLive(t *testing.T, p provider.Provider, model string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	type input struct {
		City string `json:"city" desc:"city to look up"`
	}
	calls := 0
	weather := tool.New("get_weather", "Gets the current weather in a city.",
		func(_ context.Context, in input) (string, error) {
			calls++
			return "It is 17 degrees in " + in.City + ".", nil
		})
	tools, err := tool.NewRegistry(weather)
	if err != nil {
		t.Fatal(err)
	}
	res, err := agent.Run(ctx, core.Config{Model: model, MaxTurns: 5, MaxTokens: 4000}, p, tools,
		"How many degrees is it in Paris right now? Use the tool.")
	if err != nil {
		t.Fatal(err)
	}
	var answer strings.Builder
	for _, part := range res.Final.Parts {
		if text, ok := part.(provider.Text); ok {
			answer.WriteString(text.Text)
		}
	}
	if calls == 0 || !strings.Contains(answer.String(), "17") {
		t.Errorf("after %d tool calls the answer is %q", calls, answer.String())
	}
	if res.Usage.ContextTokens() == 0 || res.Usage.Output == 0 {
		t.Errorf("usage is %+v", res.Usage)
	}
}
