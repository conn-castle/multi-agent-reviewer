package main

import (
	"context"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"time"
)

// ExecutionContext owns all hour validation, skew handling and local ceilings.
// Stage timestamp validation stays before expired-hour checking, as before.
func originalContext(ctx context.Context, input preparationInput) (context.Context, context.CancelFunc, error) {
	if input.StageStartedAt.After(time.Now().Add(cloudstage.ExecutionClockSkewAllowance)) {
		return ctx, func() {}, failure.New("original stage start timestamp exceeds the five-second clock skew allowance; verify the stage timestamp and clock synchronization")
	}
	bounded, cancel, err := cloudstage.ExecutionContext(ctx, input.ExecutionDeadline)
	if reviewer.Classify(err) == reviewer.TimedOut {
		err = failure.Wrap("original review execution hour exhausted", cloudstage.ErrExecutionDeadline)
	}
	return bounded, cancel, err
}

// Select only stage/reserve limits against the already-selected execution cap.
// Preparation reserves time for workspace and diagnostic cleanup.
func stageDeadline(ctx context.Context, runtime, entered time.Time, limit, stageReserve time.Duration) (time.Time, error) {
	effective, _ := ctx.Deadline()
	cause := error(context.DeadlineExceeded)
	if original, _ := cloudstage.ExecutionBound(ctx); original.Equal(effective) {
		cause = cloudstage.ErrExecutionDeadline
	} else if effective.Before(runtime) {
		cause = cloudstage.ErrLocalExecutionCeiling
	}
	deadline := effective.Add(-5 * time.Second)
	stage := entered.Add(limit)
	if local := time.Now().Add(limit); local.Before(stage) {
		stage = local
	}
	if stage = stage.Add(-stageReserve); stage.Before(deadline) {
		deadline, cause = stage, context.DeadlineExceeded
	}
	return deadline, cause
}
