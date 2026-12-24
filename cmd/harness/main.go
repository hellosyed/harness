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

	"github.com/hellosyed/harness/agent"
	"github.com/hellosyed/harness/agent/core"
	"github.com/hellosyed/harness/provider"
	"github.com/hellosyed/harness/provider/anthropic"
	"github.com/hellosyed/harness/provider/claudecli"
	"github.com/hellosyed/harness/provider/openai"
	"github.com/hellosyed/harness/tool"
	"github.com/hellosyed/harness/tool/builtin"
)

const defaultModel = "claude-opus-5-6"

const defaultSystem = "You answer questions about the files in a directory, which your tools can read but not change. " +
	"Look things up instead of guessing, and name the files your answer is based on."

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr, func(name, model string) (provider.Provider, error) {
		return newProvider(ctx, name, model, os.Getenv)
	})
	stop()
	os.Exit(code)
}

// connector returns the provider called name, set up for model.
type connector func(name, model string) (provider.Provider, error)

func run(ctx context.Context, args []string, stdout, stderr io.Writer, connect connector) (code int) {
	flags := flag.NewFlagSet("harness", flag.ContinueOnError)
	flags.SetOutput(stderr)
	backend := flags.String("provider", "anthropic", "what to use: anthropic, openai for any server with Chat Completions, or claude-cli for the Claude plan that Claude Code is logged in to")
	model := flags.String("model", "", "model to use, by default "+defaultModel+" with anthropic and claude-cli")
	system := flags.String("system", defaultSystem, "system prompt")
	dir := flags.String("root", ".", "directory the agent can read; what it reads is sent to the model")
	maxTurns := flags.Int("max-turns", 20, "most model calls to make, 0 for no limit")
	maxTokens := flags.Int("max-tokens", 0, "most tokens per reply, thinking included, 0 for the default")
	maxInput := flags.Int64("max-input-tokens", 0, "most input tokens for the run, cached ones included, 0 for no limit")
	maxOutput := flags.Int64("max-output-tokens", 0, "most output tokens for the run, 0 for no limit")
	maxCalls := flags.Int("max-tool-calls", 0, "most tool calls to run, 0 for no limit")
	timeout := flags.Duration("timeout", 0, "most time for the run, such as 5m, 0 for no limit")
	compactAt := flags.Int64("compact-at", 150_000, "shorten the conversation when it is over this many tokens, 0 for never")
	keepTurns := flags.Int("keep-turns", 3, "latest turns that shortening leaves alone, at least 1")
	transcriptFile := flags.String("transcript", "", "new file to write the messages and events of the run to, as JSON Lines")
	traceFile := flags.String("trace", "", "new file to write OpenTelemetry spans to, as JSON")
	flags.Usage = func() {
		fmt.Fprintln(stderr, "Usage: harness [flags] prompt")
		fmt.Fprintln(stderr, "\nNeeds an API key in ANTHROPIC_API_KEY or OPENAI_API_KEY, depending on -provider.")
		fmt.Fprintln(stderr, "-provider claude-cli needs none: it runs the claude command, on your Claude plan.")
		fmt.Fprintln(stderr, "ANTHROPIC_BASE_URL and OPENAI_BASE_URL select another server. For the latter, the key is optional.\n\nFlags:")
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
	if *model == "" && (*backend == "anthropic" || *backend == "claude-cli") {
		*model = defaultModel
	}
	llm, err := connect(*backend, *model)
	if err != nil {
		fmt.Fprintln(stderr, "harness:", err)
		return 2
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

	if *timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *timeout)
		defer cancel()
	}
	cfg := core.Config{
		Model: *model, System: *system, MaxTokens: *maxTokens,
		MaxTurns: *maxTurns, MaxInputTokens: *maxInput, MaxOutputTokens: *maxOutput, MaxToolCalls: *maxCalls,
		CompactAt: *compactAt, KeepTurns: *keepTurns,
	}
	out := &printer{stdout: stdout, stderr: stderr}
	opts := []agent.Option{agent.WithObserver(out)}
	logs, err := openLogs(*transcriptFile, *traceFile)
	if err != nil {
		fmt.Fprintln(stderr, "harness:", err)
		return 1
	}
	// The answer is worth having without the logs, but whoever asked for them
	// has to know that they are incomplete.
	defer func() {
		if err := logs.close(); err != nil {
			fmt.Fprintln(stderr, "harness:", err)
			code = 1
		}
	}()
	res, err := agent.Run(ctx, cfg, llm, tools, prompt, append(opts, logs.options...)...)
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

// newProvider connects to the API called name, with settings from the
// environment.
func newProvider(ctx context.Context, name, model string, getenv func(string) string) (provider.Provider, error) {
	switch name {
	case "anthropic":
		key, url := getenv("ANTHROPIC_API_KEY"), getenv("ANTHROPIC_BASE_URL")
		if key == "" {
			return nil, errors.New("ANTHROPIC_API_KEY is not set")
		}
		if url == "" {
			url = anthropic.DefaultBaseURL
		}
		return anthropic.New(key, anthropic.WithBaseURL(url)), nil
	case "openai":
		key, url := getenv("OPENAI_API_KEY"), getenv("OPENAI_BASE_URL")
		if model == "" {
			return nil, errors.New("-provider openai needs a -model")
		}
		if url == "" {
			if key == "" {
				return nil, errors.New("OPENAI_API_KEY is not set")
			}
			url = openai.DefaultBaseURL
		}
		return openai.New(key, openai.WithBaseURL(url)), nil
	case "claude-cli":
		return claudecli.New(ctx)
	default:
		return nil, fmt.Errorf("unknown provider %q", name)
	}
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
	case agent.Compaction:
		p.endLine()
		if ev.Summary == "" {
			fmt.Fprintln(p.stderr, "harness: the conversation is long, but the model gave no usable summary of it")
		} else {
			fmt.Fprintln(p.stderr, "harness: replaced the older part of the conversation by a summary")
		}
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
