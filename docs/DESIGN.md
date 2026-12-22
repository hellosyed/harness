# Design

## The core is pure

`core.Next(cfg, state, input)` returns the new state and the next effect. It does no I/O, reads no clock and starts no goroutines; `agent.Run` does all of that. Two things follow:

- Every rule of the loop can be tested by calling a function.
- A caller can store the state after any step and resume from it, because the same arguments always give the same answer. `TestResumeFromJSON` checks this by storing and reloading the state between every step.

Tests also pin the imports of `provider` and `agent/core`, so I/O cannot creep in unnoticed.

`Next` never writes to its arguments. Messages may be shared between the old state, the new state and the effect, so callers must treat them as immutable.

## Rules of the state machine

- **Every tool call gets exactly one result.** Results go back in one user message, in call order. `Next` refuses results that are missing, extra or out of order.
- **`MaxTurns` counts model calls.** When the last allowed call asks for tools, they still run, and the run ends once the results are in. Ending sooner would leave calls without results, which providers reject if the transcript is ever continued.
- **Tool calls decide the next step, not the stop reason.** A reply cut off by `max_tokens` can still contain calls.
- **Zero means no limit**, for every limit in `Config`.
- **An input that does not fit the state is an error** matching `ErrInvalidInput`, and the state comes back unchanged.
- **Tool call ids must be unique within a reply.** Without that, results could not be matched to calls.

A reply without tool calls ends the run as `completed`, even when `max_tokens` cut it short.

### Fields added for compaction

- `State.ContextTokens` holds the prompt size of the last model call. Compaction has to wait until no calls are pending, and by then only the running total in `Usage` would be left.
- `Compacted.Usage` holds the cost of the summarizing call, so that it counts towards the budgets.

The budget and compaction settings in `Config` are defined but have no effect yet.

## Stored form

State is stored as JSON, so what goes in has to come out the same.

- Each message part is wrapped in an object whose only key names its type: `{"text": {...}}`, `{"tool_call": {...}}` or `{"tool_result": {...}}`.
- Tool input and tool schemas are stored as JSON strings, not inlined. `encoding/json` refuses to inline malformed JSON, which a model can produce, and rewrites the whitespace and escapes of valid JSON.
- JSON strings hold only valid UTF-8. The driver replaces invalid bytes in tool output before it reaches the state.

## Driver

- `provider.Collect` assembles a stream into a reply. On failure it returns nothing at all, so no part of a failed reply can reach the transcript. A stream that ends without a stop reason is a failure.
- Unknown tools, invalid input and errors from tools become results marked `IsError`, which gives the model a chance to correct itself.
- After cancellation no further tools start. The calls that did not run get `IsError` results, and `Run` returns the context's error.
- `Run` always returns a `Result`, so the transcript is available after a failure too. Hitting the turn limit returns `ErrMaxTurns`.
- The registry decides which tools the model sees, in registration order. `Run` ignores `Config.Tools`.
