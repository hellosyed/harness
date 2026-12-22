// Package tool defines the tools an agent can call and the registry that holds
// them.
package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/syedshariq-a/harness/provider"
)

// Concurrency says whether calls of a tool may overlap with other calls.
type Concurrency int

const (
	// Exclusive tools run alone. It is the default, because running a tool in
	// parallel that is not made for it can do harm.
	Exclusive Concurrency = iota
	// Safe tools may run at the same time as other Safe tools.
	Safe
)

// Spec describes a tool.
type Spec struct {
	Name        string
	Description string
	InputSchema json.RawMessage
	Concurrency Concurrency
	Timeout     time.Duration // for one call; zero leaves it to the caller
}

// Result is what a tool gives back to the model.
type Result struct {
	Content string
	IsError bool
}

// Tool is something the model can call. An error from Call is reported to the
// model as a failed result and does not end the run. Call should return soon
// after ctx is done.
type Tool interface {
	Spec() Spec
	Call(ctx context.Context, input json.RawMessage) (Result, error)
}

// Registry holds the tools of a run in the order they were given. A nil
// Registry is empty.
type Registry struct {
	specs  []provider.ToolSpec
	byName map[string]entry
}

// entry keeps the Spec that the model was told about.
type entry struct {
	Tool

	spec Spec
}

func (e entry) Spec() Spec { return e.spec }

// NewRegistry returns a registry of tools, whose names must be unique.
func NewRegistry(tools ...Tool) (*Registry, error) {
	r := &Registry{byName: make(map[string]entry, len(tools))}
	for _, t := range tools {
		spec := t.Spec()
		if spec.Name == "" {
			return nil, errors.New("tool: a tool has no name")
		}
		if _, ok := r.byName[spec.Name]; ok {
			return nil, fmt.Errorf("tool: two tools are named %q", spec.Name)
		}
		r.byName[spec.Name] = entry{Tool: t, spec: spec}
		r.specs = append(r.specs, provider.ToolSpec{
			Name: spec.Name, Description: spec.Description, InputSchema: spec.InputSchema,
		})
	}
	return r, nil
}

// Get returns the tool with the given name.
func (r *Registry) Get(name string) (Tool, bool) {
	if r == nil {
		return nil, false
	}
	e, ok := r.byName[name]
	if !ok {
		return nil, false
	}
	return e, true
}

// Specs returns what the model is told about the tools, in registration order.
func (r *Registry) Specs() []provider.ToolSpec {
	if r == nil {
		return nil
	}
	return append([]provider.ToolSpec(nil), r.specs...)
}
