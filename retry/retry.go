// Package retry repeats operations that fail for reasons that may go away.
package retry

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/syedshariq-a/harness/provider"
)

// ErrExhausted reports that every attempt failed. The error that Do returns
// also wraps the failure of the last attempt.
var ErrExhausted = errors.New("retry: no attempts left")

// Policy says how often to try and how long to wait in between. A field that is
// zero or less stands for its default, so the zero Policy is ready to use.
type Policy struct {
	MaxAttempts int           // counts the first attempt too, so 1 means no retries; default 5
	Base        time.Duration // longest wait after the first failure, doubled after each further one; default 500 ms
	Cap         time.Duration // no backoff is longer than this; default 30 s
}

func (p Policy) withDefaults() Policy {
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = 5
	}
	if p.Base <= 0 {
		p.Base = 500 * time.Millisecond
	}
	if p.Cap <= 0 {
		p.Cap = 30 * time.Second
	}
	return p
}

// wait returns how long to wait after the given number of failures, the last of
// which was err.
func (p Policy) wait(failures int, err error) time.Duration {
	var hint interface{ RetryAfter() time.Duration }
	if errors.As(err, &hint) {
		if d := hint.RetryAfter(); d > 0 {
			return d
		}
	}
	longest := min(p.Base, p.Cap)
	for i := 1; i < failures && longest < p.Cap; i++ {
		if longest > p.Cap/2 { // doubling could overflow
			longest = p.Cap
			break
		}
		longest *= 2
	}
	// Anything from zero up, so that clients that failed together do not all
	// come back together.
	return time.Duration(rand.Float64() * float64(longest)) //nolint:gosec // does not have to be secret
}

// Failure describes a failed attempt that is about to be repeated.
type Failure struct {
	Attempt int // counted from 1
	Err     error
	Wait    time.Duration // before the next attempt
}

// Do calls fn until it succeeds, fails with an error that does not match
// provider.ErrRetryable, or runs out of attempts. It calls onRetry before each
// wait.
//
// An error with a method RetryAfter() time.Duration sets the wait itself,
// however long, unless the method returns zero. If ctx ends first, Do returns
// an error that matches that of ctx.
func Do[T any](ctx context.Context, p Policy, clock Clock, onRetry func(Failure), fn func() (T, error)) (T, error) {
	var zero T
	p = p.withDefaults()
	for attempt := 1; ; attempt++ {
		v, err := fn()
		if err == nil {
			return v, nil
		}
		if !errors.Is(err, provider.ErrRetryable) {
			return zero, err
		}
		if ctx.Err() != nil {
			return zero, interrupted(ctx.Err(), err)
		}
		if attempt >= p.MaxAttempts {
			return zero, fmt.Errorf("%w after %d: %w", ErrExhausted, attempt, err)
		}
		wait := p.wait(attempt, err)
		onRetry(Failure{Attempt: attempt, Err: err, Wait: wait})
		if ctxErr := clock.Sleep(ctx, wait); ctxErr != nil {
			return zero, interrupted(ctxErr, err)
		}
	}
}

// interrupted wraps only the reason for giving up. The last failure is there to
// read, but must not make the error look retryable.
func interrupted(ctxErr, last error) error {
	return fmt.Errorf("%w while retrying after: %v", ctxErr, last) //nolint:errorlint // see above
}
