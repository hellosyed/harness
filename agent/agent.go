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
	"github.com/syedshariq-a/harness/retry"
	"github.com/syedshariq-a/harness/tool"
)

var (
	// ErrMaxTurns reports a run that was stopped by Config.MaxTurns.
	ErrMaxTurns = errors.New("agent: turn limit reached")

	// ErrBudget reports a run that was stopped by a limit on tokens or tool
	// calls.
	ErrBudget = errors.New("agent: budget used up")
)

// Result describes a run. When Run fails it covers the steps up to the failure,
// and Reason is empty unless a limit ended the run.
type Result struct {
	Final    provider.Message
	Messages []provider.Message // the full transcript, whatever compaction took from the model
	Usage    provider.Usage     // includes failed attempts and summaries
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
// WithRetry. A run stopped by a limit returns ErrMaxTurns or ErrBudget, which
// errors.Is can match. To limit the time a run takes, give ctx a deadline. The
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
		state      core.State
		input      core.Input = core.Start{Prompt: prompt}
		transcript []provider.Message
		stop       provider.StopReason
	)
	result := func() *Result {
		return &Result{Messages: transcript, Usage: state.Usage, Stop: stop}
	}
	// call makes a model call and also returns what its failed attempts used.
	call := func(req provider.Request, obs Observer) (reply provider.Reply, wasted provider.Usage, err error) {
		// An attempt covers the whole reply, so one that fails halfway leaves
		// nothing behind but its usage.
		reply, err = retry.Do(ctx, o.retry, o.clock,
			func(f retry.Failure) { o.observer.OnEvent(Retry(f)) },
			func() (provider.Reply, error) {
				reply, err := callModel(ctx, p, req, obs)
				if err != nil {
					wasted = wasted.Add(reply.Usage)
				}
				return reply, err
			})
		return reply, wasted, err
	}
	for {
		next, effect, err := core.Next(cfg, state, input)
		if err != nil {
			return result(), err
		}
		state = next
		transcript = appendNew(transcript, input, state)
		if o.onEffect != nil {
			o.onEffect(effect)
		}

		switch effect := effect.(type) {
		case core.CallModel:
			reply, wasted, err := call(effect.Request, o.observer)
			if err != nil {
				state.Usage = state.Usage.Add(wasted)
				return result(), fmt.Errorf("agent: model call %d: %w", state.Turn+1, err)
			}
			stop = reply.Stop
			input = core.ModelResult{Message: reply.Message, Usage: reply.Usage, Stop: reply.Stop, Wasted: wasted}
		case core.RunTools:
			input = core.ToolResults{Results: runner.run(ctx, effect.Calls)}
		case core.Compact:
			// The summary is not part of the answer, so its text is not reported
			// as if it were.
			reply, wasted, err := call(effect.Request, ObserverFunc(func(Event) {}))
			if err != nil {
				state.Usage = state.Usage.Add(wasted)
				return result(), fmt.Errorf("agent: summarizing after turn %d: %w", state.Turn, err)
			}
			summary := summaryText(reply)
			o.observer.OnEvent(Compaction{Summary: summary})
			input = core.Compacted{Summary: summary, Usage: reply.Usage.Add(wasted)}
		case core.Done:
			// Cancelling during the last allowed turn also reaches the limit,
			// but the cancellation is what ended the run.
			if err := ctx.Err(); err != nil && effect.Reason != core.Completed {
				return result(), fmt.Errorf("agent: %w", err)
			}
			res := result()
			res.Final, res.Reason = effect.Final, effect.Reason
			switch effect.Reason {
			case core.MaxTurns:
				return res, ErrMaxTurns
			case core.Budget:
				return res, fmt.Errorf("%w after %d input tokens, %d output tokens and %d tool calls",
					ErrBudget, state.Usage.ContextTokens(), state.Usage.Output, state.ToolCalls)
			default:
				return res, nil
			}
		default:
			return result(), fmt.Errorf("agent: cannot carry out %T", effect)
		}
	}
}

// appendNew adds to the transcript what the last step added to the
// conversation: the reply that went in, and the user message that core made.
// Compaction changes only older messages, so the new ones are always whole.
func appendNew(transcript []provider.Message, input core.Input, state core.State) []provider.Message {
	switch input := input.(type) {
	case core.ModelResult:
		transcript = append(transcript, input.Message)
	case core.Compacted:
		return transcript
	}
	if last := state.Messages[len(state.Messages)-1]; last.Role == provider.RoleUser {
		transcript = append(transcript, last)
	}
	return transcript
}

// summaryText returns the text of a summary, or nothing if it was cut off: what
// is missing from it would be lost without a trace.
func summaryText(r provider.Reply) string {
	if r.Stop == provider.StopMaxTokens {
		return ""
	}
	var text strings.Builder
	for _, p := range r.Message.Parts {
		if t, ok := p.(provider.Text); ok {
			text.WriteString(t.Text)
		}
	}
	return strings.TrimSpace(text.String())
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
