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
- **Tools run only when the reply stopped with `tool_use`.** The input of a call in a reply that was cut off may be incomplete, even when it parses. Such calls get `IsError` results without being run, and the model is called again.
- **Zero means no limit**, for every limit on the run. `MaxTokens` is per call, and zero leaves it to the provider adapter.
- **An input that does not fit the state is an error** matching `ErrInvalidInput`, and the state comes back unchanged.
- **Tool call ids must be unique within a reply.** Without that, results could not be matched to calls.

A reply without tool calls ends the run as `completed`, even when `max_tokens` cut it short. `Result.Stop` holds the stop reason of the last reply, so a caller can tell.

### Fields added for compaction

- `State.ContextTokens` holds the prompt size of the last model call. Compaction has to wait until no calls are pending, and by then only the running total in `Usage` would be left.
- `State.Compacting` says that a summary is due. Without it, `Next` could not refuse a summary nobody asked for.
- `Compacted.Usage` holds the cost of the summarizing call, so that it counts towards the budgets.
- `ModelResult.Wasted` holds the usage of failed attempts, those that a provider made by itself included. It is kept apart from `Usage`, which also gives the size of the context.

## Budgets

- **Limits are checked before each model call**, once all results are in. A token limit can therefore be passed by one turn, because nobody knows what a call will cost before it is made. The attempts of a turn count as part of it.
- **The input limit counts all prompt tokens**, whether or not they came from the cache. With caching on, `Input` alone is only a small part of them.
- **The tool call limit is never passed.** A reply that asks for more calls than are left gets none of them run, and the run ends. A model that has used exactly its last call can still answer.
- **An answer is an answer.** A reply without tool calls ends the run as `completed`, even if it went over a limit.
- **Summaries are not turns**, but their tokens count.
- **Time is limited by the context**, and running out of it returns the context's error.

## Compaction

It starts when the prompt of the last model call, cached tokens included, was larger than `CompactAt`. Then there are two steps:

1. Tool results older than the last `KeepTurns` turns are replaced by `[cleared: N bytes]`. This needs no model call.
2. If that is not enough, the model is asked to summarize everything before those turns.

The details:

- **Calls and results stay paired.** Compaction only happens when no calls are pending, and only cuts between turns. A turn is a reply with the results of its calls.
- **At least one turn is always kept**, even when `KeepTurns` is zero. The model has not seen the results in the newest turn yet.
- **The prompt is kept word for word**, in front of the summary and in the same user message. Otherwise the task itself would depend on summaries of summaries.
- **Whether clearing was enough is an estimate**, at four bytes per token. The next model call reports the real size, so a wrong estimate is made up for one turn later.
- **Results under 100 bytes are not cleared.** It would save nothing, and a note could be cleared in turn.
- **The summary is made from the uncleared results.** Those that just became old enough to clear are still there to draw on.
- **The old turns are sent to be summarized as text**, not as messages. Real tool calls would need the tools to be offered as well, and the model might call one.
- **A blank or cut-off summary is not used.** The run goes on without replacing any messages, and asks again after the next turn. Results that were cleared stay cleared, so a later summary cannot draw on them. If the summarizing call itself fails, the run fails like it does for any other call.
- **Compaction drops all thinking from the conversation**, that of the kept turns included. Claude's current models refuse thinking with an HTTP 400 when anything ahead of it has changed, and clearing a result or putting in a summary is such a change. Thinking that comes later is kept again. The API has its own ways to compact without this loss, but they are in beta and would tie the core to one provider.
- **`Result.Messages` is the full transcript**, not the shortened conversation that the model sees.

Known gaps:

- When the kept turns alone are larger than `CompactAt`, every turn asks for a new summary.
- Only the last call's prompt is measured. A turn with very large results can go over the model's context window before compaction gets to act.
- Once a run is over `CompactAt`, most turns make another result old enough to clear, so the model keeps losing its thinking. A higher `CompactAt` is the way out.
- The Anthropic adapter leaves out blank text, and `Collect` joins neighboring pieces of text. If either happens ahead of a thinking block in the same reply, the API may see that as a change and refuse the block.
- A provider that reports no usage never triggers compaction or a token limit.

