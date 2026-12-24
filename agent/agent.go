// Package agent drives the state machine in agent/core: it calls the model,
// runs the tools, and feeds the outcomes back until the run is done.
package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/hellosyed/harness/agent/core"
	"github.com/hellosyed/harness/provider"
	"github.com/hellosyed/harness/retry"
	"github.com/hellosyed/harness/tool"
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
	observers []Observer
	outputCap int
	retry     retry.Policy
	clock     retry.Clock
	tracer    trace.Tracer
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

// WithObserver reports the progress of the run to obs. It can be used more than
// once.
func WithObserver(obs Observer) Option {
	return func(o *options) { o.observers = append(o.observers, obs) }
}

// Run carries out a whole run, from the prompt to the model's final answer. The
// tools offered to the model are those in the registry; cfg.Tools is ignored.
//
// Model calls that fail for a reason that may go away are repeated, see
// WithRetry. A run stopped by a limit returns ErrMaxTurns or ErrBudget, which
// errors.Is can match. To limit the time a run takes, give ctx a deadline. The
// Result is never nil, even with an error.
func Run(ctx context.Context, cfg core.Config, p provider.Provider, tools *tool.Registry, prompt string, opts ...Option) (*Result, error) {
	o := options{outputCap: DefaultOutputCap, clock: retry.RealClock{}, tracer: noop.NewTracerProvider().Tracer("")}
	for _, opt := range opts {
		opt(&o)
	}
	cfg.Tools = tools.Specs()
	observer := &serialObserver{observers: o.observers}
	r := &run{
		options:  o,
		cfg:      cfg,
		provider: p,
		observer: observer,
		tools:    &toolRunner{tools: tools, observer: observer, tracer: o.tracer, outputCap: o.outputCap},
	}
	ctx, span := r.startRunSpan(ctx)
	res, err := r.loop(ctx, prompt)
	setUsage(span, res.Usage, res.Stop)
	endSpan(span, err)
	observer.OnEvent(Done{Result: res, Err: err})
	return res, err
}

// run is a run in progress.
type run struct {
	options
	cfg      core.Config
	provider provider.Provider
	observer Observer
	tools    *toolRunner

	state      core.State
	transcript []provider.Message
	stop       provider.StopReason
}

func (r *run) result() *Result {
	return &Result{Messages: r.transcript, Usage: r.state.Usage, Stop: r.stop}
}

func (r *run) loop(ctx context.Context, prompt string) (*Result, error) {
	var input core.Input = core.Start{Prompt: prompt}
	// A turn is a model call and the tools it asks for.
	turnCtx, turn := ctx, trace.SpanFromContext(context.Background())
	defer func() { turn.End() }()
	for {
		next, effect, err := core.Next(r.cfg, r.state, input)
		if err != nil {
			return r.result(), err
		}
		r.state = next
		r.addMessages(input)
		if r.onEffect != nil {
			r.onEffect(effect)
		}

		if _, ok := effect.(core.RunTools); !ok {
			turn.End()
		}

		switch effect := effect.(type) {
		case core.CallModel:
			turnCtx, turn = r.startTurnSpan(ctx)
			r.observer.OnEvent(TurnStart{Turn: r.state.Turn + 1})
			reply, wasted, err := r.call(turnCtx, effect.Request, r.observer)
			if err != nil {
				failSpan(turn, errorType(err))
				return r.result(), fmt.Errorf("agent: model call %d: %w", r.state.Turn+1, err)
			}
			r.stop = reply.Stop
			input = core.ModelResult{Message: reply.Message, Usage: reply.Usage, Stop: reply.Stop, Wasted: wasted}
		case core.RunTools:
			input = core.ToolResults{Results: r.tools.run(turnCtx, effect.Calls)}
		case core.Compact:
			// The summary is not part of the answer, so its text is not reported
			// as if it were.
			reply, wasted, err := r.call(ctx, effect.Request, ObserverFunc(func(Event) {}))
			if err != nil {
				return r.result(), fmt.Errorf("agent: summarizing after turn %d: %w", r.state.Turn, err)
			}
			summary := summaryText(reply)
			r.observer.OnEvent(Compaction{Summary: summary})
			input = core.Compacted{Summary: summary, Usage: reply.Usage.Add(wasted)}
		case core.Done:
			return r.finish(ctx, effect)
		default:
			return r.result(), fmt.Errorf("agent: cannot carry out %T", effect)
		}
	}
}

func (r *run) finish(ctx context.Context, done core.Done) (*Result, error) {
	res := r.result()
	// Cancelling during the last allowed turn also reaches the limit, but the
	// cancellation is what ended the run.
	if err := ctx.Err(); err != nil && done.Reason != core.Completed {
		return res, fmt.Errorf("agent: %w", err)
	}
	res.Final, res.Reason = done.Final, done.Reason
	switch done.Reason {
	case core.MaxTurns:
		return res, ErrMaxTurns
	case core.Budget:
		return res, fmt.Errorf("%w after %d input tokens, %d output tokens and %d tool calls",
			ErrBudget, res.Usage.ContextTokens(), res.Usage.Output, r.state.ToolCalls)
	default:
		return res, nil
	}
}

// call makes a model call and also returns what its failed attempts used. If
// all of them fail, it adds that to the usage of the run itself.
func (r *run) call(ctx context.Context, req provider.Request, obs Observer) (reply provider.Reply, wasted provider.Usage, err error) {
	ctx, span := r.startModelSpan(ctx, req)
	defer func() {
		setUsage(span, reply.Usage.Add(wasted), reply.Stop)
		endSpan(span, err)
	}()
	// An attempt covers the whole reply, so one that fails halfway leaves nothing
	// behind but its usage.
	reply, err = retry.Do(ctx, r.retry, r.clock,
		func(f retry.Failure) {
			addRetry(span, f)
			r.observer.OnEvent(Retry(f))
		},
		func() (provider.Reply, error) {
			reply, err := callModel(ctx, r.provider, req, obs)
			wasted = wasted.Add(reply.Wasted)
			if err != nil {
				wasted = wasted.Add(reply.Usage)
			}
			return reply, err
		})
	if err != nil {
		r.state.Usage = r.state.Usage.Add(wasted)
	}
	return reply, wasted, err
}

// addMessages adds to the transcript what the last step added to the
// conversation: the reply that went in, and the user message that core made.
// Compaction changes only older messages, so the new ones are always whole.
func (r *run) addMessages(input core.Input) {
	added := func(m provider.Message) {
		r.transcript = append(r.transcript, m)
		r.observer.OnEvent(MessageAdded{Message: m})
	}
	switch input := input.(type) {
	case core.ModelResult:
		added(input.Message)
	case core.Compacted:
		return
	}
	if last := r.state.Messages[len(r.state.Messages)-1]; last.Role == provider.RoleUser {
		added(last)
	}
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
