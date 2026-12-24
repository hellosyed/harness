package agent

import (
	"context"
	"errors"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/hellosyed/harness/provider"
	"github.com/hellosyed/harness/retry"
)

const tracerName = "github.com/hellosyed/harness/agent"

// Attributes of OpenTelemetry's conventions for generative AI. They are still
// in development, so there is no stable package to take them from. See
// https://github.com/open-telemetry/semantic-conventions-genai.
const (
	operationKey    = attribute.Key("gen_ai.operation.name")
	providerKey     = attribute.Key("gen_ai.provider.name")
	modelKey        = attribute.Key("gen_ai.request.model")
	maxTokensKey    = attribute.Key("gen_ai.request.max_tokens")
	streamKey       = attribute.Key("gen_ai.request.stream")
	finishKey       = attribute.Key("gen_ai.response.finish_reasons")
	inputTokensKey  = attribute.Key("gen_ai.usage.input_tokens")
	outputTokensKey = attribute.Key("gen_ai.usage.output_tokens")
	cacheReadKey    = attribute.Key("gen_ai.usage.cache_read.input_tokens")
	cacheWriteKey   = attribute.Key("gen_ai.usage.cache_write.input_tokens")
	toolNameKey     = attribute.Key("gen_ai.tool.name")
	toolCallKey     = attribute.Key("gen_ai.tool.call.id")
	toolTypeKey     = attribute.Key("gen_ai.tool.type")
	errorTypeKey    = attribute.Key("error.type")

	turnKey    = attribute.Key("harness.turn")
	attemptKey = attribute.Key("harness.attempt")
	waitKey    = attribute.Key("harness.wait_ms")
)

// WithTracerProvider records the run as OpenTelemetry spans: one for the run,
// and within it one for each turn, model call and tool call. The spans have
// names, token counts and kinds of errors, but nothing that was said, read or
// passed to a tool.
func WithTracerProvider(tp trace.TracerProvider) Option {
	return func(o *options) { o.tracer = tp.Tracer(tracerName) }
}

func (r *run) startRunSpan(ctx context.Context) (context.Context, trace.Span) {
	return r.tracer.Start(ctx, "invoke_agent", trace.WithAttributes(
		operationKey.String("invoke_agent"), modelKey.String(r.cfg.Model)))
}

func (r *run) startTurnSpan(ctx context.Context) (context.Context, trace.Span) {
	return r.tracer.Start(ctx, "turn", trace.WithAttributes(turnKey.Int(r.state.Turn+1)))
}

func (r *run) startModelSpan(ctx context.Context, req provider.Request) (context.Context, trace.Span) {
	attrs := []attribute.KeyValue{operationKey.String("chat"), modelKey.String(req.Model), streamKey.Bool(true)}
	// Provider has no method for it, because nothing else needs the name.
	if p, ok := r.provider.(interface{ Name() string }); ok {
		attrs = append(attrs, providerKey.String(p.Name()))
	}
	if req.MaxTokens > 0 {
		attrs = append(attrs, maxTokensKey.Int(req.MaxTokens))
	}
	return r.tracer.Start(ctx, "chat "+req.Model, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attrs...))
}

func (r *toolRunner) startToolSpan(ctx context.Context, call provider.ToolCall) (context.Context, trace.Span) {
	// A name that no tool has is something the model made up.
	name := "unknown"
	if _, ok := r.tools.Get(call.Name); ok {
		name = call.Name
	}
	return r.tracer.Start(ctx, "execute_tool "+name, trace.WithAttributes(
		operationKey.String("execute_tool"), toolNameKey.String(name), toolCallKey.String(call.ID), toolTypeKey.String("function")))
}

func addRetry(span trace.Span, f retry.Failure) {
	span.AddEvent("retry", trace.WithAttributes(
		attemptKey.Int(f.Attempt), waitKey.Int64(f.Wait.Milliseconds()), errorTypeKey.String(errorType(f.Err))))
}

// setUsage records u the way the conventions want it: the cached tokens are
// part of the input.
func setUsage(span trace.Span, u provider.Usage, stop provider.StopReason) {
	span.SetAttributes(inputTokensKey.Int64(u.ContextTokens()), outputTokensKey.Int64(u.Output))
	if u.CacheRead > 0 {
		span.SetAttributes(cacheReadKey.Int64(u.CacheRead))
	}
	if u.CacheWrite > 0 {
		span.SetAttributes(cacheWriteKey.Int64(u.CacheWrite))
	}
	if stop != "" {
		span.SetAttributes(finishKey.StringSlice([]string{string(stop)}))
	}
}

// endSpan ends span and marks it as failed unless err is nil. The message of the
// error stays out of it, because it can quote what was sent.
func endSpan(span trace.Span, err error) {
	if err != nil {
		failSpan(span, errorType(err))
	}
	span.End()
}

func failSpan(span trace.Span, kind string) {
	span.SetAttributes(errorTypeKey.String(kind))
	span.SetStatus(codes.Error, "")
}

// otherError is what the conventions ask for when nothing is known.
const otherError = "_OTHER"

// errorType sorts errors into a small number of kinds.
func errorType(err error) string {
	var typed interface{ ErrorType() string }
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, ErrMaxTurns):
		return "max_turns"
	case errors.Is(err, ErrBudget):
		return "budget"
	case errors.Is(err, provider.ErrIncompleteStream):
		return "incomplete_stream"
	case errors.As(err, &typed) && typed.ErrorType() != "":
		return typed.ErrorType()
	default:
		return otherError
	}
}
