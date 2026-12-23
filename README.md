# harness

A provider-agnostic agent loop in Go, written from scratch: no agent framework and no LLM SDK.

**Status:** early. The loop streams replies from the Anthropic Messages API or any server with OpenAI's Chat Completions API, runs tools (in parallel where that is safe), repeats model calls that fail for a passing reason, stops at its budgets, and shortens the conversation when it gets long.

## How it fits together

| Package | Job |
| --- | --- |
| `provider` | The normalized request, message and event types that every model adapter speaks |
| `agent/core` | The loop as a pure state machine: state and last outcome in, new state and next effect out |
| `agent` | The driver that carries out the effects: calls the model, runs the tools |
| `tool` | Typed tools with schemas from Go structs, and their registry |
| `tool/builtin` | `read_file`, `list_dir` and `grep`, confined to one directory |
| `retry` | Backoff with jitter, and the clock that tests replace |
| `provider/anthropic` | The Anthropic Messages API over plain HTTP |
| `provider/openai` | The OpenAI Chat Completions API, which Ollama and vLLM offer too |
| `provider/conformance` | The tests that every provider has to pass |
| `provider/fake` | A scripted model for tests |
| `sse` | A server-sent events parser |
| `cmd/harness` | The command line agent |

`agent/core` does no I/O, so a run can be stored as JSON after any step and picked up again from there. [docs/DESIGN.md](docs/DESIGN.md) explains the choices.

## Try it

```bash
export ANTHROPIC_API_KEY=...
go run ./cmd/harness -root . "How does the agent decide which tools run in parallel?"
```

The answer is printed as it arrives. If a reply breaks off, a note on standard error says so and the reply starts over, which leaves the first part of it on the screen. The agent can read the files below `-root` but not change them, and what it reads is sent to the model. That includes hidden and gitignored files, such as `.env`.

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

## Limits

A run can be limited in turns, input tokens, output tokens, tool calls and time. The first model call is always made, and tokens are counted after each one, so a run can go over a token limit by one turn. Tokens of failed attempts and of summaries count too.

```bash
go run ./cmd/harness -max-input-tokens 200000 -max-output-tokens 20000 -max-tool-calls 30 -timeout 5m "..."
```

When the context passes `-compact-at` tokens, old tool results are replaced by a note of their size. If that is not enough, the model summarizes everything but the original prompt and the latest `-keep-turns` turns.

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

## Development

Needs Go 1.25 or later, and [golangci-lint](https://golangci-lint.run) for linting.

```bash
make test   # includes 1,000 random runs of the core, checked after every step
make fuzz   # the SSE parser, for 30 seconds
make lint
```

`make live` has real models call a tool. It is not part of CI, and it costs money unless the server is your own. It tests each provider whose settings it finds: `ANTHROPIC_API_KEY` with `ANTHROPIC_MODEL`, and `OPENAI_BASE_URL` with `OPENAI_MODEL`, plus `OPENAI_API_KEY` if the server wants one.

## License

[MIT](LICENSE)
