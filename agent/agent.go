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
	Stop     provider.StopReason // of the last reply, max_tokens if it was cut off
}

// Option changes how Run behaves.
type Option func(*options)

type options struct {
	onEffect func(core.Effect)
	observer Observer
}

// WithObserver reports the progress of the run to obs.
func WithObserver(obs Observer) Option {
	return func(o *options) { o.observer = obs }
}

// Run carries out a whole run, from the prompt to the model's final answer. The
// tools offered to the model are those in the registry; cfg.Tools is ignored.
//
// A run stopped by a limit returns an error that errors.Is can match. The
// Result is never nil, even with an error.
func Run(ctx context.Context, cfg core.Config, p provider.Provider, tools *tool.Registry, prompt string, opts ...Option) (*Result, error) {
	o := options{observer: ObserverFunc(func(Event) {})}
	for _, opt := range opts {
		opt(&o)
	}
	cfg.Tools = tools.Specs()

	var (
		state core.State
		input core.Input = core.Start{Prompt: prompt}
		stop  provider.StopReason
	)
	result := func() *Result {
		return &Result{Messages: state.Messages, Usage: state.Usage, Stop: stop}
	}
	for {
		next, effect, err := core.Next(cfg, state, input)
		if err != nil {
			return result(), err
		}
		state = next
		if o.onEffect != nil {
			o.onEffect(effect)
		}

		switch effect := effect.(type) {
		case core.CallModel:
			reply, err := callModel(ctx, p, effect.Request, o.observer)
			if err != nil {
				return result(), fmt.Errorf("agent: model call %d: %w", state.Turn+1, err)
			}
			stop = reply.Stop
			input = core.ModelResult{Message: reply.Message, Usage: reply.Usage, Stop: reply.Stop}
		case core.RunTools:
			input = core.ToolResults{Results: runTools(ctx, tools, effect.Calls, o.observer)}
		case core.Done:
			// Cancelling during the last allowed turn also reaches the limit,
			// but the cancellation is what ended the run.
			if err := ctx.Err(); err != nil && effect.Reason != core.Completed {
				return result(), fmt.Errorf("agent: %w", err)
			}
			res := result()
			res.Final, res.Reason = effect.Final, effect.Reason
			if effect.Reason == core.MaxTurns {
				return res, ErrMaxTurns
			}
			return res, nil
		default:
			return result(), fmt.Errorf("agent: cannot carry out %T", effect)
		}
	}
}

func callModel(ctx context.Context, p provider.Provider, req provider.Request, obs Observer) (provider.Reply, error) {
	if err := ctx.Err(); err != nil {
		return provider.Reply{}, err
	}
	stream, err := p.Stream(ctx, req)
	if err != nil {
		return provider.Reply{}, err
	}
	defer func() { _ = stream.Close() }()
	return provider.Collect(observedStream{stream, obs})
}

// runTools runs the calls one at a time and gives each exactly one result.
func runTools(ctx context.Context, tools *tool.Registry, calls []provider.ToolCall, obs Observer) []provider.ToolResult {
	results := make([]provider.ToolResult, len(calls))
	for i, call := range calls {
		obs.OnEvent(ToolStart{Call: call})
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
		obs.OnEvent(ToolEnd{Call: call, Result: results[i]})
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
