package tool_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/syedshariq-a/harness/tool"
)

type filter struct {
	Name string `json:"name"`
	Max  *int   `json:"max,omitempty"`
}

type input struct {
	Query   string             `json:"query" desc:"what to look for"`
	Limit   int                `json:"limit,omitempty"`
	Ratio   float64            `json:"ratio,omitzero"`
	Filters []filter           `json:"filters,omitempty"`
	Weights map[string]float64 `json:"weights,omitempty"`
	Skipped func()             `json:"-"`
	Plain   bool               `json:",omitempty"`
}

func echo(_ context.Context, in input) (input, error) { return in, nil }

func TestSchema(t *testing.T) {
	spec := tool.New("find", "Finds things.", echo, tool.WithConcurrency(tool.Safe), tool.WithTimeout(time.Second)).Spec()
	if spec.Name != "find" || spec.Description != "Finds things." || spec.Concurrency != tool.Safe || spec.Timeout != time.Second {
		t.Errorf("got %+v", spec)
	}
	const want = `{
		"type": "object", "additionalProperties": false, "required": ["query"],
		"properties": {
			"query": {"type": "string", "description": "what to look for"},
			"limit": {"type": "integer"},
			"ratio": {"type": "number"},
			"filters": {"type": "array", "items": {
				"type": "object", "additionalProperties": false, "required": ["name"],
				"properties": {"name": {"type": "string"}, "max": {"type": "integer"}}
			}},
			"weights": {"type": "object", "additionalProperties": {"type": "number"}},
			"Plain": {"type": "boolean"}
		}
	}`
	var got, wanted any
	if err := json.Unmarshal(spec.InputSchema, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &wanted); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, wanted) {
		t.Errorf("schema is %s", spec.InputSchema)
	}

	empty := tool.New("now", "", func(context.Context, struct{}) (string, error) { return "", nil }).Spec()
	if got := string(empty.InputSchema); got != `{"type":"object","additionalProperties":false}` {
		t.Errorf("schema without fields is %s", got)
	}
	if empty.Concurrency != tool.Exclusive {
		t.Error("tools are not Exclusive by default")
	}
}

func TestInputIsChecked(t *testing.T) {
	find := tool.New("find", "", echo)
	for in, want := range map[string]string{
		`{"query":`:                 "", // the wording is up to encoding/json
		`{"query":1}`:               "",
		`{"query":"a","limit":1.5}`: "",
		`{"query":["a"]}`:           "",
		`{"query":{"a":1}}`:         "",
		`null`:                      "must be a JSON object",
		`["a"]`:                     "must be a JSON object",
		`{}`:                        "query is required",
		`{"query":null}`:            "query must not be null",
		`{"Query":"a"}`:             "query is required",
		`{"query":"a","LIMIT":1}`:   "LIMIT is not a known field",
		`{"query":"a","filters":[{"name":"a"},{}]}`:    "filters[1].name is required",
		`{"query":"a","filters":[null]}`:               "filters[0] must not be null",
		`{"query":"a","weights":{"a":null}}`:           "weights.a must not be null",
		`{"query":"a","filters":[{"name":"a","x":1}]}`: "filters[0].x is not a known field",
	} {
		_, err := find.Call(t.Context(), json.RawMessage(in))
		if err == nil || !strings.HasPrefix(err.Error(), "invalid input: ") || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got error %v, want %q", in, err, want)
		}
	}
	for _, in := range []string{
		`{"query":"a"}`,
		`{"query":"a","limit":null,"filters":null,"weights":null}`,
		` {"query":"","limit":2,"filters":[{"name":"a","max":null}],"weights":{"b":1},"Plain":true} `,
	} {
		if _, err := find.Call(t.Context(), json.RawMessage(in)); err != nil {
			t.Errorf("%s: %v", in, err)
		}
	}
}

func TestOutput(t *testing.T) {
	type word string
	call := func(tl tool.Tool) string {
		t.Helper()
		res, err := tl.Call(t.Context(), json.RawMessage(`{}`))
		if err != nil || res.IsError {
			t.Fatalf("got %+v, %v", res, err)
		}
		return res.Content
	}
	if got := call(tool.New("a", "", func(context.Context, struct{}) (word, error) { return "a <b>\n", nil })); got != "a <b>\n" {
		t.Errorf("string came out as %q", got)
	}
	if got := call(tool.New("a", "", func(context.Context, struct{}) ([]string, error) { return []string{"<&>"}, nil })); got != `["<&>"]` {
		t.Errorf("list came out as %q", got)
	}

	boom := errors.New("boom")
	failing := tool.New("a", "", func(context.Context, struct{}) (string, error) { return "partial", boom })
	if res, err := failing.Call(t.Context(), json.RawMessage(`{}`)); !errors.Is(err, boom) || res.Content != "" {
		t.Errorf("got %+v, %v", res, err)
	}
}

type recursive struct {
	Next *recursive `json:"next,omitempty"`
}

func define[In any]() {
	tool.New("bad", "", func(context.Context, In) (string, error) { return "", nil })
}

func TestUnsupportedInputPanics(t *testing.T) {
	for name, f := range map[string]func(){
		"not a struct": define[string],
		"pointer":      define[*input],
		"interface":    define[struct{ A any }],
		"channel":      define[struct{ A chan int }],
		"bytes":        define[struct{ A []byte }],
		"time":         define[struct{ A time.Time }],
		"raw JSON":     define[struct{ A json.RawMessage }],
		"map keys":     define[struct{ A map[int]string }],
		"embedded":     define[struct{ filter }],
		"itself":       define[recursive],
		"string option": define[struct {
			A int `json:"a,string"`
		}],
		"same name": define[struct {
			A int `json:"B"`
			B int
		}],
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", name)
				}
			}()
			f()
		}()
	}
}
