package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/hellosyed/harness/agent/core"
	"github.com/hellosyed/harness/provider"
	"github.com/hellosyed/harness/provider/fake"
	"github.com/hellosyed/harness/tool"
)

type numbered struct {
	N int `json:"n,omitempty"`
}

func numberedTool(name string, c tool.Concurrency, fn func(context.Context, int) (string, error), opts ...tool.Option) tool.Tool {
	return tool.New(name, "", func(ctx context.Context, in numbered) (string, error) { return fn(ctx, in.N) },
		append(opts, tool.WithConcurrency(c))...)
}

// runBatch has the model make the calls in one reply. Each call is the name of
// a tool, and gets its position as input. It returns the results in the order
// in which they reached the transcript.
func runBatch(t *testing.T, tools []tool.Tool, opts []Option, names ...string) []provider.ToolResult {
	t.Helper()
	calls := make([]provider.ToolCall, len(names))
	for i, name := range names {
		calls[i] = provider.ToolCall{ID: strconv.Itoa(i), Name: name, Input: json.RawMessage(fmt.Sprintf(`{"n":%d}`, i))}
	}
	res, err := Run(t.Context(), core.Config{}, fake.New(fake.Call(calls...), fake.Say("ok")), registry(t, tools...), "go", opts...)
	if err != nil {
		t.Fatal(err)
	}
	results := make([]provider.ToolResult, len(names))
	for i, p := range res.Messages[2].Parts {
		results[i] = p.(provider.ToolResult)
		if results[i].CallID != strconv.Itoa(i) {
			t.Errorf("result %d answers call %s", i, results[i].CallID)
		}
	}
	return results
}

func TestSafeToolsOverlap(t *testing.T) {
	var barrier sync.WaitGroup
	barrier.Add(3)
	meet := numberedTool("meet", tool.Safe, func(ctx context.Context, _ int) (string, error) {
		barrier.Done()
		all := make(chan struct{})
		go func() { barrier.Wait(); close(all) }()
		select {
		case <-all:
			return "met", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}, tool.WithTimeout(time.Second))
	for i, r := range runBatch(t, []tool.Tool{meet}, nil, "meet", "meet", "meet") {
		if r.IsError || r.Content != "met" {
			t.Errorf("call %d: %+v", i, r)
		}
	}
}

func TestExclusiveNeverOverlap(t *testing.T) {
	var safe, exclusive atomic.Int32
	work := func(mine *atomic.Int32) func(context.Context, int) (string, error) {
		return func(context.Context, int) (string, error) {
			mine.Add(1)
			defer mine.Add(-1)
			for range 5 {
				if n := exclusive.Load(); n > 1 || (n == 1 && safe.Load() > 0) {
					return "", fmt.Errorf("%d exclusive and %d safe calls at once", n, safe.Load())
				}
				time.Sleep(200 * time.Microsecond)
			}
			return "alone", nil
		}
	}
	tools := []tool.Tool{
		numberedTool("s", tool.Safe, work(&safe)),
		numberedTool("x", tool.Exclusive, work(&exclusive)),
	}
	for i, r := range runBatch(t, tools, nil, "x", "s", "x", "s", "s", "x", "x") {
		if r.IsError {
			t.Errorf("call %d: %s", i, r.Content)
		}
	}
}

func TestResultOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var finished []int
		var mu sync.Mutex
		finish := func(_ context.Context, n int) (string, error) {
			time.Sleep(time.Duration(10-n) * time.Second) // later calls finish first
			mu.Lock()
			defer mu.Unlock()
			finished = append(finished, n)
			return strconv.Itoa(n), nil
		}
		tools := []tool.Tool{numberedTool("s", tool.Safe, finish), numberedTool("x", tool.Exclusive, finish)}
		for i, r := range runBatch(t, tools, nil, "x", "s", "x", "s", "s") {
			if r.Content != strconv.Itoa(i) {
				t.Errorf("result %d is %+v", i, r)
			}
		}
		if got := fmt.Sprint(finished); got != "[4 3 1 0 2]" {
			t.Errorf("calls finished in the order %s", got)
		}
	})
}