## Property tests

`TestPropCoreInvariants` plays random runs with random limits, and checks after every step that calls and results are paired, that kept turns are whole except for their thinking, that older ones lost nothing but that and the text of results, that thinking is only sent back after the very messages it first came after, and that every limit has room when a model call is due. It also fails if no run gets as far as clearing, a second summary, or one of the limits. `TestPropDeterministic` repeats every step, from the same state and from a stored copy, and compares the JSON.

## Stored form

State is stored as JSON, so what goes in has to come out the same.

- Each message part is wrapped in an object whose only key names its type: `{"text": {...}}`, `{"thinking": {...}}`, `{"tool_call": {...}}` or `{"tool_result": {...}}`.
- Tool input and tool schemas are stored as JSON strings, not inlined. `encoding/json` refuses to inline malformed JSON, which a model can produce, and rewrites the whitespace and escapes of valid JSON.
- JSON strings hold only valid UTF-8. The driver replaces invalid bytes in tool output before it reaches the state.

### Transcript files

`transcript.Writer` is an observer that writes JSON Lines: one entry per line, with the same rule that its only key names its type.

- **Each line is written at once**, without a buffer. A crash costs at most the last line, and `Read` returns everything before a line that is cut off, along with an error.
- **After a failed write nothing more is written.** A transcript with a gap would look complete.
- **Text pieces and tool progress are left out**, because the messages that follow contain them.
- **Errors are stored as text**, so only what they say survives.
- **There are no times in it.** Traces have those, and without them two runs of a scripted model give the same file, byte for byte.

## Streaming

- **The SSE parser follows the WHATWG standard**, apart from the `id` and `retry` fields, which only matter for reconnecting. It hands over an event as soon as its blank line is complete, and never waits to see whether an LF follows a CR. An event may take up to 4 MB.
- `FuzzSSEChunking` cuts streams into arbitrary chunks and compares the events with those of a second, simpler parser that sees the whole stream at once. Comparing the parser only with itself would miss mistakes that do not depend on the chunks.
- **A reply is complete only after `message_stop`.** Anything less is `provider.ErrIncompleteStream`, even when a stop reason has arrived.
- **Errors that may go away match `provider.ErrRetryable`**: HTTP 408, 409, 429 and 5xx, connection failures, streams that end early and `error` events in a stream. Cancellation by the caller does not match.
- **Usage events are running totals.** The API leaves out counts that did not change, so the adapter merges them before passing them on.

### The Anthropic adapter

- **Deltas count only when they fit their block.** Server tools send `input_json_delta` just like client tools do, so the type of the delta alone is not enough. Unknown events, blocks and deltas are ignored.
- **Stop reasons without a counterpart are errors**, so that a refusal does not pass for a completed run. `model_context_window_exceeded` becomes `max_tokens`, since both mean that the reply was cut off.
- **Tool input that is not a JSON object is sent back wrapped in one.** The API refuses anything else, and the model needs to see what it wrote to correct it.
- **Redirects are not followed**, because `net/http` would pass the API key on to the other host.
- **Thinking blocks are kept and sent back unchanged**, redacted ones included. Without them the model loses its earlier reasoning after every tool call. A block arrives as one event rather than in pieces, because it is useless until its signature is there. One without a signature was cut off and is dropped, since the API would not take it back.
- `testdata/anthropic` was written by hand from the examples in the API documentation. It is not a recording.

### The OpenAI adapter

Many servers offer the Chat Completions API, and they differ in the details. The adapter follows OpenAI's reference and puts up with the differences that would otherwise break a run.

