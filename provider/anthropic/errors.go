package anthropic

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/syedshariq-a/harness/provider"
)

// ErrRefused reports that the model declined the request.
var ErrRefused = errors.New("anthropic: the model declined the request")

// Error is a failure reported by the API.
type Error struct {
	Status  int    // HTTP status, or 0 for an error in the middle of a stream
	Type    string // such as overloaded_error
	Message string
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

func (e *Error) retryable() bool {
	switch e.Status {
	case 0, http.StatusRequestTimeout, http.StatusConflict, http.StatusTooManyRequests:
		return true
	}
	return e.Status >= 500
}
