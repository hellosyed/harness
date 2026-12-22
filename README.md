# harness

A provider-agnostic agent loop in Go, written from scratch: no agent framework and no LLM SDK.

**Status:** early. The loop streams replies from the Anthropic Messages API and runs tools, in parallel where that is safe, and repeats model calls that fail for a passing reason. Budgets and context compaction are not there yet.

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
make test
make fuzz   # the SSE parser, for 30 seconds
make lint
```

## License

[MIT](LICENSE)
