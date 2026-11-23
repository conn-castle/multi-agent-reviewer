// Package stageprogress carries live observations from a single container stage.
package stageprogress

import (
	"context"
	"sync/atomic"
	"time"
)

type contextKey struct{}

type Progress struct {
	nativeReview bool

	Phase      atomic.Pointer[string]
	Part       atomic.Pointer[string]
	Generation atomic.Int64
	// AgentOutputBytes counts agent output bytes MAR has read in this step.
	AgentOutputBytes atomic.Uint64
	TaskARN          atomic.Pointer[string]
	Resources        atomic.Pointer[ResourceSample]
}

type ResourceSample struct {
	// Accepted is the task's local time when the sampler accepted the reading.
	Accepted    time.Time
	MemoryBytes uint64
	CPUPercent  *float64
}

func With(ctx context.Context, nativeReview bool) (context.Context, *Progress) {
	progress := &Progress{nativeReview: nativeReview}
	return context.WithValue(ctx, contextKey{}, progress), progress
}

func From(ctx context.Context) *Progress {
	progress, _ := ctx.Value(contextKey{}).(*Progress)
	return progress
}

// NativeReview returns an observer only for the review stage's process pipes.
// Agent Layer control commands in other stages do not count as agent output.
func NativeReview(ctx context.Context) *Progress {
	if progress := From(ctx); progress != nil && progress.nativeReview {
		return progress
	}
	return nil
}
