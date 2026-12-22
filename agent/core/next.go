package core

import (
	"errors"
	"fmt"
	"slices"

	"github.com/syedshariq-a/harness/provider"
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
		next, effect, err = modelResult(s, in)
	case ToolResults:
		next, effect, err = toolResults(cfg, s, in)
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
	return s, callModel(cfg, s), nil
}

func modelResult(s State, in ModelResult) (State, Effect, error) {
	if len(s.Messages) == 0 {
		return s, nil, invalid("model result before the run started")
	}
	if len(s.Pending) > 0 {
		return s, nil, invalid("model result while %d tool calls are pending", len(s.Pending))
	}
	if err := checkReply(in.Message); err != nil {
		return s, nil, err
	}

	s.Messages = appendMessage(s.Messages, in.Message)
	s.Turn++
	s.Usage = s.Usage.Add(in.Usage)
	s.ContextTokens = in.Usage.ContextTokens()

	// The calls decide what happens next, not in.Stop: a reply cut off by
	// max_tokens can still hold calls, and each of them needs a result.
	calls := in.Message.ToolCalls()
	if len(calls) == 0 {
		s.Finished = true
		return s, Done{Final: in.Message, Reason: Completed}, nil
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
		case provider.Text:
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

	// Pending is only set along with the assistant message that made the calls.
	reply := s.Messages[len(s.Messages)-1]
	s.Messages = appendMessage(s.Messages, provider.Message{Role: provider.RoleUser, Parts: parts})
	s.Pending = nil

	// The limit is checked here and not when the calls arrive, so that a run
	// never ends with calls that have no results.
	if cfg.MaxTurns > 0 && s.Turn >= cfg.MaxTurns {
		s.Finished = true
		return s, Done{Final: reply, Reason: MaxTurns}, nil
	}
	return s, callModel(cfg, s), nil
}

func callModel(cfg Config, s State) Effect {
	return CallModel{Request: provider.Request{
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