- **A reply is complete only after `[DONE]`.** The finish reason comes earlier, before the usage.
- **Tool results become messages of their own**, with the role `tool`, ahead of any text from the same user message. The API has no field for failed calls, so their results start with `Error: `.
- **Cached tokens are taken out of the prompt count**, because this API includes them in it and `provider.Usage` does not.
- **`stop` counts as `tool_use` when the reply has tool calls**, since some servers do not tell the two apart. `length` stays `max_tokens`, so calls that were cut off still do not run.
- **A new id with a name starts a new call**, even at an index that is already in use, because some servers leave the index out. A new id alone does not, because others send one with every piece of a call.
- **Errors about credit or spending limits are not retried**, although they come as HTTP 429 like rate limits do.
- **Refusals and filtered replies are errors**, as with Anthropic.
- **The limit on a reply is sent as `max_completion_tokens`.** Newer OpenAI models refuse `max_tokens`. A server that knows only the old name may ignore the limit.
- **Reasoning is dropped.** The API has no field to send it back in.

### The Claude Code adapter

`provider/claudecli` starts `claude --print` once per model call, so that a run can use the Claude plan that Claude Code is logged in to.

- **The loop stays here.** Claude Code's own tools, settings, memory and MCP servers are off. It cannot hand a tool call to another program, so the model describes its calls in structured output, and the adapter turns them into events.
- **The conversation goes in as JSON on standard input.** A tool result cannot pass for a message that way, and other users of the machine cannot see it, as they could an argument. The system prompt and the tool list are arguments.
- **Only a plan login is accepted**, and variables that would select an API key or a cloud account are not passed on.
- **Errors are not retried.** Claude Code retries by itself, and a used-up plan stays used up. A reply that is cut off at the token limit is an error too, because Claude Code returns none of it.
- **It does not pass the conformance tests**, which want text in pieces and a reply when the token limit is reached. It has tests of its own.
- **Thinking is dropped**, since there is no way to send it back.
- **Usage includes what Claude Code adds to the prompt.** Attempts that it made again by itself are reported apart, as `Wasted`: they count towards the budgets, but not towards the size of the conversation, which decides when to compact.

### Conformance

`provider/conformance` states what the loop relies on: the same scenarios have to give the same replies, usage, stop reasons and kinds of error, whatever the API behind them. `TestConformance` runs it for both API adapters, against replies served from `testdata`, and for the fake, since tests that rely on the fake are worth little if it behaves differently.

The files in `testdata` were written by hand from the API references. They show that the adapters agree with the documentation, not that the documentation agrees with the servers. That is what `make live` is for.

What both API adapters must do alike, such as which statuses to retry, is in `internal/wire`.

## Tools

- **The schema comes from a small reflector**, which knows only what tool input needs. `tool.New` panics on a type it cannot describe, such as `time.Time`, so the mistake shows up when the program starts and not in the middle of a run.
- **Fields are required unless marked `omitempty` or `omitzero`.** Input is checked against the schema before the function runs, because `encoding/json` would let missing, null, unknown and wrongly capitalized fields pass and leave zero values behind.
- **Tools are `Exclusive` unless they say otherwise.** Running a tool in parallel by mistake can do harm, while running it alone only takes longer.
- **A batch runs its Safe calls together, then its Exclusive calls in order.** Results always go back in call order.
- **A tool that ignores its context is left behind** one second after its time is up, because Go cannot stop a goroutine from outside. The run goes on, but the tool may still be at work. Until it returns, Exclusive calls are refused, and if it is Exclusive itself, all calls are. They are refused rather than kept waiting, since that wait could last forever.
- **Tools without a timeout get two minutes**, so that no tool can hang a run.
- **Results are cut at 32 KB**, with a note that says how much is missing. Error messages are cut as well.

### File tools

- **`os.Root` keeps them inside the directory**, symbolic links included. Checking paths by hand leaves a gap between the check and the use.
- **They open only regular files.** Opening a named pipe can wait forever, and a context cannot interrupt it.
- **They stop at 28 KB**, below the cap on results, so that the note with the offset of the next page is never cut off.
- `grep` skips `.git`, binary files and symbolic links, and says when files could not be read. It looks at the first megabyte of each line.

