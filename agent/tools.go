package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"

	"github.com/hellosyed/harness/provider"
	"github.com/hellosyed/harness/tool"
)

const (
	// defaultToolTimeout applies to tools that set none, so that no tool can
	// hang a run.
	defaultToolTimeout = 2 * time.Minute

	// toolGrace is how long a tool may take to return after its context is
	// done. After that the run goes on without it.
	toolGrace = time.Second
)

// toolRunner runs the tool calls of one run.
type toolRunner struct {
	tools     *tool.Registry
	observer  Observer
	tracer    trace.Tracer
	outputCap int

	// Calls in progress. Between batches these count tools that did not stop
	// when told to and were left behind.
	safe, exclusive atomic.Int32
}

// run gives each call exactly one result, in the order of the calls. Safe tools
// run first and together, then Exclusive tools one at a time.
func (r *toolRunner) run(ctx context.Context, calls []provider.ToolCall) []provider.ToolResult {
	results := make([]provider.ToolResult, len(calls))
	var together, alone []int
	for i, call := range calls {
		if t, ok := r.tools.Get(call.Name); ok && t.Spec().Concurrency != tool.Safe {
			alone = append(alone, i)
		} else {
			together = append(together, i)
			r.observer.OnEvent(ToolStart{Call: call})
		}
	}
	var group errgroup.Group
	for _, i := range together {
		group.Go(func() error {
			results[i] = r.call(ctx, calls[i])
			return nil // a failure is a result, and must not stop the others
		})
	}
	_ = group.Wait()
	for _, i := range alone {
		r.observer.OnEvent(ToolStart{Call: calls[i]})
		results[i] = r.call(ctx, calls[i])
	}
	return results
}

func (r *toolRunner) call(ctx context.Context, call provider.ToolCall) provider.ToolResult {
	ctx, span := r.startToolSpan(ctx, call)
	defer span.End()
	res, err := r.try(ctx, call)
	if err != nil {
		res = tool.Result{Content: err.Error(), IsError: true}
	}
	result := provider.ToolResult{
		CallID:  call.ID,
		Content: limit(res.Content, r.outputCap),
		IsError: res.IsError,
	}
	if res.IsError {
		kind := "tool_error"
		if known := errorType(err); known != otherError {
			kind = known
		}
		failSpan(span, kind)
	}
	r.observer.OnEvent(ToolEnd{Call: call, Result: result})
	return result
}

func (r *toolRunner) try(ctx context.Context, call provider.ToolCall) (tool.Result, error) {
	t, ok := r.tools.Get(call.Name)
	if !ok {
		return tool.Result{}, fmt.Errorf("unknown tool %q", call.Name)
	}
	if !json.Valid(call.Input) {
		return tool.Result{}, errors.New("invalid input: not valid JSON")
	}
	if err := ctx.Err(); err != nil {
		return tool.Result{}, fmt.Errorf("not run: %w", err)
	}

	// A tool that was left behind may still be at work, so whatever must not
	// overlap with it cannot run. Waiting for it could take forever.
	running := &r.safe
	blocked := r.exclusive.Load() > 0
	if t.Spec().Concurrency != tool.Safe {
		running = &r.exclusive
		blocked = blocked || r.safe.Load() > 0
	}
	if blocked {
		return tool.Result{}, errors.New("not run: an earlier tool call did not stop in time and may still be running")
	}

	timeout := t.Spec().Timeout
	if timeout <= 0 {
		timeout = defaultToolTimeout
	}
	toolCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	type outcome struct {
		res tool.Result
		err error
	}
	done := make(chan outcome, 1) // so that a late tool does not block
	running.Add(1)
	go func() {
		// This stays if the tool ends its goroutine without returning.
		out := outcome{err: errors.New("the tool stopped without a result")}
		defer func() {
			if p := recover(); p != nil {
				out = outcome{err: fmt.Errorf("the tool panicked: %v", p)}
			}
			running.Add(-1)
			done <- out
		}()
		// The input belongs to the transcript, so the tool gets its own copy.
		out.res, out.err = t.Call(toolCtx, slices.Clone(call.Input))
	}()

	select {
	case out := <-done:
		if out.err != nil && ctx.Err() == nil && errors.Is(out.err, context.DeadlineExceeded) && toolCtx.Err() != nil {
			return tool.Result{}, timeoutError(timeout)
		}
		return out.res, out.err
	case <-toolCtx.Done():
	}

	grace := time.NewTimer(toolGrace)
	defer grace.Stop()
	select {
	case out := <-done:
		// It may have finished its work just in time.
		if out.err == nil {
			return out.res, nil
		}
	case <-grace.C:
	}
	if err := ctx.Err(); err != nil {
		return tool.Result{}, fmt.Errorf("stopped: %w", err)
	}
	return tool.Result{}, timeoutError(timeout)
}

type timeoutError time.Duration

func (e timeoutError) Error() string   { return fmt.Sprintf("timed out after %v", time.Duration(e)) }
func (timeoutError) ErrorType() string { return "timeout" }

// limit cuts s to at most n bytes and notes how much is missing. It also
// replaces invalid UTF-8: tools can return any bytes, but a transcript is
// stored as JSON.
func limit(s string, n int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	n = max(n, 0)
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return fmt.Sprintf("%s\n[truncated: %d of %d bytes cut]", s[:n], len(s)-n, len(s))
}
