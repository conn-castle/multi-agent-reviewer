package logctx

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/credential"
)

type stopReasonKey struct{}

// HostedAuthECSStopReason is the exact ECS reason sent by hosted sign-in cleanup.
const HostedAuthECSStopReason = "hosted authentication aborted"

type stopReason struct {
	parent *stopReason
	name   string
	match  func(context.Context, error) bool
}

// WithStopReason adds a log-only matcher for an existing cancellation cause.
// The newest matching reason takes precedence.
func WithStopReason(ctx context.Context, reason string, match func(context.Context, error) bool) context.Context {
	parent, _ := ctx.Value(stopReasonKey{}).(*stopReason)
	return context.WithValue(ctx, stopReasonKey{}, &stopReason{parent, reason, match})
}

// WithStopCause associates a log reason with an error matched by errors.Is.
func WithStopCause(ctx context.Context, reason string, cause error) context.Context {
	return WithStopReason(ctx, reason, func(_ context.Context, err error) bool { return errors.Is(err, cause) })
}

// WithDeadlineStopReason attributes a plain deadline that precedes any
// parent deadline. It leaves cancellation and its cause intact.
func WithDeadlineStopReason(ctx, parent context.Context, reason string) context.Context {
	deadline, hasDeadline := ctx.Deadline()
	prior, hasPrior := parent.Deadline()
	if !hasDeadline || (hasPrior && !deadline.Before(prior)) {
		return ctx
	}
	return WithStopReason(ctx, reason, func(work context.Context, cause error) bool {
		effective, ok := work.Deadline()
		return ok && effective.Equal(deadline) && cause == context.DeadlineExceeded && context.Cause(ctx) == cause
	})
}

// StopReason returns the known origin of a cancellation, if any.
func StopReason(ctx context.Context) string {
	cause := context.Cause(ctx)
	if cause == nil {
		return ""
	}
	for binding, _ := ctx.Value(stopReasonKey{}).(*stopReason); binding != nil; binding = binding.parent {
		if binding.match(ctx, cause) {
			return binding.name
		}
	}
	return ""
}

// stopLogBound is the longest a stop waits for its log line.
const stopLogBound = 200 * time.Millisecond

// StopRequested writes a Warning for a stop with a known reason. It waits at
// most stopLogBound for the write, so a blocked log stream cannot hold a stop;
// a write still blocked then completes, if ever, after the stop proceeds.
func StopRequested(ctx context.Context, reason, target string, attrs ...slog.Attr) {
	if reason == "" {
		return
	}
	// A fresh slice: the write can outlast this call and the caller's slice.
	all := append(append(make([]slog.Attr, 0, len(attrs)+2), attrs...), slog.String("reason", reason), slog.String("target", target))
	done := make(chan struct{})
	go func() {
		defer close(done)
		slog.LogAttrs(ctx, slog.LevelWarn, "stop_requested", all...)
	}()
	bound := time.NewTimer(stopLogBound)
	defer bound.Stop()
	select {
	case <-done:
	case <-bound.C:
	}
}

// StopTaskRequested writes a task stop Warning and includes the target ARN
// when it passes the task ARN screen.
func StopTaskRequested(ctx context.Context, reason, arn string) {
	var attrs []slog.Attr
	if arn = ECSTaskARN(arn); arn != "" {
		attrs = append(attrs, slog.String("target_task_arn", arn))
	}
	StopRequested(ctx, reason, "task", attrs...)
}

var ecsTaskARN = regexp.MustCompile(`^arn:aws[a-z-]*:ecs:[a-z0-9-]+:\d{12}:task/[A-Za-z0-9_-]+/[A-Za-z0-9]+$`)

// ECSTaskARN is the screen for an ECS task ARN: it returns value when it has
// the canonical cluster-qualified task ARN shape and an empty string otherwise.
func ECSTaskARN(value string) string {
	if ecsTaskARN.MatchString(value) {
		return value
	}
	return ""
}

// LogTaskARN screens a task ARN for a new log attribute: the ECSTaskARN shape
// and no credential-shaped text. Stored-evidence validation uses ECSTaskARN.
func LogTaskARN(value string) string {
	if credential.Contains([]byte(value)) {
		return ""
	}
	return ECSTaskARN(value)
}
