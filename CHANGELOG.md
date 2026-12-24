# Changelog

## v0.2.0

- `-provider claude-cli` runs on your Claude plan through the Claude Code command, without an API key.
- The loop has been run with a live model for the first time, through this provider: tool calls, parallel tools and compaction. The API adapters have still not been.
- `-transcript` no longer leaves an empty file behind when the `-trace` file cannot be created.
- For library users: the `provider/claudecli` package, a `provider.Wasted` event and `Reply.Wasted`. They count tokens spent on replies that were thrown away, which budgets include and the context size does not.

### Not tested yet

- **The Anthropic and OpenAI API adapters have never been run against a live model.** That includes Ollama and vLLM. Their tests use replies written by hand from the API documentation.
- No live API has confirmed that thinking is accepted when it is sent back. `claude-cli` does not send it back, so running that provider does not show it.

## v0.1.0

The first release: a provider-agnostic agent loop in Go, without an agent framework or an LLM SDK.

- A pure state machine for the loop, `agent/core`, whose state can be stored as JSON after any step.
- Streaming adapters for the Anthropic Messages API and for OpenAI's Chat Completions API, which Ollama and vLLM offer too.
- Typed tools with schemas from Go structs. Safe ones run in parallel, and failures become results. Three tools that read files are built in.
- Retries with backoff, limits on turns, tokens, tool calls and time, and compaction of long conversations.
- The model's thinking is kept and sent back, with Anthropic only.
- Events, transcripts as JSON Lines, and OpenTelemetry spans.

### Not tested yet

- **It has never been run against a live model**, neither Claude nor one behind the Chat Completions API. That includes Ollama and vLLM.
- The replies that the adapters are tested with were written by hand from the API documentation. They are not recordings.
- In particular, no live API has confirmed that thinking is accepted when it is sent back, or that compaction avoids the errors it is meant to avoid.

### Known limits

Two providers, no MCP client, no image or file inputs, no prompt caching with Anthropic. The API can still change before v1.
