package cloudstage

import (
	"context"
	"log/slog"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// Extract runs one branch's extraction task after its native review. A
// committed failed native review is skipped without writing: its status is
// derived from the provider manifest. Every other outcome commits an
// extraction manifest, or exits nonzero so orchestration records the failure.
func Extract(ctx context.Context, raw []byte, host Host) (outcome Outcome, retErr error) {
	defer func() { describeStage(ctx, "extract", raw, &outcome, &retErr) }()
	ctx = telemetry.Local(ctx, "extract", StageRunID(raw))
	host = host.defaults()
	phase := telemetry.StartStage(ctx, "decode_request")
	req, err := DecodeExtract(raw)
	phase(err)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	id := req.Identity()
	// Records logged under ctx (service_failure, retries) name the branch:
	// its reviewer key, provider attempt and normalization attempt.
	ctx = telemetry.Reviewer(ctx, req.Provider, id.ReviewerKey(), req.ProviderAttemptID)
	ctx = logctx.With(ctx, "normalization_attempt_id", req.NormalizationAttemptID)
	ctx, cancel := withStageTimeout(ctx, normalize.DefaultTimeout)
	defer cancel()
	phase = telemetry.StartStage(ctx, "open_store")
	store, err := host.loadStore(ctx)
	phase(err)
	if err != nil {
		ctx = logctx.With(ctx, "operation", "open_store", slog.Attr{Key: "dependency_cause", Value: logctx.CauseOf(err).Attr().Value})
		return uncommittedExtract(req, reviewer.LaunchFailed, "S3 store could not be opened")
	}
	prefix, err := artifacts.ExtractionPrefix(req.RunID, id.ReviewerKey(), req.NormalizationAttemptID)
	if err != nil {
		return uncommittedExtract(req, reviewer.InvalidRequest, "invalid extraction identity")
	}
	phase = telemetry.StartStage(ctx, "initialize_durable_timing")
	ctx, trace, err := telemetry.With(ctx, store, req.Bucket, prefix+"/timing")
	phase(err)
	if err != nil {
		out, failure := uncommittedExtract(req, reviewer.LaunchFailed, reviewer.FailureMessage(err))
		out.DiagnosticsIncomplete = true
		return out, failure
	}
	defer finishStageTrace(ctx, &outcome, &retErr, trace)
	started := host.Now()
	logctx.Phase(ctx, "hydrate_extraction_input")
	phase = telemetry.StartStage(ctx, "check_native_outcome")
	loaded, err := stage.LoadProviderAttempts(ctx, store, req.Bucket, req.RunID, []stage.ProviderAttemptIdentity{{Provider: req.Provider, AttemptID: req.ProviderAttemptID, ReviewerID: req.ReviewerID}})
	phase(err)
	// An unverifiable provider attempt is not a native failure: preparation
	// below classifies it and commits a failed extraction manifest.
	if err == nil && stage.AllProvidersFailed(loaded) {
		slog.InfoContext(ctx, "extraction_completion", "run_id", req.RunID, "reviewer_id", req.ReviewerID, "provider", req.Provider, logctx.ProviderAttemptID, req.ProviderAttemptID, "normalization_attempt_id", req.NormalizationAttemptID, "status", "skipped", "skip_reason", manifests.ExtractionSkippedNativeFailure)
		return Outcome{Status: StatusNoop, Provider: req.Provider, Classification: string(manifests.ExtractionSkippedNativeFailure)}, nil
	}
	phase = telemetry.StartStage(ctx, "prepare_extraction")
	work, err := stage.PrepareExtraction(ctx, store, req.Bucket, id)
	phase(err)
	if err != nil {
		return commitExtract(ctx, host, store, req, work, started, normalize.PipelineResult{}, err)
	}
	if req.Agent != "" && req.Agent != work.Agent {
		return commitExtract(ctx, host, store, req, work, started, normalize.PipelineResult{}, reviewerClass(work.Agent, reviewer.InvalidRequest, "selection", "scheduled normalization agent differs from frozen run settings"))
	}
	if req.Fixture && req.ProductOutcome == "extraction_usage_limit" {
		return commitExtract(ctx, host, store, req, work, started, normalize.PipelineResult{}, reviewerClass(work.Agent, reviewer.UsageLimit, "extract", "fixture subscription usage limit"))
	}
	n, workDir, cleanup, err := stageNormalizer(req.Fixture, "extraction", reviewer.EvidenceConfig{Store: store, Bucket: req.Bucket, Prefix: prefix + "/evidence", Provider: work.Agent, Model: work.Model, Reasoning: work.Reasoning, Operation: string(normalize.OpExtract), RunID: req.RunID, ReviewerID: id.ReviewerKey(), AttemptID: req.ProviderAttemptID, NormalizationAttemptID: req.NormalizationAttemptID})
	if err != nil {
		return commitExtract(ctx, host, store, req, work, started, normalize.PipelineResult{}, err)
	}
	defer cleanup()
	logctx.Phase(ctx, "launch_extractor", "model_provider", work.Agent)
	phase = telemetry.StartStage(ctx, "extract_source")
	nativeCtx, stopWork := nativeWorkContext(ctx, !req.Fixture)
	defer stopWork()
	result, runErr := normalize.RunExtraction(ctx, n, normalize.PipelineWork{
		NativeWork: nativeCtx, Agent: work.Agent, Model: work.Model, Reasoning: work.Reasoning,
		WorkDir: workDir, RunID: req.RunID, NormalizationAttemptID: req.NormalizationAttemptID,
	}, work.Source)
	phase(runErr)
	ended := ctx.Err() != nil
	stopWork()
	out, err := commitExtract(ctx, host, store, req, work, started, result, runErr)
	if ended {
		level := slog.LevelWarn
		if err != nil {
			level = slog.LevelError
		}
		logEndedDeadline(ctx, level, "run_id", req.RunID, "reviewer_id", req.ReviewerID, "provider", req.Provider, logctx.ProviderAttemptID, req.ProviderAttemptID, "normalization_attempt_id", req.NormalizationAttemptID)
	}
	return out, err
}

func commitExtract(ctx context.Context, host Host, store artifacts.Store, req ExtractRequest, work stage.ExtractionWork, started time.Time, result normalize.PipelineResult, runErr error) (Outcome, error) {
	if err := reviewer.TerminateContainerNative(); err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	logctx.Phase(ctx, "commit_extraction_evidence")
	phase := telemetry.StartStage(ctx, "commit_extraction")
	committed := stage.CommitExtraction(ctx, stage.ExtractionCommit{Store: store, Now: host.Now, Work: work, Started: started, Result: result, RunErr: runErr})
	var commitErr error
	if !stage.ExtractionCommitted(committed) {
		commitErr = committed.Err
	}
	phase(commitErr)
	manifest := committed.Manifest
	capture, gap := "not_started", ""
	if e := manifest.ExecutionEvidence; e != nil {
		capture, gap = "complete", e.Gap
		if !e.Complete {
			capture = "incomplete"
		}
	}
	if committed.Status != manifests.ExtractionRecorded || capture == "incomplete" {
		level := slog.LevelWarn
		if !stage.ExtractionCommitted(committed) || capture == "incomplete" {
			level = slog.LevelError
		}
		failurePhase := withFailureDetail(Outcome{Phase: "commit_extraction"}, committed.Err).Phase
		slog.Log(ctx, level, "extraction_completion", "run_id", req.RunID, "provider", req.Provider, "reviewer_id", req.ReviewerID, logctx.ProviderAttemptID, req.ProviderAttemptID, "normalization_attempt_id", req.NormalizationAttemptID,
			"committed", stage.ExtractionCommitted(committed), "status", committed.Status, "classification", manifest.Classification, "phase", failurePhase, "diagnostic", reviewer.FailureMessage(committed.Err),
			"call_count", len(result.Log), "finding_count", len(committed.Findings), "evidence_status", capture, "evidence_gap", gap)
	}
	if !stage.ExtractionCommitted(committed) {
		out := Outcome{Status: StatusFinalizerFailed, Provider: req.Provider, Classification: manifest.Classification}
		if committed.Err != nil {
			return out, committed.Err
		}
		agent := work.Agent
		if agent == "" {
			agent = req.Agent
		}
		return out, reviewerClass(agent, stage.ClassificationArtifactTransfer, "manifest", "extraction manifest could not be uploaded")
	}
	out := Outcome{Status: StatusRecorded, Provider: req.Provider, Classification: manifest.Classification}
	return withFailureDetail(out, committed.Err), nil
}

func uncommittedExtract(req ExtractRequest, class reviewer.Classification, message string) (Outcome, error) {
	out := Outcome{Status: StatusFinalizerFailed, Provider: req.Provider, Classification: string(class)}
	return out, reviewerClass(req.Agent, class, "launch", message)
}
