package fake_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hellosyed/harness/provider"
	"github.com/hellosyed/harness/provider/fake"
)

var turn = fake.Turn{
	Parts: []provider.Part{
		provider.Text{Text: "naïve text — with several words in it"},
		provider.Thinking{Text: "hm", Signature: "s"},
		provider.ToolCall{ID: "1", Name: "echo", Input: json.RawMessage(`{"text": "héllo there"}`)},
	},
	Usage: provider.Usage{Input: 3, Output: 4, CacheRead: 5, CacheWrite: 6},
}

func events(t *testing.T, p *fake.Provider) ([]provider.Event, error) {
	t.Helper()
	s, err := p.Stream(t.Context(), provider.Request{})
	if err != nil {
		t.Fatal(err)
	}
	var got []provider.Event
	for {
		ev, err := s.Next()
		if err != nil {
			return got, err
		}
		got = append(got, ev)
	}
}

func TestChunksAddUpToTheTurn(t *testing.T) {
	splits := map[int]bool{}
	for seed := range uint64(50) {
		p := fake.Forever(turn).WithSeed(seed)
		s, err := p.Stream(t.Context(), provider.Request{})
		if err != nil {
			t.Fatal(err)
		}
		got, err := provider.Collect(s)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Message.Parts, turn.Parts) || got.Usage != turn.Usage || got.Stop != provider.StopToolUse {
			t.Fatalf("seed %d: got %+v", seed, got)
		}

		first, _ := events(t, fake.New(turn).WithSeed(seed))
		second, _ := events(t, fake.New(turn).WithSeed(seed))
		if !reflect.DeepEqual(first, second) {
			t.Fatalf("seed %d gives two different splits", seed)
		}
		splits[len(first)] = true
	}
	if len(splits) < 2 {
		t.Error("every seed gives the same number of chunks")
	}
}

func TestInjectedError(t *testing.T) {
	boom := errors.New("boom")
	all, _ := events(t, fake.New(turn))
	for _, at := range []int{0, 1, len(all), len(all) + 10} {
		failing := turn
		failing.Err, failing.ErrAt = boom, at
		got, err := events(t, fake.New(failing))
		if want := min(at, len(all)); !errors.Is(err, boom) || len(got) != want {
			t.Errorf("at %d: got %d events and error %v", at, len(got), err)
		}
	}
}

func TestEndEarly(t *testing.T) {
	short := turn
	short.EndEarly = true
	s, err := fake.New(short).Stream(t.Context(), provider.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Collect(s); !errors.Is(err, provider.ErrIncompleteStream) {
		t.Errorf("got error %v", err)
	}
}

func TestDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := fake.Say("a")
		slow.Delay = time.Hour
		begin := time.Now()
		got, err := events(t, fake.New(slow))
		if !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
		// The end of the stream is waited for like an event.
		if want := time.Duration(len(got)+1) * time.Hour; time.Since(begin) != want {
			t.Errorf("took %v, want %v", time.Since(begin), want)
		}

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		s, err := fake.New(slow).Stream(ctx, provider.Request{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Next(); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("got error %v", err)
		}
	})
}
