package retry

import (
	"context"
	"time"
)

// Clock does the waiting, so that tests need not.
type Clock interface {
	// Sleep waits for d, or until ctx ends, in which case it returns the
	// error of ctx.
	Sleep(ctx context.Context, d time.Duration) error
}

// RealClock waits in real time.
type RealClock struct{}

// Sleep implements Clock.
func (RealClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
