package reviewstatus

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewrecord"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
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

type joinInstanceDiagnostic struct {
	reviewrecord.JoinInstance
	Manifest              string `json:"manifest"`
	NormalizationManifest string `json:"extraction_manifest"`
}

func (r Reporter) logJoin(ctx context.Context, execution string, req cloudstage.PrepareRequest, observation JoinObservation) error {
	decision := normalizedDecision(observation.Decision)
	level := slog.LevelInfo
	if decision != "passed" {
		level = slog.LevelError
	}
	instances := make([]joinInstanceDiagnostic, 0, len(req.Providers))
	prefix := artifacts.RunPrefix(req.RunID) + "/"
	var readErr error
	var normalizeErr error
	for n, p := range req.Providers {
		instance := reviewrecord.JoinInstance{ReviewerID: p.ReviewerKey(), Provider: p.Provider, AttemptID: p.ProviderAttemptID,
			Reconciliation: "missing", Normalization: "missing"}
		if n < len(observation.Results) {
			instance.Observe(observation.Results[n])
		}
		path := manifests.ReviewResultPath(p.Provider, p.ReviewerKey(), p.ProviderAttemptID)
		commit, err := r.readProviderResult(ctx, req.RunID, p)
		switch {
		case err == nil:
			path = commit.ManifestPath
		case errors.Is(err, stage.ErrInvalidProviderCommit):
			instance.Reconciliation, instance.Normalization = "invalid", "invalid"
			instance.InvalidReason = "invalid_review_result"
			instance.ReportError, instance.UnreconciledError = "", ""
		case !errors.Is(err, stage.ErrMissing):
			readErr = joinFailures(readErr, evidenceFailure("join evidence Review result path could not be verified", err))
		}
		normalizationPath := manifests.NormalizationAttemptPath(p.ReviewerKey(), req.ConsolidationAttemptID)
		if r.Evidence != nil {
			id := stage.NormalizationIdentity{RunID: req.RunID, ReviewerID: p.ReviewerID, Provider: p.Provider, ProviderAttemptID: p.ProviderAttemptID, ConsolidationAttemptID: req.ConsolidationAttemptID}
			_, ref, err := stage.LoadNormalizeManifest(ctx, r.Evidence, r.Bucket, id)
			switch {
			case err == nil:
				normalizationPath = ref.Path
			case errors.Is(err, stage.ErrInvalidFindingsCommit), errors.Is(err, artifacts.ErrIntegrity), errors.Is(err, artifacts.ErrSizeLimit):
				instance.Normalization = "invalid"
				if instance.InvalidReason == "" {
					instance.InvalidReason = "invalid_normalize_result"
				}
			case !errors.Is(err, stage.ErrMissing):
				normalizeErr = joinFailures(normalizeErr, evidenceFailure("join evidence Normalize result path could not be verified", err))
			}
		}
		if decision == "passed" && (instance.Reconciliation == "missing" || instance.InvalidReason != "") {
			level = slog.LevelWarn
		}
		instances = append(instances, joinInstanceDiagnostic{
			JoinInstance: instance, Manifest: prefix + path,
			NormalizationManifest: prefix + normalizationPath,
		})
	}
	slog.Log(ctx, level, "review_join", "execution_arn", execution, "run_id", req.RunID,
		"decision", decision, "expected_count", len(instances), "received_count", len(observation.Results))
	slog.DebugContext(ctx, "review_join_instances", "instances", instances)
	if readErr != nil {
		logUnretainedJoin(ctx, execution, &observation, "review_result_unverified")
	}
	if normalizeErr != nil {
		logUnretainedJoin(ctx, execution, &observation, "normalize_result_unverified")
	}
	return joinFailures(readErr, normalizeErr)
}
