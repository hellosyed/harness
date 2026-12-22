package provider

import "errors"

// ErrRetryable matches, through errors.Is, every error from a provider that may
// go away when the same request is sent again.
var ErrRetryable = errors.New("provider: retryable error")

// ErrIncompleteStream reports a stream that ended before the reply did. It
// also matches ErrRetryable.
var ErrIncompleteStream error = incompleteStreamError{}

type incompleteStreamError struct{}

func (incompleteStreamError) Error() string {
	return "provider: stream ended before the reply was complete"
}

func (incompleteStreamError) Is(target error) bool { return target == ErrRetryable }
