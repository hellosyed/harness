# harness

A provider-agnostic agent loop in Go, written from scratch: no agent framework and no LLM SDK.

**Status:** early. The loop runs against a scripted model. Streaming from a real provider, parallel tools, retries, budgets and context compaction are not there yet.

## How it fits together

| Package | Job |
| --- | --- |
| `provider` | The normalized request, message and event types that every model adapter speaks |
| `agent/core` | The loop as a pure state machine: state and last outcome in, new state and next effect out |
| `agent` | The driver that carries out the effects: calls the model, runs the tools |
| `tool` | The tool interface and registry |
| `provider/fake` | A scripted model for tests |

`agent/core` does no I/O, so a run can be stored as JSON after any step and picked up again from there. [docs/DESIGN.md](docs/DESIGN.md) explains the choices.

## Development

Needs Go 1.25 or later, and [golangci-lint](https://golangci-lint.run) for linting.

```bash
make test
make lint
```

## License

[MIT](LICENSE)
