// Package agent drives the state machine in agent/core: it calls the model,
// runs the tools, and feeds the outcomes back until the run is done.
package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/syedshariq-a/harness/agent/core"
	"github.com/syedshariq-a/harness/provider"
	"github.com/syedshariq-a/harness/tool"
)

// ErrMaxTurns reports a run that was stopped by Config.MaxTurns.
var ErrMaxTurns = errors.New("agent: turn limit reached")

// Result describes a run. When Run fails it covers the steps up to the failure,
// and Reason is empty unless a limit ended the run.
type Result struct {
	Final    provider.Message
	Messages []provider.Message
	Usage    provider.Usage
	Reason   core.DoneReason
}

// Option changes how Run behaves.
type Option func(*options)

type options struct {
	onEffect func(core.Effect)
}

// Run carries out a whole run, from the prompt to the model's final answer. The
// tools offered to the model are those in the registry; cfg.Tools is ignored.
//
// A run stopped by a limit returns an error that errors.Is can match. The
// Result is never nil, even with an error.
func Run(ctx context.Context, cfg core.Config, p provider.Provider, tools *tool.Registry, prompt string, opts ...Option) (*Result, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	cfg.Tools = tools.Specs()

	var (
		state core.State
		input core.Input = core.Start{Prompt: prompt}
	)
	for {
		next, effect, err := core.Next(cfg, state, input)
		if err != nil {
			return result(state), err
		}
		state = next
		if o.onEffect != nil {
			o.onEffect(effect)
		}

		switch effect := effect.(type) {
		case core.CallModel:
			reply, err := callModel(ctx, p, effect.Request)
			if err != nil {
				return result(state), fmt.Errorf("agent: model call %d: %w", state.Turn+1, err)
			}
			input = core.ModelResult{Message: reply.Message, Usage: reply.Usage, Stop: reply.Stop}
		case core.RunTools:
			input = core.ToolResults{Results: runTools(ctx, tools, effect.Calls)}
		case core.Done:
			// Cancelling during the last allowed turn also reaches the limit,
			// but the cancellation is what ended the run.
			if err := ctx.Err(); err != nil && effect.Reason != core.Completed {
				return result(state), fmt.Errorf("agent: %w", err)
			}
			res := result(state)
			res.Final, res.Reason = effect.Final, effect.Reason
			if effect.Reason == core.MaxTurns {
				return res, ErrMaxTurns
			}
			return res, nil
		default:
			return result(state), fmt.Errorf("agent: cannot carry out %T", effect)
		}
	}
}

func result(s core.State) *Result {
	return &Result{Messages: s.Messages, Usage: s.Usage}
}

func callModel(ctx context.Context, p provider.Provider, req provider.Request) (provider.Reply, error) {
	if err := ctx.Err(); err != nil {
		return provider.Reply{}, err
	}
	stream, err := p.Stream(ctx, req)
	if err != nil {
		return provider.Reply{}, err
	}
	defer func() { _ = stream.Close() }()
	return provider.Collect(stream)
}

// runTools runs the calls one at a time and gives each exactly one result.
func runTools(ctx context.Context, tools *tool.Registry, calls []provider.ToolCall) []provider.ToolResult {
	results := make([]provider.ToolResult, len(calls))
	for i, call := range calls {
		res, err := runTool(ctx, tools, call)
		if err != nil {
			res = tool.Result{Content: err.Error(), IsError: true}
		}
		results[i] = provider.ToolResult{
			CallID: call.ID,
			// Tools can return any bytes, but a transcript is stored as JSON.
			Content: strings.ToValidUTF8(res.Content, "\uFFFD"),
			IsError: res.IsError,
		}
	}
	return results
}

func runTool(ctx context.Context, tools *tool.Registry, call provider.ToolCall) (tool.Result, error) {
	if err := ctx.Err(); err != nil {
		return tool.Result{}, fmt.Errorf("not run: %w", err)
	}
	t, ok := tools.Get(call.Name)
	if !ok {
		return tool.Result{}, fmt.Errorf("unknown tool %q", call.Name)
	}
	return t.Call(ctx, call.Input)
}
