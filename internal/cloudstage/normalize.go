package cloudstage

import (
	"context"
	"log/slog"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// Normalize runs one branch's normalization task after its native review. A
// committed failed native review is skipped without writing: its status is
// derived from the provider manifest. Every other outcome commits an
// Normalize result, or exits nonzero so orchestration records the failure.
func Normalize(ctx context.Context, raw []byte, host Host) (outcome Outcome, retErr error) {
	defer func() { describeStage(ctx, "extract", raw, &outcome, &retErr) }()
	ctx = telemetry.Local(ctx, "normalize", StageRunID(raw))
	telemetry.RecordMeasurements(ctx)
	host = host.defaults()
	phase := telemetry.StartStage(ctx, "decode_request")
	req, err := DecodeNormalize(raw)
	phase(err)
	if err != nil {
		return Outcome{Status: StatusStageFailed}, err
	}
	id := req.Identity()
	// Records logged under ctx (service_failure, retries) name the branch:
	// its reviewer key, provider attempt and normalization attempt.
	ctx = telemetry.Reviewer(ctx, req.Provider, id.ReviewerKey(), req.ProviderAttemptID)
	ctx = logctx.With(ctx, "normalization_attempt_id", req.ConsolidationAttemptID)
	ctx, cancel := withStageTimeout(ctx, findings.DefaultTimeout)
	defer cancel()
	phase = telemetry.StartStage(ctx, "open_store")
	store, err := host.loadStore(ctx)
	phase(err)
	if err != nil {
		ctx = logctx.With(ctx, "operation", "open_store", slog.Attr{Key: "dependency_cause", Value: logctx.CauseOf(err).Attr().Value})
		return uncommittedNormalize(req, reviewer.LaunchFailed, storeFailureMessage)
	}
	path := manifests.NormalizeResultPath(id.ReviewerKey(), id.ConsolidationAttemptID)
	prefix, err := artifacts.RunKey(req.RunID, reviewer.StepCapturePath(path))
	if err != nil {
		return uncommittedNormalize(req, reviewer.InvalidRequest, "the Normalize request has an invalid run or attempt ID")
	}
	telemetry.RecordTaskMetadata(ctx)
	started := host.Now()
	logctx.Phase(ctx, "hydrate_normalize_input")
	phase = telemetry.StartStage(ctx, "check_native_outcome")
	loaded, err := stage.LoadProviderAttempts(ctx, store, req.Bucket, req.RunID, []stage.ProviderAttemptIdentity{{Provider: req.Provider, AttemptID: req.ProviderAttemptID, ReviewerID: req.ReviewerID}})
	phase(err)
	// An unverifiable provider attempt is not a native failure: preparation
	// below reads it again, and classifies and commits a repeated failure.
	if err == nil && stage.AllProvidersFailed(loaded) {
		slog.InfoContext(ctx, "normalize_completion", "run_id", req.RunID, "reviewer_id", req.ReviewerID, "provider", req.Provider, logctx.ProviderAttemptID, req.ProviderAttemptID, "normalization_attempt_id", req.ConsolidationAttemptID, "status", "skipped", "skip_reason", manifests.NormalizationSkippedNativeFailure)
		return Outcome{Status: StatusNoop, Provider: req.Provider, Classification: string(manifests.NormalizationSkippedNativeFailure)}, nil
	}
	phase = telemetry.StartStage(ctx, "prepare_normalize")
	work, err := stage.PrepareLoadedNormalization(ctx, store, req.Bucket, id, loaded)
	phase(err)
	if err != nil {
		return commitNormalize(ctx, host, store, req, work, started, findings.PipelineResult{}, nil, err)
	}
	if req.Agent != "" && req.Agent != work.Agent {
		return commitNormalize(ctx, host, store, req, work, started, findings.PipelineResult{}, nil, reviewerClass(work.Agent, reviewer.InvalidRequest, "selection", "Normalize was started for a provider that does not match the settings saved for this run"))
	}
	if req.Fixture && req.ProductOutcome == "extraction_usage_limit" {
		return commitNormalize(ctx, host, store, req, work, started, findings.PipelineResult{}, nil, reviewerClass(work.Agent, reviewer.UsageLimit, "normalize", "fixture subscription usage limit"))
	}
	capture, err := findingsStepCapture(ctx, path)
	if err != nil {
		return commitNormalize(ctx, host, store, req, work, started, findings.PipelineResult{}, nil, err)
	}
	n, workDir, cleanup, err := stageFindingsAgent(req.Fixture, "normalize", reviewer.EvidenceConfig{Sealed: &reviewer.SealedCaptureConfig{Step: capture}, Store: store, Bucket: req.Bucket, Prefix: prefix, Provider: work.Agent, Model: work.Model, Reasoning: work.Reasoning, Operation: string(findings.OpNormalize), RunID: req.RunID, ReviewerID: id.ReviewerKey(), AttemptID: req.ProviderAttemptID, ConsolidationAttemptID: req.ConsolidationAttemptID})
	if err != nil {
		return commitNormalize(ctx, host, store, req, work, started, findings.PipelineResult{}, nil, err)
	}
	defer cleanup()
	logctx.Phase(ctx, "launch_normalizer", "model_provider", work.Agent)
	phase = telemetry.StartStage(ctx, "normalize_source")
	nativeCtx, stopWork := nativeWorkContext(ctx, !req.Fixture)
	defer stopWork()
	result, runErr := findings.RunNormalize(ctx, n, findings.PipelineWork{
		NativeWork: nativeCtx, Agent: work.Agent, Model: work.Model, Reasoning: work.Reasoning,
		WorkDir: workDir, RunID: req.RunID, ConsolidationAttemptID: req.ConsolidationAttemptID,
	}, work.Source)
	phase(runErr)
	ended := ctx.Err() != nil
	stopWork()
	out, err := commitNormalize(ctx, host, store, req, work, started, result, capture, runErr)
	if ended {
		level := slog.LevelWarn
		if err != nil {
			level = slog.LevelError
		}
		logEndedDeadline(ctx, level, "run_id", req.RunID, "reviewer_id", req.ReviewerID, "provider", req.Provider, logctx.ProviderAttemptID, req.ProviderAttemptID, "normalization_attempt_id", req.ConsolidationAttemptID)
	}
	return out, err
}

func commitNormalize(ctx context.Context, host Host, store artifacts.Store, req NormalizeRequest, work stage.NormalizationWork, started time.Time, result findings.PipelineResult, capture *reviewer.StepCapture, runErr error) (Outcome, error) {
	sealed := capture.Finish(runErr)
	if err := reviewer.TerminateContainerNative(); err != nil {
		return Outcome{Status: StatusStageFailed}, err
	}
	logctx.Phase(ctx, "commit_normalize_evidence")
	finish := telemetry.MarkPart(ctx, "commit_normalize")
	defer finish()
	committed := stage.CommitNormalization(ctx, stage.NormalizationCommit{Store: store, Now: host.Now, Work: work, Started: started, Result: result, Capture: sealed, RunErr: runErr})
	manifest := committed.Manifest
	captureStatus, gap := "not_started", ""
	if e := manifest.ExecutionEvidence; e != nil {
		captureStatus, gap = "complete", e.Gap
		if !e.Complete {
			captureStatus = "incomplete"
		}
	}
	if committed.Status != manifests.NormalizationRecorded || captureStatus == "incomplete" {
		level := slog.LevelWarn
		if !stage.NormalizationCommitted(committed) || captureStatus == "incomplete" {
			level = slog.LevelError
		}
		failurePhase := withFailureDetail(Outcome{Phase: "commit_normalize"}, committed.Err).Phase
		slog.Log(ctx, level, "normalize_completion", "run_id", req.RunID, "provider", req.Provider, "reviewer_id", req.ReviewerID, logctx.ProviderAttemptID, req.ProviderAttemptID, "normalization_attempt_id", req.ConsolidationAttemptID,
			"committed", stage.NormalizationCommitted(committed), "status", committed.Status, "classification", manifest.Classification, "phase", failurePhase, "diagnostic", reviewer.FailureMessage(committed.Err),
			"call_count", len(result.Log), "finding_count", len(committed.Findings), "evidence_status", captureStatus, "evidence_gap", gap)
	}
	if !stage.NormalizationCommitted(committed) {
		out := Outcome{Status: StatusStageFailed, Provider: req.Provider, Classification: manifest.Classification}
		if committed.Err != nil {
			return out, committed.Err
		}
		agent := work.Agent
		if agent == "" {
			agent = req.Agent
		}
		return out, reviewerClass(agent, stage.ClassificationArtifactTransfer, "manifest", "MAR could not save the Normalize result to S3; check S3 access")
	}
	out := Outcome{Status: StatusRecorded, Provider: req.Provider, Classification: manifest.Classification}
	return withFailureDetail(out, committed.Err), nil
}

func uncommittedNormalize(req NormalizeRequest, class reviewer.Classification, message string) (Outcome, error) {
	out := Outcome{Status: StatusStageFailed, Provider: req.Provider, Classification: string(class)}
	return out, reviewerClass(req.Agent, class, "launch", message)
}