func TestToolPanicTimeoutUnknown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tools := []tool.Tool{
			numberedTool("panic", tool.Safe, func(context.Context, int) (string, error) { panic("oh no") }),
			numberedTool("exit", tool.Safe, func(context.Context, int) (string, error) { runtime.Goexit(); return "", nil }),
			numberedTool("slow", tool.Safe, func(ctx context.Context, _ int) (string, error) {
				<-ctx.Done()
				return "", ctx.Err()
			}, tool.WithTimeout(time.Minute)),
			numberedTool("no limit", tool.Exclusive, func(ctx context.Context, _ int) (string, error) {
				<-ctx.Done()
				return "", ctx.Err()
			}),
			numberedTool("just in time", tool.Safe, func(ctx context.Context, _ int) (string, error) {
				<-ctx.Done()
				return "saved", nil
			}, tool.WithTimeout(time.Minute)),
			numberedTool("fine", tool.Exclusive, func(context.Context, int) (string, error) { return "fine", nil }),
		}
		got := runBatch(t, tools, nil, "panic", "exit", "slow", "no limit", "just in time", "unknown", "fine")
		for i, want := range []string{
			"panicked: oh no", "without a result", "timed out after 1m", "timed out after 2m", "saved", `unknown tool "unknown"`, "fine",
		} {
			wantError := want != "saved" && want != "fine"
			if !strings.Contains(got[i].Content, want) || got[i].IsError != wantError {
				t.Errorf("result %d is %+v, want %q", i, got[i], want)
			}
		}
	})
}

func TestBadJSONNeverReachesTheTool(t *testing.T) {
	tl := funcTool(func(context.Context) (tool.Result, error) { return tool.Result{Content: "ran"}, nil })
	model := fake.New(fake.Call(provider.ToolCall{ID: "1", Name: "func", Input: json.RawMessage(`{"a":`)}), fake.Say("ok"))
	res, err := Run(t.Context(), core.Config{}, model, registry(t, tl), "go")
	if err != nil {
		t.Fatal(err)
	}
	if r := res.Messages[2].Parts[0].(provider.ToolResult); !r.IsError || !strings.Contains(r.Content, "not valid JSON") {
		t.Errorf("got %+v", r)
	}
}

// A tool that ignores its context cannot be stopped. The run has to go on
// without it, and must not start anything that may not overlap with it.
func TestStuckTool(t *testing.T) {
	for _, stuckIs := range []tool.Concurrency{tool.Safe, tool.Exclusive} {
		synctest.Test(t, func(t *testing.T) {
			release := make(chan struct{})
			ok := func(context.Context, int) (string, error) { return "ran", nil }
			tools := []tool.Tool{
				numberedTool("stuck", stuckIs, func(context.Context, int) (string, error) {
					<-release
					return "too late", nil
				}, tool.WithTimeout(time.Minute)),
				numberedTool("safe", tool.Safe, ok),
				numberedTool("exclusive", tool.Exclusive, ok),
				numberedTool("release", tool.Safe, func(context.Context, int) (string, error) { return "", nil }),
			}
			call := func(id, name string) provider.ToolCall {
				return provider.ToolCall{ID: id, Name: name, Input: json.RawMessage(`{}`)}
			}
			model := fake.New(
				fake.Call(call("1", "stuck"), call("2", "exclusive")),
				fake.Call(call("3", "safe"), call("4", "exclusive")),
				fake.Call(call("5", "exclusive")),
				fake.Say("ok"),
			)
			begin := time.Now()
			got := map[string]string{}
			res, err := Run(t.Context(), core.Config{}, model, registry(t, tools...), "go",
				WithObserver(ObserverFunc(func(ev Event) {
					if end, ok := ev.(ToolEnd); ok {
						got[end.Result.CallID] = end.Result.Content
						if end.Result.CallID == "4" {
							close(release)
							time.Sleep(time.Millisecond) // lets the stuck tool return
						}
					}
				})))
			if err != nil {
				t.Fatal(err)
			}
			if took := time.Since(begin); took > time.Minute+2*time.Second {
				t.Errorf("the run took %v", took)
			}
			safeResult := "ran"
			if stuckIs == tool.Exclusive {
				safeResult = "not run"
			}
			for id, want := range map[string]string{
				"1": "timed out after 1m", "2": "not run", "3": safeResult, "4": "not run", "5": "ran",
			} {
				if !strings.Contains(got[id], want) {
					t.Errorf("result %s is %q, want %q", id, got[id], want)
				}
			}
			if r := res.Messages[2].Parts[0].(provider.ToolResult); strings.Contains(r.Content, "too late") {
				t.Error("the late result reached the transcript")
			}
		})
	}
}

