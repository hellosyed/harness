# harness

A provider-agnostic agent loop in Go, written from scratch: no agent framework and no LLM SDK.

**Status:** early. The loop streams replies from the Anthropic Messages API and runs tools one at a time. Useful built-in tools, parallel tool calls, retries, budgets and context compaction are not there yet.

## How it fits together

| Package | Job |
| --- | --- |
| `provider` | The normalized request, message and event types that every model adapter speaks |
| `agent/core` | The loop as a pure state machine: state and last outcome in, new state and next effect out |
| `agent` | The driver that carries out the effects: calls the model, runs the tools |
| `tool` | The tool interface and registry |
| `provider/anthropic` | The Anthropic Messages API over plain HTTP |
| `provider/fake` | A scripted model for tests |
| `sse` | A server-sent events parser |
| `cmd/harness` | The command line agent |

`agent/core` does no I/O, so a run can be stored as JSON after any step and picked up again from there. [docs/DESIGN.md](docs/DESIGN.md) explains the choices.

## Try it

```bash
export ANTHROPIC_API_KEY=...
go run ./cmd/harness "Use the echo tool to say hi, then tell me what it said."
```

The answer is printed as it arrives. Echo is the only tool so far.

## Development

Needs Go 1.25 or later, and [golangci-lint](https://golangci-lint.run) for linting.

```bash
make test
make fuzz   # the SSE parser, for 30 seconds
make lint
```

## License

[MIT](LICENSE)
