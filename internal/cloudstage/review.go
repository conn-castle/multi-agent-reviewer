package cloudstage

import (
	"context"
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
	host = host.defaults()
	req, err := DecodeReview(raw)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	ctx, cancel := withStageTimeout(ctx, reviewer.DefaultTimeout)
	defer cancel()
	if req.Fixture {
		return fixtureReview(ctx, req, host)
	}
	store, err := host.loadStore(ctx)
	if err != nil {
		return uncommittedReview(req, host, reviewer.LaunchFailed, "S3 store could not be opened")
	}
	started := host.Now()
	prefix, err := artifacts.AttemptPrefix(req.RunID, req.Provider, req.ProviderAttemptID)
	if err != nil {
		return uncommittedReview(req, host, reviewer.InvalidRequest, "invalid attempt identity")
	}
	ctx, trace, err := telemetry.With(ctx, store, req.Bucket, prefix+"/timing")
	if err != nil {
		return uncommittedReview(req, host, reviewer.LaunchFailed, "timing identity could not be created")
	}
	defer finishStageTrace(&outcome, &retErr, trace)
	inputDir := filepath.Join(WorkRoot, "input")
	checkoutDir := filepath.Join(WorkRoot, "checkout")
	outputDir := filepath.Join(WorkRoot, "output")
	if err := os.MkdirAll(outputDir, 0o700); err != nil {
		return commitReview(ctx, host, store, req, started, nil, reviewerClass(req.Provider, reviewer.LaunchFailed, "output", "private output directory could not be created"), nil)
	}
	if err := PrepareNativeRuntime(); err != nil {
		return commitReview(ctx, host, store, req, started, nil, err, nil)
	}
	phase := telemetry.Start(ctx, "download_snapshot")
	loaded, err := stage.ConsumeRun(ctx, store, req.Bucket, inputDir, req.RunID)
	phase(err)
	if err != nil {
		return commitReview(ctx, host, store, req, started, nil, reviewerClass(req.Provider, stage.ClassificationArtifactTransfer, "s3-download", "verified S3 input could not be consumed"), nil)
	}
	if err := HandOffReadableTree(inputDir); err != nil {
		return commitReview(ctx, host, store, req, started, nil, err, nil)
	}
	selection, err := runSelection(loaded.Manifest, req.ReviewerKey(), req.Provider)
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
	if err := HandOffReadableTree(checkoutDir); err != nil {
		return commitReview(ctx, host, store, req, started, &manifest, err, nil)
	}
	cfg, err := StageReviewerConfig(req.Provider)
	if err != nil {
		return commitReview(ctx, host, store, req, started, &manifest, err, nil)
	}
	evidence := &reviewer.EvidenceReference{}
	if err := cfg.ConfigureEvidence(reviewer.EvidenceConfig{Result: evidence, Store: store, Bucket: req.Bucket, Prefix: prefix + "/evidence/native", Provider: req.Provider, Model: selection.Model, Reasoning: selection.Reasoning, ReviewIntensity: selection.ReviewIntensity, Operation: "review"}); err != nil {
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
		BaseCommit:      loaded.Manifest.ReviewBase(req.ReviewerKey()),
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
	inspected, inspectErr := reviewer.InspectNativeFile(req.Provider, outputPath)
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
	manifest.CheckoutIntegrity = stage.CheckoutIntegrity(checkCtx, checkoutDir, loaded.Manifest.HeadCommit)
	if manifest.CheckoutIntegrity != "clean" {
		_ = os.Remove(outputPath)
		return commitReview(ctx, host, store, req, started, &manifest, reviewerClass(req.Provider, reviewer.InvalidOutput, "checkout", "provider mutated the reviewed checkout"), &inspected)
	}
	return commitReview(ctx, host, store, req, started, &manifest, nil, &inspected)
}

func commitReview(ctx context.Context, host Host, store artifacts.Store, req ReviewRequest, started time.Time, manifest *stage.AttemptManifest, runErr error, inspected *reviewer.InspectedOutput) (Outcome, error) {
	if manifest == nil {
		m := stage.NewProviderManifest(req.RunID, req.Provider, req.ProviderAttemptID, selectionFor(req.Provider).Model, selectionFor(req.Provider).Reasoning, "", 0, started)
		manifest = &m
	}
	manifest.ReviewerID = req.ReviewerID
	committed := stage.CommitProvider(ctx, stage.ProviderCommit{
		Store:     store,
		Now:       host.Now,
		Bucket:    req.Bucket,
		RunID:     req.RunID,
		Provider:  req.Provider,
		AttemptID: req.ProviderAttemptID,
		Manifest:  *manifest,
		Started:   started,
		Inspected: inspected,
		RunErr:    runErr,
	})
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
