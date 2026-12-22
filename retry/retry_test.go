package retry

import (
	"context"
	"errors"
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/syedshariq-a/harness/provider"
)

func TestWaitStaysInBounds(t *testing.T) {
	p := Policy{}.withDefaults()
	for failures, longest := range map[int]time.Duration{
		1: 500 * time.Millisecond, 2: time.Second, 4: 4 * time.Second,
		6: 16 * time.Second, 7: 30 * time.Second, 1000: 30 * time.Second,
	} {
		var most time.Duration
		least := time.Duration(math.MaxInt64)
		for range 1000 {
			d := p.wait(failures, provider.ErrRetryable)
			most, least = max(most, d), min(least, d)
		}
		// Full jitter spreads over the whole range, not just its upper end.
		if least < 0 || least > longest/10 || most > longest || most < longest*9/10 {
			t.Errorf("after %d failures the waits go from %v to %v, want 0 to %v", failures, least, most, longest)
		}
	}
	huge := Policy{Base: math.MaxInt64 - 1, Cap: math.MaxInt64}
	if d := huge.wait(9, provider.ErrRetryable); d < 0 {
		t.Errorf("wait overflowed to %v", d)
	}
}

type hint time.Duration

func (hint) Error() string                  { return "busy" }
func (hint) Is(target error) bool           { return target == provider.ErrRetryable }
func (h hint) RetryAfter() time.Duration    { return time.Duration(h) }
func ignore(Failure)                        {}
func failing(err error) func() (int, error) { return func() (int, error) { return 1, err } }

func TestRealClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		_, err := Do(t.Context(), Policy{MaxAttempts: 3}, RealClock{}, ignore, failing(hint(time.Minute)))
		if !errors.Is(err, ErrExhausted) || time.Since(start) != 2*time.Minute {
			t.Errorf("got %v after %v", err, time.Since(start))
		}
	})
}

func TestContextEndsTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start := time.Now()
		_, err := Do(ctx, Policy{}, RealClock{}, ignore, failing(hint(time.Hour)))
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, provider.ErrRetryable) {
			t.Errorf("got error %v", err)
		}
		if d := time.Since(start); d != time.Second {
			t.Errorf("returned after %v", d)
		}
	})
}

func TestNoRetryOnceTheContextHasEnded(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	calls := 0
	_, err := Do(ctx, Policy{}, RealClock{}, func(Failure) { t.Error("announced a retry") }, func() (int, error) {
		calls++
		cancel()
		return 0, provider.ErrRetryable
	})
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Errorf("got %v after %d calls", err, calls)
	}
	if err := (RealClock{}).Sleep(ctx, 0); !errors.Is(err, context.Canceled) {
		t.Errorf("sleeping with an ended context returned %v", err)
	}
}
