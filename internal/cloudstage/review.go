package cloudstage

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

const storeFailureMessage = "MAR could not connect to S3; check the task's AWS credentials and region"

func Review(ctx context.Context, raw []byte, host Host) (outcome Outcome, retErr error) {
	defer func() { describeStage(ctx, "review", raw, &outcome, &retErr) }()
	ctx = telemetry.Local(ctx, "review", StageRunID(raw))
	telemetry.RecordMeasurements(ctx)
	host = host.defaults()
	phase := telemetry.StartStage(ctx, "decode_request")
	req, err := DecodeReview(raw)
	phase(err)
	if err != nil {
		return Outcome{Status: StatusStageFailed}, err
	}
	ctx = telemetry.Reviewer(ctx, req.Provider, req.ReviewerKey(), req.ProviderAttemptID)
	ctx, cancel := withStageTimeout(ctx, reviewer.DefaultTimeout)
	defer cancel()
	if req.Fixture && req.ProductOutcome == "launch_failed" {
		out := Outcome{Status: StatusStageFailed, Provider: req.Provider, Classification: string(reviewer.LaunchFailed)}
		return out, failure.New("launch_failed fixture must not reach the review container")
	}
	phase = telemetry.StartStage(ctx, "load_artifact_store")
	store, err := host.loadStore(ctx)
	phase(err)
	if err != nil {
		ctx = logctx.With(ctx, "operation", "load_artifact_store", slog.Attr{Key: "dependency_cause", Value: logctx.CauseOf(err).Attr().Value})
		return uncommittedReview(req, host, reviewer.LaunchFailed, storeFailureMessage)
	}
	started := host.Now()
	prefix, err := artifacts.RunKey(req.RunID, manifests.ReviewPrefix(req.Provider, req.ReviewerKey(), req.ProviderAttemptID))
	if err != nil {
		return uncommittedReview(req, host, reviewer.InvalidRequest, "the review request has an invalid run or attempt ID")
	}
	telemetry.RecordTaskMetadata(ctx)
	if req.Fixture {
		return fixtureReview(ctx, req, host, store, started)
	}
	inputDir := filepath.Join(taskWorkRoot, "input")
	checkoutDir := filepath.Join(taskWorkRoot, "checkout")
	outputDir := filepath.Join(taskWorkRoot, "output")
	phase = telemetry.StartStage(ctx, "create_output_directory")
	err = os.MkdirAll(outputDir, 0o700)
	phase(err)
	if err != nil {
		return commitReview(ctx, host, store, req, started, nil, reviewerClass(req.Provider, reviewer.LaunchFailed, "output", workFolderFailure), nil, nil)
	}
	phase = telemetry.StartStage(ctx, "prepare_native_runtime")
	err = host.PrepareRuntime()
	phase(err)
	if err != nil {
		return commitReview(ctx, host, store, req, started, nil, err, nil, nil)
	}
	logctx.Phase(ctx, "hydrate_snapshot")
	phase = telemetry.StartStage(ctx, "download_snapshot")
	loaded, err := stage.ConsumeRun(ctx, store, req.Bucket, inputDir, req.RunID)
	phase(err)
	if err != nil {
		message := "MAR could not load the saved code from S3; check S3 access and the logs for this run"
		if errors.Is(err, stage.ErrSnapshotUnavailable) {
			message = stage.ErrSnapshotUnavailable.Error()
		}
		return commitReview(ctx, host, store, req, started, nil, &reviewer.Error{Provider: req.Provider, Classification: stage.ClassificationArtifactTransfer, Phase: "s3-download", Reason: "snapshot_consumption_failed", Message: message, Cause: err}, nil, nil)
	}
	phase = telemetry.StartStage(ctx, "resolve_settings")
	selection, err := runSelection(loaded.Manifest, req.ReviewerKey(), req.Provider)
	phase(err)
	if err != nil {
		return commitReview(ctx, host, store, req, started, nil, &reviewer.Error{Provider: req.Provider, Classification: reviewer.LaunchFailed, Phase: "settings", Reason: "settings_resolution_failed", Message: "MAR could not read the settings saved for this run; check the logs for this run", Cause: err}, nil, nil)
	}
	manifest := stage.NewProviderManifest(req.RunID, req.Provider, req.ProviderAttemptID, selection.Model, selection.Reasoning, loaded.SHA256, loaded.Size, started)
	manifest.ReviewIntensity = selection.ReviewIntensity
	if loaded.Manifest.Settings != nil {
		item, _ := loaded.Manifest.Settings.Settings.FindInstance(req.ReviewerKey())
		manifest.ReviewerLabel = item.Label
	}
	phase = telemetry.StartStage(ctx, "verify_checkout")
	err = stage.ExtractAndVerifyCheckout(ctx, req.Provider, filepath.Join(inputDir, "checkout.tar.gz"), checkoutDir, loaded.Manifest.HeadCommit)
	phase(err)
	if err != nil {
		return commitReview(ctx, host, store, req, started, &manifest, err, nil, nil)
	}
	phase = telemetry.StartStage(ctx, "handoff_checkout")
	err = HandOffReadableTree(checkoutDir)
	phase(err)
	if err != nil {
		return commitReview(ctx, host, store, req, started, &manifest, err, nil, nil)
	}
	phase = telemetry.StartStage(ctx, "configure_reviewer")
	cfg, err := host.ReviewerConfig(req.Provider)
	phase(err)
	if err != nil {
		return commitReview(ctx, host, store, req, started, &manifest, err, nil, nil)
	}
	// Runs after commitReview has terminated the native review processes.
	defer releaseStageCredentials(ctx, req.Provider, cfg)
	capture := new(reviewer.SealedEvidence)
	identity := agentoutput.Invocation{ECS: telemetry.MeasurementTaskARN(ctx)}
	if identity.ECS == "" {
		identity.Local, err = artifacts.NewID()
		if err != nil {
			return commitReview(ctx, host, store, req, started, &manifest, reviewerClass(req.Provider, reviewer.LaunchFailed, "evidence", "MAR could not start saving logs for this run"), nil, nil)
		}
	}
	phase = telemetry.StartStage(ctx, "configure_evidence")
	err = cfg.ConfigureEvidence(reviewer.EvidenceConfig{Sealed: &reviewer.SealedCaptureConfig{Identity: identity, Result: capture}, Store: store, Bucket: req.Bucket, Prefix: prefix + "/output", Provider: req.Provider, Model: selection.Model, Reasoning: selection.Reasoning, ReviewIntensity: selection.ReviewIntensity, Operation: "review", RunID: req.RunID, ReviewerID: req.ReviewerKey(), AttemptID: req.ProviderAttemptID})
	phase(err)
	if err != nil {
		return commitReview(ctx, host, store, req, started, &manifest, err, nil, nil)
	}
	phase = telemetry.StartStage(ctx, "select_adapter")
	adapter, err := reviewer.Lookup(req.Provider, cfg)
	phase(err)
	if err != nil {
		return commitReview(ctx, host, store, req, started, &manifest, err, nil, nil)
	}
	outputPath := filepath.Join(outputDir, "native-output")
	logctx.Phase(ctx, "launch_provider")
	phase = telemetry.StartStage(ctx, "native_review")
	work, stopWork := nativeWorkContext(ctx, true)
	defer stopWork()
	var reviewErr error
	ran := !reviewer.ReserveEnded(work)
	if ran {
		reviewErr = adapter.Review(work, reviewer.ReviewRequest{
			CheckoutPath:    checkoutDir,
			BaseCommit:      loaded.Manifest.ReviewBase(),
			HeadCommit:      loaded.Manifest.HeadCommit,
			OutputPath:      outputPath,
			Model:           selection.Model,
			Reasoning:       selection.Reasoning,
			ReviewIntensity: selection.ReviewIntensity,
		})
	}
	// Once the reserve's bound has fired the stage is out of time, so no
	// other classification of a failure matters; secondary failures remain.
	if (!ran || reviewErr != nil) && reviewer.ReserveEnded(work) {
		reviewErr = reviewer.ReserveFailure(work, req.Provider, reviewErr)
	}
	stopWork()
	phase(reviewErr)
	if capture.Metadata.Version == "" {
		capture = nil
	}
	phase = telemetry.StartStage(ctx, "inspect_native_output")
	inspected, inspectErr := reviewer.InspectNativeFile(req.Provider, outputPath)
	phase(inspectErr)
	if reviewErr != nil {
		return commitReview(ctx, host, store, req, started, &manifest, reviewErr, &inspected, capture)
	}
	if inspectErr != nil {
		return commitReview(ctx, host, store, req, started, &manifest, inspectErr, &inspected, capture)
	}
	checkCtx := ctx
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		checkCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
	}
	phase = telemetry.StartStage(ctx, "check_checkout_integrity")
	manifest.CheckoutIntegrity = stage.CheckoutIntegrity(checkCtx, checkoutDir, loaded.Manifest.HeadCommit)
	if manifest.CheckoutIntegrity != "clean" {
		phase(reviewerClass(req.Provider, reviewer.InvalidOutput, "checkout", "the provider changed the code it was reviewing, so MAR discarded its review"))
		_ = os.Remove(outputPath)
		return commitReview(ctx, host, store, req, started, &manifest, reviewerClass(req.Provider, reviewer.InvalidOutput, "checkout", "the provider changed the code it was reviewing, so MAR discarded its review"), &inspected, capture)
	}
	phase(nil)
	return commitReview(ctx, host, store, req, started, &manifest, nil, &inspected, capture)
}

