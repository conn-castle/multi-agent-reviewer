// Package stageprogress carries live observations from a single container stage.
package stageprogress

import (
	"context"
	"sync/atomic"
	"time"
)

type contextKey struct{}

type Progress struct {
	nativeReview       bool
	Started            time.Time
	LogAgentHeartbeats bool

	Phase      atomic.Pointer[string]
	Part       atomic.Pointer[string]
	Generation atomic.Int64
	// AgentOutputBytes counts agent output bytes MAR has read in this step.
	AgentOutputBytes atomic.Uint64
	TaskARN          atomic.Pointer[string]
	Resources        atomic.Pointer[ResourceSample]
	Summary          atomic.Pointer[ResourceSummary]
}

type ResourceSample struct {
	// Accepted is the task's local time when the sampler accepted the reading.
	Accepted    time.Time
	MemoryBytes uint64
	CPUPercent  *float64
}

func With(ctx context.Context, nativeReview bool) (context.Context, *Progress) {
	progress := &Progress{nativeReview: nativeReview, Started: time.Now()}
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

type ResourceSummary struct {
	Samples                 int      `json:"samples"`
	CPUSamples              int      `json:"cpu_samples"`
	SampleErrors            int      `json:"sample_errors"`
	PeakMemoryBytes         *uint64  `json:"peak_memory_bytes,omitempty"`
	AggregateCPUNanoseconds *float64 `json:"aggregate_cpu_nanoseconds,omitempty"`
	SampledSeconds          float64  `json:"sampled_seconds"`
	Unavailable             string   `json:"unavailable,omitempty"`
	CPUUnavailable          string   `json:"cpu_unavailable,omitempty"`
}
