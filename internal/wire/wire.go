// Package wire holds the rules that every HTTP adapter has to follow in the
// same way, so that a run does not behave differently from one provider to the
// next.
package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/syedshariq-a/harness/provider"
)

// NewHTTPClient returns a client that does not follow redirects: net/http could
// pass the API key on to another host.
func NewHTTPClient() *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// ConnectionError marks err as retryable, unless the caller gave up.
func ConnectionError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return err
	}
	return fmt.Errorf("%w: %w", provider.ErrRetryable, err)
}

// Retryable reports whether a failure with this HTTP status may go away. Status
// 0 stands for an error in the middle of a stream.
func Retryable(status int) bool {
	switch status {
	case 0, http.StatusRequestTimeout, http.StatusConflict, http.StatusTooManyRequests:
		return true
	}
	return status >= 500
}

// AskedNotToRetry reports whether the server ruled out another attempt.
func AskedNotToRetry(h http.Header) bool { return h.Get("X-Should-Retry") == "false" }

// RetryAfter reads a retry-after header. It ignores dates, which these APIs do
// not send, and anything else that is not a sensible number of seconds.
func RetryAfter(h http.Header) time.Duration {
	seconds, err := strconv.ParseInt(h.Get("Retry-After"), 10, 32)
	if err != nil || seconds < 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

// InputObject returns the input of a tool call if it is a JSON object, which is
// all that servers take. Otherwise it wraps the text the model wrote, so that
// the model can see its mistake.
func InputObject(input json.RawMessage) json.RawMessage {
	if json.Valid(input) && bytes.HasPrefix(bytes.TrimLeft(input, " \t\r\n"), []byte("{")) {
		return input
	}
	wrapped, err := json.Marshal(map[string]string{"invalid_input": string(input)})
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return wrapped
}

// Schema returns the input schema of a tool, or that of any object if the tool
// has none.
func Schema(t provider.ToolSpec) json.RawMessage {
	if len(t.InputSchema) == 0 {
		return json.RawMessage(`{"type":"object"}`)
	}
	return t.InputSchema
}
