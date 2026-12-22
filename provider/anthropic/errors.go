package anthropic

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/syedshariq-a/harness/provider"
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
	return target == provider.ErrRetryable && e.retryable()
}

// RetryAfter returns how long the API asked to wait before the next attempt, or
// 0 if it did not say.
func (e *Error) RetryAfter() time.Duration { return e.wait }

func (e *Error) retryable() bool {
	if e.final {
		return false
	}
	switch e.Status {
	case 0, http.StatusRequestTimeout, http.StatusConflict, http.StatusTooManyRequests:
		return true
	}
	return e.Status >= 500
}

// retryAfter reads a retry-after header. It ignores dates, which the API does
// not send, and anything else that is not a sensible number of seconds.
func retryAfter(h http.Header) time.Duration {
	seconds, err := strconv.ParseInt(h.Get("Retry-After"), 10, 32)
	if err != nil || seconds < 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}
