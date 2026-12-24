package core

import (
	"errors"
	"fmt"
	"slices"

	"github.com/hellosyed/harness/provider"
)

// ErrInvalidInput reports an input that does not fit the state, such as tool
// results that do not match the pending calls.
var ErrInvalidInput = errors.New("core: invalid input")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidInput, fmt.Sprintf(format, args...))
}

// Next advances the run by one step. It never modifies s or in. The values it
// returns may share memory with them, so treat messages as immutable. On error
// it returns s unchanged and no effect.
func Next(cfg Config, s State, in Input) (State, Effect, error) {
	if s.Finished {
		return s, nil, invalid("%T after the run finished", in)
	}

	var (
		next   State
		effect Effect
		err    error
	)
	switch in := in.(type) {
	case Start:
		next, effect, err = start(cfg, s, in)
	case ModelResult:
		next, effect, err = modelResult(cfg, s, in)
	case ToolResults:
		next, effect, err = toolResults(cfg, s, in)
	case Compacted:
		next, effect, err = compacted(cfg, s, in)
	default:
		err = invalid("%T is not supported", in)
	}
	if err != nil {
		return s, nil, err
	}
	return next, effect, nil
}

func start(cfg Config, s State, in Start) (State, Effect, error) {
	if len(s.Messages) > 0 {
		return s, nil, invalid("the run has already started")
	}
	if in.Prompt == "" {
		return s, nil, invalid("the prompt is empty")
	}
	s.Messages = []provider.Message{{
		Role:  provider.RoleUser,
		Parts: []provider.Part{provider.Text{Text: in.Prompt}},
	}}
	s, effect := callModel(cfg, s)
	return s, effect, nil
}

func modelResult(cfg Config, s State, in ModelResult) (State, Effect, error) {
	if len(s.Messages) == 0 {
		return s, nil, invalid("model result before the run started")
	}
	if len(s.Pending) > 0 {
		return s, nil, invalid("model result while %d tool calls are pending", len(s.Pending))
	}
	if s.Compacting {
		return s, nil, invalid("model result while a summary is due")
	}
	if err := checkReply(in.Message); err != nil {
		return s, nil, err
	}

	s.Messages = appendMessage(s.Messages, in.Message)
	s.Turn++
	s.Usage = s.Usage.Add(in.Usage).Add(in.Wasted)
	s.ContextTokens = in.Usage.ContextTokens()

	calls := in.Message.ToolCalls()
	if len(calls) == 0 {
		s.Finished = true
		return s, Done{Final: in.Message, Reason: Completed}, nil
	}
	if in.Stop != provider.StopToolUse {
		// The reply was cut off, so the input of its calls may be incomplete.
		// They must not run, but each still needs a result.
		s = refuseCalls(s, calls, fmt.Sprintf("the reply ended early (%s)", in.Stop))
		s, effect := nextCall(cfg, s)
		return s, effect, nil
	}
	if cfg.MaxToolCalls > 0 && s.ToolCalls+len(calls) > cfg.MaxToolCalls {
		s = refuseCalls(s, calls, "the limit on tool calls is reached")
		s, effect := finish(s, Budget)
		return s, effect, nil
	}
	s.ToolCalls += len(calls)
	s.Pending = calls
	return s, RunTools{Calls: slices.Clone(calls)}, nil
}

func checkReply(m provider.Message) error {
	if m.Role != provider.RoleAssistant {
		return invalid("model result has role %q", m.Role)
	}
	var ids []string
	for _, p := range m.Parts {
		switch p := p.(type) {
		case provider.Text, provider.Thinking:
		case provider.ToolCall:
			if p.ID == "" {
				return invalid("tool call to %q has no id", p.Name)
			}
			if slices.Contains(ids, p.ID) {
				return invalid("tool call id %q is used twice", p.ID)
			}
			ids = append(ids, p.ID)
		default:
			return invalid("model result contains a %T", p)
		}
	}
	return nil
}

func toolResults(cfg Config, s State, in ToolResults) (State, Effect, error) {
	if len(s.Pending) == 0 {
		return s, nil, invalid("tool results with no calls pending")
	}
	if len(in.Results) != len(s.Pending) {
		return s, nil, invalid("%d tool results for %d calls", len(in.Results), len(s.Pending))
	}
	parts := make([]provider.Part, len(in.Results))
	for i, r := range in.Results {
		if r.CallID != s.Pending[i].ID {
			return s, nil, invalid("tool result %d is for call %q, want %q", i, r.CallID, s.Pending[i].ID)
		}
		parts[i] = r
	}

	s.Pending = nil
	s = addResults(s, parts)
	s, effect := nextCall(cfg, s)
	return s, effect, nil
}

func addResults(s State, results []provider.Part) State {
	s.Messages = appendMessage(s.Messages, provider.Message{Role: provider.RoleUser, Parts: results})
	return s
}

// refuseCalls answers the calls without running them.
func refuseCalls(s State, calls []provider.ToolCall, why string) State {
	results := make([]provider.Part, len(calls))
	for i, c := range calls {
		results[i] = provider.ToolResult{CallID: c.ID, Content: "not run: " + why, IsError: true}
	}
	return addResults(s, results)
}

// nextCall goes on after a turn whose calls all have their results. Limits are
// checked here and not when the reply arrives, so that a run never ends with
// calls that have no results.
func nextCall(cfg Config, s State) (State, Effect) {
	if reason := limitReached(cfg, s); reason != "" {
		return finish(s, reason)
	}
	s, effect := compact(cfg, s)
	if effect != nil {
		return s, effect
	}
	return callModel(cfg, s)
}

// limitReached returns why no further model call may be made, if so.
func limitReached(cfg Config, s State) DoneReason {
	switch {
	case cfg.MaxTurns > 0 && s.Turn >= cfg.MaxTurns:
		return MaxTurns
	case cfg.MaxInputTokens > 0 && s.Usage.ContextTokens() >= cfg.MaxInputTokens,
		cfg.MaxOutputTokens > 0 && s.Usage.Output >= cfg.MaxOutputTokens:
		return Budget
	}
	return ""
}

// finish ends a run on a limit. The last message then holds tool results, and
// the one before it is the reply that asked for them.
func finish(s State, reason DoneReason) (State, Effect) {
	s.Finished = true
	return s, Done{Final: s.Messages[len(s.Messages)-2], Reason: reason}
}

func callModel(cfg Config, s State) (State, Effect) {
	return s, CallModel{Request: provider.Request{
		Model:     cfg.Model,
		System:    cfg.System,
		Messages:  slices.Clone(s.Messages),
		Tools:     slices.Clone(cfg.Tools),
		MaxTokens: cfg.MaxTokens,
	}}
}

// appendMessage always copies. A plain append could write into spare capacity
// that the caller's older state still shares.
func appendMessage(msgs []provider.Message, m provider.Message) []provider.Message {
	return append(slices.Clip(msgs), m)
}