## Retries

- **An attempt is a whole reply**, from the request to `message_stop`. If it breaks off, everything in it is thrown away, complete tool calls included, and the same request is sent again.
- **The core does not know about retries.** It sees one result per turn, so `MaxTurns` counts a turn once, however many attempts it took.
- **The wait is random between zero and a limit** that starts at 500 ms and doubles up to 30 s. Clients that failed together would otherwise all come back together.
- **`retry-after` replaces the backoff as it is**, without jitter and without the 30 s limit. Coming back sooner would only fail again. How long is too long is up to the caller's context.
- **`x-should-retry: false` is obeyed.** `true` is not, since a request that got a 4xx is wrong and will stay wrong.
- **An error after the last attempt matches both `retry.ErrExhausted` and the last failure.** An error from a context that ended during a wait matches only the context's error, so that nobody takes it for a reason to try again.
- **Zero fields in `retry.Policy` mean the default**, unlike the limits in `core.Config`. Retrying without any limit is never what anyone wants.
- **All waiting between attempts goes through `retry.Clock`**, so tests take no time and can check the exact waits.

Known gaps:

- Tokens of a failed attempt are counted only as far as the provider reported them before the failure.
- A stream that goes quiet while its connection stays up is not a failure, so nothing is retried. Only the context limits that wait.
- With Anthropic, a 429 for a used-up spending limit looks like any other 429, so it takes five attempts to fail.

## Tracing

`WithTracerProvider` records a run as OpenTelemetry spans. Without it nothing is recorded, not even through OpenTelemetry's global provider.

```text
invoke_agent
  turn
    chat MODEL
    execute_tool NAME
  chat MODEL            a summary, which belongs to no turn
```

- **Names and attributes follow OpenTelemetry's conventions for generative AI**, apart from `turn`, which they do not cover. They are still in development and may change.
- **Nothing that was said, read or passed to a tool is recorded**, and neither are error messages, which can quote it. Spans have only a kind of error, and a call to a tool that does not exist is named `unknown`, since the model made that name up. Transcripts are the place for content.
- **A model call is one span, whatever the number of attempts.** Failed attempts are events on it, and their tokens count towards it. That way the tokens of the calls add up to those of the run.
- **Input tokens include cached ones**, as the conventions ask. `provider.Usage` counts them apart.
- **A tool gets the context of its own span**, so spans that it starts are placed below it.
- **The name of the provider comes from an optional `Name` method.** Nothing else needs it, so it is not part of `provider.Provider`.
- OpenTelemetry stays at v1.46.0, because later releases need Go 1.26.

## Driver

- `provider.Collect` assembles a stream into a reply. On failure it returns nothing but the usage so far, so no part of a failed reply can reach the transcript. A stream that ends without a stop reason is a failure.
- Unknown tools, invalid input and errors from tools become results marked `IsError`, which gives the model a chance to correct itself.
- After cancellation no further tools start. The calls that did not run get `IsError` results, and `Run` returns the context's error.
- `Run` always returns a `Result`, so the transcript is available after a failure too. Hitting the turn limit returns `ErrMaxTurns`, and any other limit `ErrBudget`.
- Calls to observers never overlap, even while tools run in parallel.
- **`Done` is the last event of every run**, however the run ends, and carries what `Run` returns. The messages in the `MessageAdded` events are the same as those in the result.
- **Starts of parallel calls are reported in call order**, before the first of them runs. Observers then see the same order every time. The ends come as they happen.
- An observer receives text as it arrives, before the reply is known to be complete. Text from a reply that fails later never reaches the transcript, and a `Retry` event says that the reply starts over. The CLI cannot take back what it has printed, and holding text back until the reply is complete would defeat streaming.
- **The CLI is tested against golden files**: what it prints and the transcript it writes, for two runs of a scripted model. Retries are not among them, because their waits are random.
- The registry decides which tools the model sees, in registration order. `Run` ignores `Config.Tools`.
