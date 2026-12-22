package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
)

// Option changes the Spec of a tool made by New.
type Option func(*Spec)

// WithConcurrency says whether calls of the tool may overlap with others.
func WithConcurrency(c Concurrency) Option {
	return func(s *Spec) { s.Concurrency = c }
}

// WithTimeout limits how long one call may take.
func WithTimeout(d time.Duration) Option {
	return func(s *Spec) { s.Timeout = d }
}

// New makes a tool from a function. The input schema comes from In, which must
// be a struct. Its fields are named by their json tags and described by their
// desc tags, and they are required unless marked omitempty or omitzero. Input
// that does not match is refused before fn is called.
//
// A string returned by fn goes to the model as it is, and any other type as
// JSON. New panics if In cannot be described, since that is a mistake in the
// program.
func New[In, Out any](name, desc string, fn func(context.Context, In) (Out, error), opts ...Option) Tool {
	t := reflect.TypeFor[In]()
	if t.Kind() != reflect.Struct {
		panic(fmt.Sprintf("tool: input of %q must be a struct, not %v", name, t))
	}
	s, err := schemaFor(t)
	if err != nil {
		panic(fmt.Sprintf("tool: input of %q: %v", name, err))
	}
	encoded, err := json.Marshal(s)
	if err != nil {
		panic(fmt.Sprintf("tool: schema of %q: %v", name, err))
	}
	spec := Spec{Name: name, Description: desc, InputSchema: encoded}
	for _, opt := range opts {
		opt(&spec)
	}
	return &typed[In, Out]{spec: spec, schema: s, fn: fn}
}

type typed[In, Out any] struct {
	spec   Spec
	schema *schema
	fn     func(context.Context, In) (Out, error)
}

func (t *typed[In, Out]) Spec() Spec { return t.spec }

func (t *typed[In, Out]) Call(ctx context.Context, input json.RawMessage) (Result, error) {
	in, err := t.decode(input)
	if err != nil {
		return Result{}, fmt.Errorf("invalid input: %w", err)
	}
	out, err := t.fn(ctx, in)
	if err != nil {
		return Result{}, err
	}
	content, err := encodeOutput(out)
	if err != nil {
		return Result{}, fmt.Errorf("cannot encode the result: %w", err)
	}
	return Result{Content: content}, nil
}

func (t *typed[In, Out]) decode(input json.RawMessage) (In, error) {
	var (
		in  In
		raw any
	)
	if err := json.Unmarshal(input, &raw); err != nil {
		return in, err
	}
	object, ok := raw.(map[string]any)
	if !ok {
		return in, errors.New("must be a JSON object")
	}
	if err := t.schema.checkObject(object, ""); err != nil {
		return in, err
	}
	return in, json.Unmarshal(input, &in)
}

func encodeOutput(out any) (string, error) {
	if v := reflect.ValueOf(out); v.Kind() == reflect.String {
		return v.String(), nil
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // models read < better than \u003c
	if err := enc.Encode(out); err != nil {
		return "", err
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}
