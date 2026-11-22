package cloudstage

import (
	"context"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

type nativeDeadlineKey struct{}

// WithNativeDeadline carries the native-work cutoff without shortening the
// stage context.
func WithNativeDeadline(ctx context.Context, at time.Time) context.Context {
	return context.WithValue(ctx, nativeDeadlineKey{}, at)
}

// nativeWorkContext bounds native work at the cutoff. Like the native
// timeout, the bound names its stop reason only when it precedes ctx's own
// deadline; otherwise the earlier deadline binds with its own reason. Work
// that runs no agent (agent false) is not bounded.
func nativeWorkContext(ctx context.Context, agent bool) (context.Context, context.CancelFunc) {
	at, ok := ctx.Value(nativeDeadlineKey{}).(time.Time)
	if !ok || !agent {
		return ctx, func() {}
	}
	bounded, cancel := context.WithDeadline(ctx, at)
	return logctx.WithDeadlineStopReason(bounded, ctx, reviewer.ReserveStopReason), cancel
}
