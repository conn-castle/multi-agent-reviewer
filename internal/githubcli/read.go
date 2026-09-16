package githubcli

import (
	"context"
	"log/slog"
	"time"
)

// Only REST reads are replayed. Writes may have succeeded before their response
// was lost, so their callers must reconcile instead of using this retry loop.
func (c Client) read(ctx context.Context, operation, path string, args []string) ([]byte, error) {
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		started := time.Now()
		out, err := c.invoke(ctx, args, nil)
		if err == nil {
			return out, nil
		}
		failure := requestFailure(operation, path, err, out).(*RequestError)
		retry := attempt < 3 && ctx.Err() == nil && transientReadFailure(failure)
		delay := time.Duration(0)
		if retry {
			delay = time.Duration(attempt) * time.Second
		}
		slog.WarnContext(ctx, "github_read_failed", "attempt", attempt, "elapsed_ms", time.Since(started).Milliseconds(), "retry", retry, "retry_delay_ms", delay.Milliseconds(), "diagnostic", failure.Error())
		if !retry {
			return out, err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func transientReadFailure(err *RequestError) bool {
	switch err.Transport {
	case "timeout", "dns", "connection_reset", "connection_refused":
		return true
	case "http":
		return err.Diagnostic.Status == 500 || err.Diagnostic.Status == 502 || err.Diagnostic.Status == 503 || err.Diagnostic.Status == 504
	default:
		return false
	}
}
