package main

import (
	"context"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/stageprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

var newHeartbeatTicker = func() (<-chan time.Time, func()) {
	ticker := time.NewTicker(time.Minute)
	return ticker.C, ticker.Stop
}

func runHeartbeat(ctx context.Context, progress *stageprogress.Progress, ticks <-chan time.Time, done <-chan struct{}) {
	// The stage's work context can end before its cleanup and completion.
	// Only command return stops scheduling, and it never joins this worker.
	for sequence := uint64(2); ; sequence++ {
		select {
		case <-done:
			return
		case <-ticks:
			select {
			case <-done:
				return
			default:
			}
			telemetry.LogHeartbeat(ctx, progress, sequence)
		}
	}
}