func TestCancelStopsRunningTools(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	wait := numberedTool("wait", tool.Safe, func(ctx context.Context, _ int) (string, error) {
		cancel()
		<-ctx.Done()
		return "", ctx.Err()
	})
	never := numberedTool("never", tool.Exclusive, func(context.Context, int) (string, error) {
		t.Error("started a tool after cancellation")
		return "", nil
	})
	model := fake.Forever(fake.Call(
		provider.ToolCall{ID: "1", Name: "wait"}, provider.ToolCall{ID: "2", Name: "never"}))
	res, err := Run(ctx, core.Config{}, model, registry(t, wait, never), "go")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("got error %v", err)
	}
	for i, p := range res.Messages[2].Parts {
		if r := p.(provider.ToolResult); !r.IsError || strings.Contains(r.Content, "timed out") {
			t.Errorf("result %d is %+v", i, r)
		}
	}
}

func TestObserverCallsDoNotOverlap(t *testing.T) {
	yield := numberedTool("yield", tool.Safe, func(context.Context, int) (string, error) { return "", nil })
	var inside atomic.Int32
	obs := ObserverFunc(func(Event) {
		if inside.Add(1) > 1 {
			t.Error("two observer calls at once")
		}
		time.Sleep(100 * time.Microsecond)
		inside.Add(-1)
	})
	runBatch(t, []tool.Tool{yield}, []Option{WithObserver(obs)}, "yield", "yield", "yield", "yield")
}

// The tools finish in reverse, yet their starts are reported in order and first.
func TestStartsAreReportedInOrder(t *testing.T) {
	var gates [3]chan struct{}
	for i := range gates {
		gates[i] = make(chan struct{})
	}
	wait := numberedTool("wait", tool.Safe, func(_ context.Context, n int) (string, error) {
		if n+1 < len(gates) {
			<-gates[n+1]
		}
		return "", nil
	})
	var got []string
	obs := ObserverFunc(func(ev Event) {
		switch ev := ev.(type) {
		case ToolStart:
			got = append(got, "start "+ev.Call.ID)
		case ToolEnd:
			got = append(got, "end "+ev.Call.ID)
			var n int
			if _, err := fmt.Sscan(ev.Call.ID, &n); err != nil {
				t.Error(err)
				return
			}
			close(gates[n])
		}
	})
	runBatch(t, []tool.Tool{wait}, []Option{WithObserver(obs)}, "wait", "wait", "wait")
	if want := []string{"start 0", "start 1", "start 2", "end 2", "end 1", "end 0"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestOutputCap(t *testing.T) {
	outputs := []string{
		strings.Repeat("a", 10),
		strings.Repeat("a", 11),
		"aaaaaaaaé…",               // the cap falls inside a character
		strings.Repeat("\xffa", 5), // grows to 20 bytes when it is made valid
	}
	big := numberedTool("big", tool.Safe, func(_ context.Context, n int) (string, error) { return outputs[n], nil })
	got := runBatch(t, []tool.Tool{big}, []Option{WithOutputCap(10)}, "big", "big", "big", "big")
	for i, want := range []string{
		"aaaaaaaaaa",
		"aaaaaaaaaa\n[truncated: 1 of 11 bytes cut]",
		"aaaaaaaaé\n[truncated: 3 of 13 bytes cut]",
		"\uFFFDa\uFFFDa\n[truncated: 12 of 20 bytes cut]",
	} {
		if !strings.HasPrefix(got[i].Content, want) || !utf8.ValidString(got[i].Content) {
			t.Errorf("result %d is %q, want %q", i, got[i].Content, want)
		}
	}

	failing := numberedTool("fail", tool.Safe, func(context.Context, int) (string, error) {
		return "", errors.New(strings.Repeat("e", 2*DefaultOutputCap))
	})
	r := runBatch(t, []tool.Tool{failing}, nil, "fail")[0]
	if !r.IsError || !strings.HasSuffix(r.Content, fmt.Sprintf("[truncated: %d of %d bytes cut]", DefaultOutputCap, 2*DefaultOutputCap)) {
		t.Errorf("default cap gives %d bytes ending in %q", len(r.Content), r.Content[len(r.Content)-50:])
	}
}
