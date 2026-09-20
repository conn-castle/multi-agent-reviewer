// Package retry provides bounded operation retries. Callers own replay safety
// and error classification; this package never decides whether a write is safe.
package retry

import (
	"context"
	"log/slog"
	"time"
)

// Do makes at most three attempts with one- and two-second delays. Errors passed
// by the operation must be safe to log (no raw subprocess output or credentials).
func Do(ctx context.Context, operation string, run func() error, transient func(error) bool) error {
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		started := time.Now()
		err := run()
		if err == nil {
			if attempt > 1 {
				slog.InfoContext(ctx, "operation_recovered", "operation", operation, "attempt", attempt)
			}
			return nil
		}
		again := attempt < 3 && ctx.Err() == nil && transient(err)
		delay := time.Duration(0)
		if again {
			delay = time.Duration(attempt) * time.Second
		}
		slog.WarnContext(ctx, "operation_failed", "operation", operation, "attempt", attempt, "elapsed_ms", time.Since(started).Milliseconds(), "retry", again, "retry_delay_ms", delay.Milliseconds(), "diagnostic", err.Error())
		if !again {
			return err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