func commitReview(ctx context.Context, host Host, store artifacts.Store, req ReviewRequest, started time.Time, manifest *stage.AttemptManifest, runErr error, inspected *reviewer.InspectedOutput, capture *reviewer.SealedEvidence) (Outcome, error) {
	if err := reviewer.TerminateContainerNative(); err != nil {
		return Outcome{Status: StatusStageFailed}, err
	}

	if manifest == nil {
		// No snapshot or settings were resolved, so no selection is known. The
		// configured selection is taken from the verified run manifest by
		// consumers (prepare.Manifest.AttemptSelection); none is guessed here.
		m := stage.NewProviderManifest(req.RunID, req.Provider, req.ProviderAttemptID, manifests.UnresolvedSelection, manifests.UnresolvedSelection, "", 0, started)
		manifest = &m
	}
	manifest.ReviewerID = req.ReviewerID
	logctx.Phase(ctx, "commit_review_evidence")
	phase := telemetry.MarkPart(ctx, "commit_review")
	defer phase()
	committed := stage.CommitProvider(ctx, stage.ProviderCommit{
		Store:     store,
		Now:       host.Now,
		Bucket:    req.Bucket,
		Manifest:  *manifest,
		Started:   started,
		Inspected: inspected,
		RunErr:    runErr,
		Capture:   capture,
	})
	detail := withFailureDetail(Outcome{}, committed.Err)
	var exitCode any
	if detail.ExitCode != nil {
		exitCode = *detail.ExitCode
	}
	captureStatus, gap := "not_started", ""
	if e := committed.Manifest.ExecutionEvidence; e != nil {
		captureStatus, gap = "complete", e.Gap
		if !e.Complete {
			captureStatus = "incomplete"
		}
	}
	if stage.ManifestCommitted(committed) && committed.Manifest.Outcome == "success" && captureStatus != "incomplete" {
		return withFailureDetail(Outcome{Status: StatusRecorded, Provider: req.Provider, Classification: committed.Manifest.Classification}, runErr), nil
	}
	level := slog.LevelWarn
	if !stage.ManifestCommitted(committed) || captureStatus == "incomplete" {
		level = slog.LevelError
	}
	attrs := []any{"run_id", req.RunID, "provider", req.Provider, "reviewer_id", req.ReviewerKey(), logctx.ProviderAttemptID, req.ProviderAttemptID, "committed", stage.ManifestCommitted(committed), "classification", committed.Manifest.Classification, "phase", detail.Phase, "diagnostic", reviewer.FailureMessage(committed.Err), "exit_code", exitCode, "signal", detail.Signal, "evidence_status", captureStatus, "evidence_gap", gap}
	// A replaced or unreadable shared credential needs a person whether it is
	// the primary failure or joined behind another one.
	authStorage := func(e *reviewer.Error) bool {
		return e.Phase == "auth-source" && e.Classification == reviewer.LaunchFailed
	}
	var primary *reviewer.Error
	if errors.As(committed.Err, &primary) {
		if authStorage(primary) {
			level = slog.LevelError
		}
		if primary.Reason != "" {
			attrs = append(attrs, "reason", primary.Reason)
		}
		if primary.Invocation > 0 {
			attrs = append(attrs, "invocation", primary.Invocation)
		}
		if primary.Reason == "snapshot_consumption_failed" {
			attrs = append(attrs, "snapshot_cause", reviewer.FailureMessage(primary.Cause))
			if service, ok := artifacts.ServiceDetails(primary.Cause); ok {
				attrs = append(attrs, service.LogAttr())
			}
		}
	}
	// A failure joined behind the primary one (for example a replaced shared
	// credential link after a native failure) is reported, not dropped.
	if secondaries := reviewer.SecondaryFailures(committed.Err); len(secondaries) > 0 {
		list := make([]map[string]any, 0, len(secondaries))
		for _, s := range secondaries {
			if authStorage(s) {
				level = slog.LevelError
			}
			item := map[string]any{"classification": string(s.Classification), "phase": s.Phase, "message": reviewer.FailureMessage(s)}
			if s.Reason != "" {
				item["reason"] = s.Reason
			}
			list = append(list, item)
		}
		attrs = append(attrs, "secondary_failures", list)
	}
	slog.Log(ctx, level, "review_completion", attrs...)
	if !stage.ManifestCommitted(committed) {
		out := Outcome{Status: StatusStageFailed, Provider: req.Provider, Classification: committed.Manifest.Classification}
		if committed.Err != nil {
			return out, committed.Err
		}
		return out, reviewerClass(req.Provider, stage.ClassificationArtifactTransfer, "manifest", "MAR could not save this review's result to S3; check S3 access")
	}
	out := Outcome{Status: StatusRecorded, Provider: req.Provider, Classification: committed.Manifest.Classification}
	return withFailureDetail(out, runErr), nil
}

func uncommittedReview(req ReviewRequest, host Host, class reviewer.Classification, message string) (Outcome, error) {
	out := Outcome{Status: StatusStageFailed, Provider: req.Provider, Classification: string(class)}
	return out, reviewerClass(req.Provider, class, "launch", message)
}
