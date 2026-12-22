package tool_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/syedshariq-a/harness/tool"
)

type named string

func (n named) Spec() tool.Spec { return tool.Spec{Name: string(n)} }

func (named) Call(context.Context, json.RawMessage) (tool.Result, error) { return tool.Result{}, nil }

func TestRegistryKeepsOrder(t *testing.T) {
	names := []string{"z", "a", "m", "b"}
	tools := make([]tool.Tool, 0, len(names))
	for _, n := range names {
		tools = append(tools, named(n))
	}
	r, err := tool.NewRegistry(tools...)
	if err != nil {
		t.Fatal(err)
	}
	for i, spec := range r.Specs() {
		if spec.Name != names[i] {
			t.Errorf("tool %d is %q, want %q", i, spec.Name, names[i])
		}
	}
}

func TestRegistryRejectsBadNames(t *testing.T) {
	if _, err := tool.NewRegistry(named("a"), named("a")); err == nil {
		t.Error("accepted two tools with one name")
	}
	if _, err := tool.NewRegistry(named("")); err == nil {
		t.Error("accepted a tool without a name")
	}
}

func TestNilRegistryIsEmpty(t *testing.T) {
	var r *tool.Registry
	if _, ok := r.Get("a"); ok || len(r.Specs()) != 0 {
		t.Error("a nil registry has tools")
	}
}
