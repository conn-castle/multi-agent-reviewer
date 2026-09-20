package cloudstage

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func Review(ctx context.Context, raw []byte, host Host) (outcome Outcome, retErr error) {
	defer describeStage("review", raw, &outcome, &retErr)
	ctx = telemetry.Local(ctx, "review", stageRunID(raw))
	host = host.defaults()
	phase := telemetry.Start(ctx, "decode_request")
	req, err := DecodeReview(raw)
	phase(err)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	ctx, cancel := withStageTimeout(ctx, reviewer.DefaultTimeout)
	defer cancel()
	if req.Fixture {
		return fixtureReview(ctx, req, host)
	}
	slog.InfoContext(ctx, "review_started", "run_id", req.RunID, "provider", req.Provider, "reviewer_id", req.ReviewerKey(), "attempt_id", req.ProviderAttemptID)
	phase = telemetry.Start(ctx, "load_artifact_store")
	store, err := host.loadStore(ctx)
	phase(err)
	if err != nil {
		return uncommittedReview(req, host, reviewer.LaunchFailed, "S3 store could not be opened")
	}
	started := host.Now()
	prefix, err := artifacts.AttemptPrefix(req.RunID, req.Provider, req.ProviderAttemptID)
	if err != nil {
		return uncommittedReview(req, host, reviewer.InvalidRequest, "invalid attempt identity")
	}
	phase = telemetry.Start(ctx, "initialize_durable_timing")
	ctx, trace, err := telemetry.With(ctx, store, req.Bucket, prefix+"/timing")
	phase(err)
	if err != nil {
		out, failure := uncommittedReview(req, host, reviewer.LaunchFailed, err.Error())
		out.DiagnosticsIncomplete = true
		return out, failure
	}
	defer finishStageTrace(&outcome, &retErr, trace)
	inputDir := filepath.Join(WorkRoot, "input")
	checkoutDir := filepath.Join(WorkRoot, "checkout")
	outputDir := filepath.Join(WorkRoot, "output")
	phase = telemetry.Start(ctx, "create_output_directory")
	err = os.MkdirAll(outputDir, 0o700)
	phase(err)
	if err != nil {
		return commitReview(ctx, host, store, req, started, nil, reviewerClass(req.Provider, reviewer.LaunchFailed, "output", "private output directory could not be created"), nil)
	}
	phase = telemetry.Start(ctx, "prepare_native_runtime")
	err = PrepareNativeRuntime()
	phase(err)
	if err != nil {
		return commitReview(ctx, host, store, req, started, nil, err, nil)
	}
	phase = telemetry.Start(ctx, "download_snapshot")
	loaded, err := stage.ConsumeRun(ctx, store, req.Bucket, inputDir, req.RunID)
	phase(err)
	if err != nil {
		return commitReview(ctx, host, store, req, started, nil, reviewerClass(req.Provider, stage.ClassificationArtifactTransfer, "s3-download", "verified S3 input could not be consumed"), nil)
	}
	phase = telemetry.Start(ctx, "handoff_input")
	err = HandOffReadableTree(inputDir)
	phase(err)
	if err != nil {
		return commitReview(ctx, host, store, req, started, nil, err, nil)
	}
	phase = telemetry.Start(ctx, "resolve_settings")
	selection, err := runSelection(loaded.Manifest, req.ReviewerKey(), req.Provider)
	phase(err)
	if err != nil {
		return commitReview(ctx, host, store, req, started, nil, reviewerClass(req.Provider, reviewer.LaunchFailed, "settings", err.Error()), nil)
	}
	manifest := stage.NewProviderManifest(req.RunID, req.Provider, req.ProviderAttemptID, selection.Model, selection.Reasoning, loaded.SHA256, loaded.Size, started)
	manifest.ReviewIntensity = selection.ReviewIntensity
	if loaded.Manifest.Settings != nil {
		item, _ := loaded.Manifest.Settings.Settings.FindInstance(req.ReviewerKey())
		manifest.ReviewerLabel = item.Label
	}
	phase = telemetry.Start(ctx, "verify_checkout")
	err = stage.ExtractAndVerifyCheckout(ctx, req.Provider, filepath.Join(inputDir, "checkout.tar.gz"), checkoutDir, loaded.Manifest.HeadCommit)
	phase(err)
	if err != nil {
		return commitReview(ctx, host, store, req, started, &manifest, err, nil)
	}
	phase = telemetry.Start(ctx, "handoff_checkout")
	err = HandOffReadableTree(checkoutDir)
	phase(err)
	if err != nil {
		return commitReview(ctx, host, store, req, started, &manifest, err, nil)
	}
	phase = telemetry.Start(ctx, "configure_reviewer")
	cfg, err := StageReviewerConfig(req.Provider)
	phase(err)
	if err != nil {
		return commitReview(ctx, host, store, req, started, &manifest, err, nil)
	}
	evidence := &reviewer.EvidenceReference{}
	phase = telemetry.Start(ctx, "configure_evidence")
	err = cfg.ConfigureEvidence(reviewer.EvidenceConfig{Result: evidence, Store: store, Bucket: req.Bucket, Prefix: prefix + "/evidence/native", Provider: req.Provider, Model: selection.Model, Reasoning: selection.Reasoning, ReviewIntensity: selection.ReviewIntensity, Operation: "review"})
	phase(err)
	if err != nil {
		return commitReview(ctx, host, store, req, started, &manifest, err, nil)
	}
	adapter, err := reviewer.Lookup(req.Provider, cfg)
	if err != nil {
		return commitReview(ctx, host, store, req, started, &manifest, err, nil)
	}
	outputPath := filepath.Join(outputDir, "native-output")
	phase = telemetry.Start(ctx, "native_review")
	reviewErr := adapter.Review(ctx, reviewer.ReviewRequest{
		CheckoutPath:    checkoutDir,
		ContextPath:     filepath.Join(inputDir, "context", "README.md"),
		BaseCommit:      loaded.Manifest.ReviewBase(),
		HeadCommit:      loaded.Manifest.HeadCommit,
		OutputPath:      outputPath,
		Model:           selection.Model,
		Reasoning:       selection.Reasoning,
		ReviewIntensity: selection.ReviewIntensity,
	})
	phase(reviewErr)
	if evidence.Path != "" {
		evidence.Path = strings.TrimPrefix(evidence.Path, artifacts.RunPrefix(req.RunID)+"/")
		manifest.ExecutionEvidence = evidence
	}
	phase = telemetry.Start(ctx, "inspect_native_output")
	inspected, inspectErr := reviewer.InspectNativeFile(req.Provider, outputPath)
	phase(inspectErr)
	if reviewErr != nil {
		return commitReview(ctx, host, store, req, started, &manifest, reviewErr, &inspected)
	}
	if inspectErr != nil {
		return commitReview(ctx, host, store, req, started, &manifest, inspectErr, &inspected)
	}
	checkCtx := ctx
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		checkCtx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
	}
	phase = telemetry.Start(ctx, "check_checkout_integrity")
	manifest.CheckoutIntegrity = stage.CheckoutIntegrity(checkCtx, checkoutDir, loaded.Manifest.HeadCommit)
	if manifest.CheckoutIntegrity != "clean" {
		phase(reviewerClass(req.Provider, reviewer.InvalidOutput, "checkout", "provider mutated the reviewed checkout"))
		_ = os.Remove(outputPath)
		return commitReview(ctx, host, store, req, started, &manifest, reviewerClass(req.Provider, reviewer.InvalidOutput, "checkout", "provider mutated the reviewed checkout"), &inspected)
	}
	phase(nil)
	return commitReview(ctx, host, store, req, started, &manifest, nil, &inspected)
}

