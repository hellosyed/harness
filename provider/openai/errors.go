package openai

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hellosyed/harness/internal/wire"
	"github.com/hellosyed/harness/provider"
)

// ErrRefused reports that the model or a content filter declined the request.
var ErrRefused = errors.New("openai: the request was declined")

// Error is a failure reported by the server.
type Error struct {
	Status  int    // HTTP status, or 0 for an error in the middle of a stream
	Type    string // such as rate_limit_error
	Code    string // such as slow_down
	Message string

	final bool          // another attempt is no use
	wait  time.Duration // how long the server asked to wait
}

// outOfCredit has the codes of 429 errors that stay until somebody pays or
// raises a limit.
var outOfCredit = []string{
	"insufficient_quota",
	"credit_balance_exhausted",
	"organization_spend_limit_exceeded",
	"project_spend_limit_exceeded",
	"api_key_spend_limit_exceeded",
	"organization_usage_limit_exceeded",
}

// newError reads the error object of a response. Servers disagree on its form:
// the code can be a string, a number or null, and some send only a string in
// place of the object.
func newError(status int, data json.RawMessage) *Error {
	e := &Error{Status: status}
	var body struct {
		Type    string          `json:"type"`
		Code    json.RawMessage `json:"code"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(data, &e.Message) != nil && json.Unmarshal(data, &body) == nil {
		e.Type, e.Message = body.Type, body.Message
		_ = json.Unmarshal(body.Code, &e.Code) // left empty unless it is a string
	}
	e.final = slices.Contains(outOfCredit, e.Code) || slices.Contains(outOfCredit, e.Type)
	return e
}

func (e *Error) Error() string {
	where := "error during the stream"
	if e.Status != 0 {
		where = fmt.Sprintf("HTTP %d", e.Status)
	}
	details := []string{"openai", where, e.Type, e.Code, e.Message}
	return strings.Join(slices.DeleteFunc(details, func(d string) bool { return d == "" }), ": ")
}

// Is makes errors that may go away match provider.ErrRetryable.
func (e *Error) Is(target error) bool {
	return target == provider.ErrRetryable && !e.final && wire.Retryable(e.Status)
}

// ErrorType returns the kind of error, for use in traces.
func (e *Error) ErrorType() string {
	switch {
	case e.Code != "":
		return e.Code
	case e.Type == "" && e.Status != 0:
		return strconv.Itoa(e.Status)
	default:
		return e.Type
	}
}

// RetryAfter returns how long the server asked to wait before the next attempt,
// or 0 if it did not say.
func (e *Error) RetryAfter() time.Duration { return e.wait }
