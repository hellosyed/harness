// Package agent drives the state machine in agent/core: it calls the model,
// runs the tools, and feeds the outcomes back until the run is done.
package agent

import (
	"context"
	"errors"
	"fmt"

	"github.com/syedshariq-a/harness/agent/core"
	"github.com/syedshariq-a/harness/provider"
	"github.com/syedshariq-a/harness/retry"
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
	onEffect  func(core.Effect)
	observer  Observer
	outputCap int
	retry     retry.Policy
	clock     retry.Clock
}

// DefaultOutputCap is the most bytes of a tool result that the model gets to
// see, unless WithOutputCap says otherwise.
const DefaultOutputCap = 32 << 10

// WithOutputCap limits tool results to n bytes. What is cut off is replaced by
// a note that says how much is missing.
func WithOutputCap(n int) Option {
	return func(o *options) { o.outputCap = n }
}

// WithRetry changes how often failed model calls are repeated.
func WithRetry(p retry.Policy) Option {
	return func(o *options) { o.retry = p }
}

// WithClock replaces the clock that times the waits between attempts.
func WithClock(c retry.Clock) Option {
	return func(o *options) { o.clock = c }
}

// WithObserver reports the progress of the run to obs.
func WithObserver(obs Observer) Option {
	return func(o *options) { o.observer = obs }
}

// Run carries out a whole run, from the prompt to the model's final answer. The
// tools offered to the model are those in the registry; cfg.Tools is ignored.
//
// Model calls that fail for a reason that may go away are repeated, see
// WithRetry. A run stopped by a limit returns an error that errors.Is can match. The
// Result is never nil, even with an error.
func Run(ctx context.Context, cfg core.Config, p provider.Provider, tools *tool.Registry, prompt string, opts ...Option) (*Result, error) {
	o := options{observer: ObserverFunc(func(Event) {}), outputCap: DefaultOutputCap, clock: retry.RealClock{}}
	for _, opt := range opts {
		opt(&o)
	}
	cfg.Tools = tools.Specs()
	o.observer = &serialObserver{observer: o.observer}
	runner := &toolRunner{tools: tools, observer: o.observer, outputCap: o.outputCap}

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
			// An attempt covers the whole reply, so one that fails halfway
			// leaves nothing behind.
			reply, err := retry.Do(ctx, o.retry, o.clock,
				func(f retry.Failure) { o.observer.OnEvent(Retry(f)) },
				func() (provider.Reply, error) { return callModel(ctx, p, effect.Request, o.observer) })
			if err != nil {
				return result(), fmt.Errorf("agent: model call %d: %w", state.Turn+1, err)
			}
			stop = reply.Stop
			input = core.ModelResult{Message: reply.Message, Usage: reply.Usage, Stop: reply.Stop}
		case core.RunTools:
			input = core.ToolResults{Results: runner.run(ctx, effect.Calls)}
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
