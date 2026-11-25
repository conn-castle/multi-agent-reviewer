package reviewstatus

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewrecord"
)

// JoinObservation is the gate's control-plane result, not native review output.
// Results holds one typed BranchResult per Map iteration. RawMessage allows
// malformed branch values to be diagnosed without logging them.
type JoinObservation struct {
	Decision string            `json:"decision"`
	Results  []json.RawMessage `json:"results"`
}

// normalizedDecision is the gate decision as retained; unknown values are invalid.
func normalizedDecision(decision string) string {
	if decision != "passed" && decision != "blocked" {
		return "invalid"
	}
	return decision
}

// logUnretainedJoin keeps the gate outcome visible when reporting stops early.
func logUnretainedJoin(ctx context.Context, arn string, observation *JoinObservation, reason string) {
	if observation == nil {
		return
	}
	attrs := []any{"execution_arn", logctx.ExecutionARN(arn), "decision", normalizedDecision(observation.Decision), "received_count", len(observation.Results), "reason", reason}
	// An out-of-scope request and a rejected canary target are refusals, not
	// failed reports.
	if reason == "outside_workflow" || reason == "canary_target_rejected" {
		slog.InfoContext(ctx, "review_join_unretained", attrs...)
		return
	}
	slog.ErrorContext(ctx, "review_join_unretained", attrs...)
}

func logJoin(ctx context.Context, execution string, req cloudstage.PrepareRequest, observation JoinObservation) {
	decision := normalizedDecision(observation.Decision)
	level := slog.LevelInfo
	if decision != "passed" {
		level = slog.LevelError
	}
	instances := make([]reviewrecord.JoinInstance, 0, len(req.Providers))
	for n, p := range req.Providers {
		instance := reviewrecord.JoinInstance{ReviewerID: p.ReviewerKey(), Provider: p.Provider, AttemptID: p.ProviderAttemptID,
			Reconciliation: "missing", Normalization: "missing"}
		if n < len(observation.Results) {
			instance.Observe(observation.Results[n])
		}
		if decision == "passed" && (instance.Reconciliation == "missing" || instance.InvalidReason != "") {
			level = slog.LevelWarn
		}
		instances = append(instances, instance)
	}
	slog.Log(ctx, level, "review_join", "execution_arn", execution, "run_id", req.RunID,
		"decision", decision, "expected_count", len(instances), "received_count", len(observation.Results))
	slog.DebugContext(ctx, "review_join_instances", "instances", instances)
}
