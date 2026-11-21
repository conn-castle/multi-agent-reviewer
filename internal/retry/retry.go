// Package retry provides bounded operation retries. Callers own replay safety
// and error classification; this package never decides whether a write is safe.
package retry

import (
	"context"
	"log/slog"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

// Attempts is the most attempts Do makes.
const Attempts = 3

// Do makes at most Attempts attempts with one- and two-second delays. Failures are
// logged as typed causes.
func Do(ctx context.Context, operation string, run func() error, transient func(error) bool) error {
	return DoAttempts(ctx, operation, func(bool) error { return run() }, transient)
}

// DoAttempts is Do for an operation that reports its own failures differently
// when Do can still repeat it: run receives final=true on the last attempt.
// A failure of a non-final attempt is repeated only when transient matches it
// and ctx is still live.
func DoAttempts(ctx context.Context, operation string, run func(final bool) error, transient func(error) bool) error {
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		started := time.Now()
		err := run(attempt == Attempts)
		if err == nil {
			if attempt > 1 {
				slog.InfoContext(ctx, "operation_recovered", "operation", operation, "attempt", attempt)
			}
			return nil
		}
		again := attempt < Attempts && ctx.Err() == nil && transient(err)
		delay := time.Duration(0)
		if again {
			delay = time.Duration(attempt) * time.Second
		}
		slog.WarnContext(ctx, "operation_failed", "operation", operation, "attempt", attempt, "elapsed_ms", time.Since(started).Milliseconds(), "retry", again, "retry_delay_ms", delay.Milliseconds(), logctx.CauseOf(err).Attr())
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
