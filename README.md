# harness

A provider-agnostic agent loop in Go, written from scratch: no agent framework and no LLM SDK.

```console
$ harness -compact-at 1500 -keep-turns 1 "How large can an upload be?"
I'll check what the docs say and where the code sets the limit.
[read_file] "{\"path\":\"README.md\"}"
[grep] "{\"pattern\":\"MaxUpload\"}"
The two disagree, so I'll look at the code itself.
[read_file] "{\"path\":\"server/limits.go\"}"
[read_file] "{\"path\":\"server/uploads.go\"}"
[read_file] "{\"path\":\"server/uploads.go\"}" failed: "statat server/uploads.go: no such file or directory"
That file is called upload.go.
[read_file] "{\"path\":\"server/upload.go\"}"
harness: replaced the older part of the conversation by a summary
The real limit is 8 MB: server/limits.go sets MaxUpload to 8 << 20, and server/upload.go enforces it.

README.md says 5 MB, which is out of date.
```

This is the output of a test, [`TestGoldenCLI`](cmd/harness/golden_test.go). The tools and the loop are real, but **the model's replies are scripted**. The calls that a reply asks for together run in parallel, the one that fails becomes a result the model can react to, and the low `-compact-at` forces a summary.

**Status:** v0.1.0. It is tested against scripted replies and replies written by hand from the API documentation. Since v0.1.0, the loop has also been run with Claude through [Claude Code](#with-a-claude-plan). **The two API adapters have not been run against a live model yet.**

## Design decisions

- **The core is pure.** The loop is one function from state and last outcome to new state and next effect. It does no I/O, so every rule can be tested by calling it, and a run can be stored after any step and resumed.
- **The SSE layer is written by hand.** It is about 100 lines, it never holds an event back, and a fuzz test compares it with a second parser. A dropped connection can be told from a finished reply, which is what makes retries safe.
- **Compaction keeps the conversation valid.** It never separates a call from its result, never touches the original prompt, and always keeps the newest turn. It also drops the model's earlier thinking, because current Claude models refuse thinking once anything ahead of it has changed.
- **Tool failures are results, not crashes.** Errors, panics, timeouts, unknown tools and malformed input all go back to the model, which can then correct itself.

[docs/DESIGN.md](docs/DESIGN.md) has the rest, known gaps included.

## How it fits together

| Package | Job |
| --- | --- |
| `provider` | The normalized request, message and event types that every model adapter speaks |
| `agent/core` | The loop as a pure state machine: state and last outcome in, new state and next effect out |
| `agent` | The driver that carries out the effects: calls the model, runs the tools |
| `tool` | Typed tools with schemas from Go structs, and their registry |
| `tool/builtin` | `read_file`, `list_dir` and `grep`, confined to one directory |
| `transcript` | Runs as JSON Lines: a writer and a reader |
| `retry` | Backoff with jitter, and the clock that tests replace |
| `provider/anthropic` | The Anthropic Messages API over plain HTTP |
| `provider/openai` | The OpenAI Chat Completions API, which Ollama and vLLM offer too |
| `provider/claudecli` | Claude on your Claude plan, through the Claude Code command |
| `provider/conformance` | The tests that every API adapter has to pass |
| `provider/fake` | A scripted model for tests |
| `sse` | A server-sent events parser |
| `cmd/harness` | The command line agent |

`agent/core` does no I/O, so a run can be stored as JSON after any step and picked up again from there.

## Try it

```bash
export ANTHROPIC_API_KEY=...
go run ./cmd/harness -root . "How does the agent decide which tools run in parallel?"
```

The answer is printed as it arrives. If a reply breaks off, a note on standard error says so and the reply starts over, which leaves the first part of it on the screen. The agent can read the files below `-root` but not change them, and what it reads is sent to the model. That includes hidden and gitignored files, such as `.env`.

### With a Claude plan

If [Claude Code](https://code.claude.com/docs/en/setup) is installed and logged in with a plan such as Pro or Max, no API key is needed:

```bash
go run ./cmd/harness -provider claude-cli -root . "How does the agent decide which tools run in parallel?"
```

- Each model call starts your own `claude` command with its tools off. The loop and the tools are still those of harness, and it never reads your login. [Runs like this count towards the limits of your plan](https://support.claude.com/en/articles/15036540-use-the-claude-agent-sdk-with-your-claude-plan).
- It refuses a login that isn't a plan, and hides `ANTHROPIC_API_KEY` from Claude Code, so that no key is billed by accident. If you turned on extra usage for your plan, going past its limits can still cost money.
- **The email address of your Claude account is in every prompt.** Claude Code adds it, with no documented setting against it, so it can also turn up in an answer or a transcript.
- Text arrives one reply at a time instead of word by word, and the model's thinking isn't kept between turns.
- It's meant for your own use on your own machine. Anthropic [doesn't allow](https://code.claude.com/docs/en/legal-and-compliance) running other people's requests through a plan, so use an API key for anything shared.

### With a local model

The `openai` provider works with any server that has the Chat Completions API. With [Ollama](https://ollama.com) installed, nothing leaves your machine:

```bash
OLLAMA_CONTEXT_LENGTH=32768 ollama serve   # leave it running; quit the Ollama app first if it is open
```

In another terminal:

```bash
ollama pull qwen3
export OPENAI_BASE_URL=http://localhost:11434/v1
go run ./cmd/harness -provider openai -model qwen3 -root . -compact-at 20000 "Which packages does agent import, and what for?"
```

You should see the tool calls first, on standard error, then the answer as it is written.

- The model has to support tools, which [Ollama's library](https://ollama.com/search?c=tools) lists.
- Ollama gives small machines a context of only 4,096 tokens, and a file or two fills that. Hence `OLLAMA_CONTEXT_LENGTH`. A larger context takes more memory.
- `-compact-at` has to be well below that context, because its default is meant for much larger ones.

For OpenAI itself, set `OPENAI_API_KEY` and leave out `OPENAI_BASE_URL`.

## Budgets

A run can be limited in turns, input tokens, output tokens, tool calls and time. The first model call is always made, and tokens are counted after each one, so a run can go over a token limit by one turn. Tokens of failed attempts and of summaries count too.

```bash
go run ./cmd/harness -max-input-tokens 200000 -max-output-tokens 20000 -max-tool-calls 30 -timeout 5m "..."
```

When the context passes `-compact-at` tokens, old tool results are replaced by a note of their size. If that is not enough, the model summarizes everything but the original prompt and the latest `-keep-turns` turns.

## Transcripts and traces

```bash
go run ./cmd/harness -transcript run.jsonl -trace spans.json "..."
```

- **The transcript** has every message in full, plus turns, retries, summaries and how the run ended, one JSON object per line. That includes whatever the tools read, so treat it like the files themselves. `transcript.Read` gives the same messages back.
- **The trace** has OpenTelemetry spans for the run and each turn, model call and tool call, with token counts and kinds of errors but no content.

Both files must be new, and are best kept outside `-root`, where the agent could read them.

In code, both are options:

```go
w := transcript.NewWriter(file)
res, err := agent.Run(ctx, cfg, model, tools, prompt,
	agent.WithObserver(w), agent.WithTracerProvider(tracerProvider))
```

Any `agent.Observer` can follow a run as it happens: turns, text, messages, tool calls, retries, summaries and the end.

## Tools

```go
type weatherInput struct {
	City string `json:"city" desc:"city to look up"`
	Days int    `json:"days,omitempty" desc:"days ahead, 0 for today"`
}

weather := tool.New("get_weather", "Gets the forecast for a city.",
	func(ctx context.Context, in weatherInput) (string, error) { ... },
	tool.WithConcurrency(tool.Safe), tool.WithTimeout(10*time.Second))
```

The input schema comes from the struct, and input that does not match it never reaches the function. A tool runs alone unless it says that it is `Safe` to run in parallel.

## Limits

- **Three providers**: the Anthropic Messages API, OpenAI's Chat Completions API, and Claude Code with a Claude plan.
- **Thinking is kept only with Anthropic.** It is sent back to the model but not shown. Other models lose their reasoning after each reply.
- **No MCP client**, and no image or file inputs.
- **No prompt caching with Anthropic**: the adapter does not ask for it, so every turn pays for the whole conversation.
- **The built-in tools only read.** Tools that change something are up to you.

## Development

Needs Go 1.25 or later, and [golangci-lint](https://golangci-lint.run) for linting.

```bash
make test   # everything below but the fuzzing, with the race detector
make fuzz   # for 30 seconds
make lint
```

- **Property tests** play 1,000 random runs of the core and check after every step that calls and results are paired, that no limit is passed by more than one turn, and that thinking is only sent back after the exact messages it was first produced from. Another 1,000 check that the same input always gives the same output.
- **Fuzzing** cuts event streams into arbitrary pieces, which must never change what the parser makes of them.
- **Conformance tests** put every API adapter through the same scenarios.
- **Golden files** hold the output of the command line. `go test ./cmd/harness -update` rewrites them.

`make live` has real models call a tool. It is not part of CI, and it costs money unless the server is your own. It tests each provider whose settings it finds: `ANTHROPIC_API_KEY` with `ANTHROPIC_MODEL`, and `OPENAI_BASE_URL` with `OPENAI_MODEL`, plus `OPENAI_API_KEY` if the server wants one. `CLAUDE_CLI_MODEL` tests `claude-cli`, which uses your plan.

## License

[MIT](LICENSE)
