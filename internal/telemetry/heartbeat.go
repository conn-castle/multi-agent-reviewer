package telemetry

import (
	"context"
	"log/slog"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/stageprogress"
)

// LogHeartbeat writes one command-owned heartbeat from cached observations.
func LogHeartbeat(ctx context.Context, progress *stageprogress.Progress, sequence uint64) {
	level := slog.LevelDebug
	attrs := []slog.Attr{slog.Uint64("sequence", sequence)}
	if stageprogress.NativeReview(ctx) == progress || progress.LogAgentHeartbeats {
		level = slog.LevelInfo
		attrs = append(attrs, slog.Uint64("agent_output_bytes", progress.AgentOutputBytes.Load()),
			slog.Int64("elapsed_ms", time.Since(progress.Started).Milliseconds()))
		if phase := progress.Phase.Load(); phase != nil {
			attrs = append(attrs, slog.String("phase", *phase))
		}
	} else if bytes := progress.AgentOutputBytes.Load(); bytes > 0 {
		attrs = append(attrs, slog.Uint64("agent_output_bytes", bytes))
	}
	if part := progress.Part.Load(); part != nil {
		attrs = append(attrs, slog.String("part", *part))
	}
	if sample := progress.Resources.Load(); sample != nil && time.Since(sample.Accepted) <= taskResourceFreshness {
		attrs = append(attrs, slog.Uint64("memory_bytes", sample.MemoryBytes))
		if sample.CPUPercent != nil {
			attrs = append(attrs, slog.Float64("cpu_percent", *sample.CPUPercent))
		}
	}
	if generation := progress.Generation.Load(); generation > 0 {
		attrs = append(attrs, slog.Int64(logctx.Generation, generation))
	}
	// A sampler ARN fills in for failed startup identity reads. The process
	// logger's ARN, if available, takes precedence.
	if arn := progress.TaskARN.Load(); arn != nil {
		attrs = append(attrs, slog.String(logctx.TaskARN, *arn))
	}
	slog.LogAttrs(ctx, level, "heartbeat", attrs...)
}
