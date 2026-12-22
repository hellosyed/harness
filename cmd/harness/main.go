// Command harness answers questions about the files in a directory. It can read
// them but not change them. The answer goes to standard output as it arrives;
// tool calls and warnings go to standard error.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/syedshariq-a/harness/agent"
	"github.com/syedshariq-a/harness/agent/core"
	"github.com/syedshariq-a/harness/provider"
	"github.com/syedshariq-a/harness/provider/anthropic"
	"github.com/syedshariq-a/harness/tool"
	"github.com/syedshariq-a/harness/tool/builtin"
)

const defaultSystem = "You answer questions about the files in a directory, which your tools can read but not change. " +
	"Look things up instead of guessing, and name the files your answer is based on."

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr, os.Getenv)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	flags := flag.NewFlagSet("harness", flag.ContinueOnError)
	flags.SetOutput(stderr)
	model := flags.String("model", "claude-opus-5-6", "model to use")
	system := flags.String("system", defaultSystem, "system prompt")
	dir := flags.String("root", ".", "directory the agent can read; what it reads is sent to the model")
	maxTurns := flags.Int("max-turns", 20, "most model calls to make, 0 for no limit")
	maxTokens := flags.Int("max-tokens", 0, "most tokens per reply, thinking included, 0 for the default")
	flags.Usage = func() {
		fmt.Fprintln(stderr, "Usage: harness [flags] prompt")
		fmt.Fprintln(stderr, "\nNeeds an API key in ANTHROPIC_API_KEY. ANTHROPIC_BASE_URL selects another server.\n\nFlags:")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	prompt := strings.Join(flags.Args(), " ")
	if prompt == "" {
		flags.Usage()
		return 2
	}
	key := getenv("ANTHROPIC_API_KEY")
	if key == "" {
		fmt.Fprintln(stderr, "harness: ANTHROPIC_API_KEY is not set")
		return 2
	}
	var opts []anthropic.Option
	if url := getenv("ANTHROPIC_BASE_URL"); url != "" {
		opts = append(opts, anthropic.WithBaseURL(url))
	}
	files, err := builtin.OpenFiles(*dir)
	if err != nil {
		fmt.Fprintln(stderr, "harness:", err)
		return 1
	}
	defer func() { _ = files.Close() }()
	tools, err := tool.NewRegistry(files.Tools()...)
	if err != nil {
		fmt.Fprintln(stderr, "harness:", err)
		return 1
	}

	cfg := core.Config{Model: *model, System: *system, MaxTurns: *maxTurns, MaxTokens: *maxTokens}
	out := &printer{stdout: stdout, stderr: stderr}
	res, err := agent.Run(ctx, cfg, anthropic.New(key, opts...), tools, prompt, agent.WithObserver(out))
	out.endLine()
	if err != nil {
		fmt.Fprintln(stderr, "harness:", err)
		return 1
	}
	if res.Stop == provider.StopMaxTokens {
		fmt.Fprintln(stderr, "harness: the answer was cut off at the token limit")
	}
	return 0
}

// printer shows a run as it happens.
type printer struct {
	stdout, stderr io.Writer
	midLine        bool // the text so far does not end with a newline
}

func (p *printer) OnEvent(ev agent.Event) {
	switch ev := ev.(type) {
	case agent.TextDelta:
		if ev.Text != "" {
			fmt.Fprint(p.stdout, ev.Text)
			p.midLine = !strings.HasSuffix(ev.Text, "\n")
		}
	case agent.Retry:
		p.endLine()
		fmt.Fprintf(p.stderr, "harness: attempt %d failed, starting the reply over in %v: %q\n",
			ev.Attempt, ev.Wait.Round(time.Millisecond), ev.Err)
	case agent.ToolStart:
		p.endLine()
		// Quoted, so that input cannot carry control codes to the terminal.
		fmt.Fprintf(p.stderr, "[%s] %q\n", ev.Call.Name, ev.Call.Input)
	case agent.ToolEnd:
		if ev.Result.IsError {
			// Calls can run in parallel, so the input says which one failed.
			fmt.Fprintf(p.stderr, "[%s] %q failed: %q\n", ev.Call.Name, ev.Call.Input, ev.Result.Content)
		}
	}
}

func (p *printer) endLine() {
	if p.midLine {
		fmt.Fprintln(p.stdout)
		p.midLine = false
	}
}
