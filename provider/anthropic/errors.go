package anthropic

import (
	"errors"
	"fmt"
	"time"

	"github.com/hellosyed/harness/internal/wire"
	"github.com/hellosyed/harness/provider"
)

// ErrRefused reports that the model declined the request.
var ErrRefused = errors.New("anthropic: the model declined the request")

// Error is a failure reported by the API.
type Error struct {
	Status  int    // HTTP status, or 0 for an error in the middle of a stream
	Type    string // such as overloaded_error
	Message string

	final bool          // the API asked not to retry
	wait  time.Duration // how long the API asked to wait
}

func (e *Error) Error() string {
	where := "error during the stream"
	if e.Status != 0 {
		where = fmt.Sprintf("HTTP %d", e.Status)
	}
	return fmt.Sprintf("anthropic: %s: %s: %s", where, e.Type, e.Message)
}

// Is makes errors that may go away match provider.ErrRetryable.
func (e *Error) Is(target error) bool {
	return target == provider.ErrRetryable && !e.final && wire.Retryable(e.Status)
}

// ErrorType returns the kind of error, for use in traces.
func (e *Error) ErrorType() string { return e.Type }

// RetryAfter returns how long the API asked to wait before the next attempt, or
// 0 if it did not say.
func (e *Error) RetryAfter() time.Duration { return e.wait }
