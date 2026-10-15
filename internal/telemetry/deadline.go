package telemetry

import (
	"context"
	"time"
)

type diagnosticDeadlineKey struct{}

// WithDiagnosticDeadline records the latest time the host can spend retaining
// timing evidence, leaving its mandatory completion work and exit reserve intact.
// It never changes the native work context's deadline. Nested bounds can only
// shorten the diagnostic budget.
func WithDiagnosticDeadline(ctx context.Context, deadline time.Time) context.Context {
	if prior, ok := ctx.Value(diagnosticDeadlineKey{}).(time.Time); ok && !deadline.Before(prior) {
		return ctx
	}
	return context.WithValue(ctx, diagnosticDeadlineKey{}, deadline)
}
