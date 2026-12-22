// Package core is the agent loop as a pure state machine.
//
// Next takes the state and the outcome of the last effect, and returns the new
// state and the next effect to carry out. It does no I/O and reads no clock, so
// the same arguments always give the same answer. A caller can store the State
// after any step, and carry on from it later or in another process.
package core

import "github.com/syedshariq-a/harness/provider"

// Config holds the settings of a run. It must not change during the run. For
// every limit on the run, zero means no limit.
type Config struct {
	Model     string              `json:"model"`
	System    string              `json:"system"`
	Tools     []provider.ToolSpec `json:"tools"`
	MaxTokens int                 `json:"max_tokens"` // per model call; zero leaves it to the provider

	// Limits on the whole run. Input tokens include those from the prompt cache.
	MaxTurns        int   `json:"max_turns"`
	MaxInputTokens  int64 `json:"max_input_tokens"`
	MaxOutputTokens int64 `json:"max_output_tokens"`
	MaxToolCalls    int   `json:"max_tool_calls"`

	// Compaction shortens the conversation once the prompt of the last model
	// call was larger than CompactAt tokens; zero turns it off. It leaves the
	// last KeepTurns turns alone, and always at least one, because the model has
	// yet to see the results in the newest turn.
	CompactAt int64 `json:"compact_at"`
	KeepTurns int   `json:"keep_turns"`
}

// State is everything a run has to remember. The zero value is a run that has
// not started.
type State struct {
	Messages  []provider.Message  `json:"messages"`
	Turn      int                 `json:"turn"`       // model calls answered
	Usage     provider.Usage      `json:"usage"`      // whole run
	ToolCalls int                 `json:"tool_calls"` // calls handed out to run
	Pending   []provider.ToolCall `json:"pending"`    // calls waiting for results
	Finished  bool                `json:"finished"`

	// Compacting is set while the answer to a Compact effect is due.
	Compacting bool `json:"compacting"`

	// ContextTokens is the prompt size of the last model call. Usage cannot
	// give it, being a running total.
	ContextTokens int64 `json:"context_tokens"`
}

// Input is the outcome of the last effect: one of Start, ModelResult,
// ToolResults or Compacted.
type Input interface{ isInput() }

// Start begins a run.
type Start struct {
	Prompt string `json:"prompt"`
}

// ModelResult answers CallModel.
type ModelResult struct {
	Message provider.Message    `json:"message"`
	Usage   provider.Usage      `json:"usage"`
	Stop    provider.StopReason `json:"stop"`

	// Wasted is the usage of failed attempts at this call. It counts towards
	// the limits, but says nothing about the size of the context.
	Wasted provider.Usage `json:"wasted"`
}

// ToolResults answers RunTools, with one result per call in the same order.
type ToolResults struct {
	Results []provider.ToolResult `json:"results"`
}

// Compacted answers Compact. If the summary is blank, it replaces nothing and
// the run goes on, but tool results that were cleared stay cleared.
type Compacted struct {
	Summary string         `json:"summary"`
	Usage   provider.Usage `json:"usage"`
}

func (Start) isInput()       {}
func (ModelResult) isInput() {}
func (ToolResults) isInput() {}
func (Compacted) isInput()   {}

// Effect is what the caller has to do next: one of CallModel, RunTools,
// Compact or Done.
type Effect interface{ isEffect() }

// CallModel asks for a model call, answered with ModelResult.
type CallModel struct {
	Request provider.Request `json:"request"`
}

// RunTools asks for tool calls to be run, answered with ToolResults.
type RunTools struct {
	Calls []provider.ToolCall `json:"calls"`
}

// Compact asks for a model call that summarizes, answered with Compacted.
type Compact struct {
	Request provider.Request `json:"request"`
}

// Done ends the run. Final is the last message from the model.
type Done struct {
	Final  provider.Message `json:"final"`
	Reason DoneReason       `json:"reason"`
}

func (CallModel) isEffect() {}
func (RunTools) isEffect()  {}
func (Compact) isEffect()   {}
func (Done) isEffect()      {}

// DoneReason says why a run ended.
type DoneReason string

// The reasons a run can end for.
const (
	Completed DoneReason = "completed"
	MaxTurns  DoneReason = "max_turns"
	Budget    DoneReason = "budget"
)