func commitReview(ctx context.Context, host Host, store artifacts.Store, req ReviewRequest, started time.Time, manifest *stage.AttemptManifest, runErr error, inspected *reviewer.InspectedOutput) (Outcome, error) {
	if manifest == nil {
		m := stage.NewProviderManifest(req.RunID, req.Provider, req.ProviderAttemptID, selectionFor(req.Provider).Model, selectionFor(req.Provider).Reasoning, "", 0, started)
		manifest = &m
	}
	manifest.ReviewerID = req.ReviewerID
	phase := telemetry.Start(ctx, "commit_review")
	committed := stage.CommitProvider(ctx, stage.ProviderCommit{
		Store:     store,
		Now:       host.Now,
		Bucket:    req.Bucket,
		Manifest:  *manifest,
		Started:   started,
		Inspected: inspected,
		RunErr:    runErr,
	})
	var commitErr error
	if !stage.ManifestCommitted(committed) {
		commitErr = committed.Err
	}
	phase(commitErr)
	detail := withFailureDetail(Outcome{}, committed.Err)
	var exitCode any
	if detail.ExitCode != nil {
		exitCode = *detail.ExitCode
	}
	capture, gap := "not_started", ""
	if e := committed.Manifest.ExecutionEvidence; e != nil {
		capture, gap = "complete", e.Gap
		if !e.Complete {
			capture = "incomplete"
		}
	}
	level := slog.LevelInfo
	if !stage.ManifestCommitted(committed) || committed.Manifest.Outcome == "failed" || capture == "incomplete" {
		level = slog.LevelError
	}
	slog.Log(ctx, level, "review_completion", "run_id", req.RunID, "provider", req.Provider, "reviewer_id", req.ReviewerKey(), "attempt_id", req.ProviderAttemptID, "committed", stage.ManifestCommitted(committed), "classification", committed.Manifest.Classification, "phase", detail.Phase, "diagnostic", reviewer.FailureMessage(committed.Err), "exit_code", exitCode, "signal", detail.Signal, "evidence_status", capture, "evidence_gap", gap)
	if !stage.ManifestCommitted(committed) {
		out := Outcome{Status: StatusFinalizerFailed, Provider: req.Provider, Classification: committed.Manifest.Classification}
		if committed.Err != nil {
			return out, committed.Err
		}
		return out, reviewerClass(req.Provider, stage.ClassificationArtifactTransfer, "manifest", "attempt manifest could not be uploaded")
	}
	out := Outcome{Status: StatusRecorded, Provider: req.Provider, Classification: committed.Manifest.Classification}
	return withFailureDetail(out, runErr), nil
}

func uncommittedReview(req ReviewRequest, host Host, class reviewer.Classification, message string) (Outcome, error) {
	out := Outcome{Status: StatusFinalizerFailed, Provider: req.Provider, Classification: string(class)}
	return out, reviewerClass(req.Provider, class, "launch", message)
}
