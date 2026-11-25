package reviewpr

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// Env is the injectable host, S3, and container boundary for review-pr.
// BuildImages receives the repository root, the run directory that retains
// failed build logs, and the providers to build.
type Env struct {
	Store            artifacts.Store
	Region           string
	Now              func() time.Time
	NewID            func() (string, error)
	Prepare          func(context.Context, prepare.Request, prepare.Deps) (prepare.Result, error)
	GitHubAuth       func(context.Context) error
	BuildImages      func(context.Context, string, string, []string) error
	RunContainer     func(context.Context, containerrun.Job) ([]int, error)
	RunFindingsAgent func(context.Context, containerrun.FindingsAgentJob) ([]int, error)
	ProjectSecret    func(context.Context, string) (containerrun.SecretProjection, error)
	Printer          func(string)
	Database         publish.Database
	Publisher        publish.Publisher
	AfterGitHub      func() error
}

// Result is the aggregate review-pr outcome.
type Result struct {
	RunID           string
	RunDir          string
	Bucket          string
	Prefix          string
	Region          string
	Prepared        prepare.Result
	Attempts        []ProviderAttempt
	Consolidation   *ConsolidationAttempt
	Preview         string
	Publish         *publish.Result
	PublishStageErr error
	Failed          bool
	// Reason is the stable snake_case reason of a run that ended before
	// completion (a preflight, preparation, upload or image-build failure),
	// so the caller's failure record differentiates it without parsing the
	// detail. It is empty for a completed run, whose review_pr_completed
	// record carries its own reason.
	Reason string
	// Completed is true when Run reached its end and logged
	// review_pr_completed, which already records any failure; the caller must
	// not log that failure a second time.
	Completed bool
}

// ProviderAttempt is one selected provider's terminal branch result: the
// native outcome and, separately, its normalization outcome.
type ProviderAttempt struct {
	Provider            string
	AttemptID           string
	Manifest            AttemptManifest
	ManifestSHA256      string
	ManifestSize        int64
	Err                 error
	NormalizationStatus manifests.NormalizationStatus
	Normalization       stage.NormalizationResult
}

func (r Result) ExitCode() int {
	if r.Failed {
		return 1
	}
	return 0
}

func (e Env) defaults() Env {
	if e.Now == nil {
		e.Now = func() time.Time { return time.Now().UTC() }
	}
	if e.NewID == nil {
		e.NewID = artifacts.NewID
	}
	if e.Prepare == nil {
		e.Prepare = prepare.Prepare
	}
	if e.GitHubAuth == nil {
		e.GitHubAuth = func(ctx context.Context) error { return prepare.RequireGitHubAuth(ctx, nil) }
	}
	if e.BuildImages == nil {
		e.BuildImages = containerrun.BuildImages
	}
	if e.RunContainer == nil {
		e.RunContainer = containerrun.Run
	}
	if e.RunFindingsAgent == nil {
		e.RunFindingsAgent = containerrun.RunFindingsAgent
	}
	if e.ProjectSecret == nil {
		e.ProjectSecret = containerrun.ProjectAntigravitySecret
	}
	if e.Printer == nil {
		e.Printer = func(line string) { fmt.Println(line) }
	}
	return e
}

// Run prepares one PR snapshot, stores it in S3, and runs selected providers
// against independently verified S3 downloads.
func Run(ctx context.Context, opts Options, env Env) (Result, error) {
	env = env.defaults()
	if err := validateOptions(&opts); err != nil {
		return Result{Reason: "options_invalid"}, err
	}
	if opts.RepoRoot == "" {
		wd, err := os.Getwd()
		if err != nil {
			return Result{Reason: "working_directory_unavailable"}, failure.Wrap("the working directory could not be determined", err)
		}
		opts.RepoRoot = wd
	}
	owner, name, err := prepare.ParseRepository(opts.Repository)
	if err != nil {
		return Result{Reason: "options_invalid"}, err
	}

	if err := env.GitHubAuth(ctx); err != nil {
		return Result{Reason: "github_auth_unavailable"}, err
	}
	if env.Store == nil {
		store, region, err := artifacts.LoadDefault(ctx)
		if err != nil {
			return Result{Reason: "aws_config_unavailable"}, err
		}
		env.Store = store
		env.Region = region
	}
	if env.Region == "" {
		return Result{Reason: "aws_region_missing"}, failure.New("AWS Region is not configured")
	}
	if err := env.Store.HeadBucket(ctx, opts.Bucket); err != nil {
		return Result{Reason: "bucket_unavailable"}, err
	}
	schemas, err := loadFindingsSchemas(opts.RepoRoot)
	if err != nil {
		return Result{Reason: "schemas_unavailable"}, err
	}
	var closeDB func()
	if env.Database == nil {
		db, err := postgres.Open(ctx, postgres.URLFromEnv())
		if err != nil {
			return Result{Reason: "database_unavailable"}, err
		}
		env.Database = db
		closeDB = db.Close
	}
	if closeDB != nil {
		defer closeDB()
	}
	if env.Publisher == nil {
		pub := publish.NewGitHubPublisher(githubcli.Run)
		if _, err := pub.Identity(ctx); err != nil {
			return Result{Reason: "publisher_identity_unavailable"}, err
		}
		env.Publisher = pub
	} else if _, err := env.Publisher.Identity(ctx); err != nil {
		return Result{Reason: "publisher_identity_unavailable"}, err
	}

	runID, err := env.NewID()
	if err != nil || !artifacts.ValidID(runID) {
		return Result{Reason: "id_unavailable"}, failure.New("run id could not be minted")
	}
	normAttemptID, err := env.NewID()
	if err != nil || !artifacts.ValidID(normAttemptID) {
		return Result{Reason: "id_unavailable"}, failure.New("consolidation attempt id could not be minted")
	}
	providerIDs := make([]string, len(opts.Providers))
	for i := range opts.Providers {
		id, err := env.NewID()
		if err != nil || !artifacts.ValidID(id) {
			return Result{Reason: "id_unavailable"}, failure.New("attempt id could not be minted")
		}
		providerIDs[i] = id
	}
	// Every record logged with ctx from here on (S3 service failures, image
	// builds, container failures) carries the run's correlation.
	ctx = logctx.With(ctx, "run_id", runID)
	runDir := filepath.Join(opts.RepoRoot, ".agent-layer", "tmp", "review-pr-"+runID)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return Result{RunID: runID, Reason: "run_directory_unavailable"}, failure.Wrap("run directory could not be created", err)
	}
	agg := Result{RunID: runID, RunDir: runDir, Bucket: opts.Bucket, Prefix: artifacts.RunPrefix(runID), Region: env.Region}
	env.Printer("run id: " + runID)
	env.Printer("s3 prefix: s3://" + opts.Bucket + "/" + agg.Prefix + "/")
	env.Printer("local run directory: " + runDir)

	// Task metadata is optional for local reviews.
	prepareCtx, prepareTrace := telemetry.Collect(ctx, "prepare", runID)
	_ = prepareTrace.CaptureTask(prepareCtx)
	finishPrepare := telemetry.Start(prepareCtx, "prepare_snapshot")
	prepared, err := env.Prepare(prepareCtx, prepare.Request{
		Owner:       owner,
		Name:        name,
		PullNumber:  opts.PullNumber,
		ReviewerIDs: opts.Providers,
		RunID:       runID,
		WorkDir:     runDir,
	}, prepare.Deps{})
	finishPrepare(err)
	if err != nil {
		agg.Failed, agg.Reason = true, "prepare_failed"
		return agg, err
	}
	agg.Prepared = prepared
	// Stage credentials depend on the frozen run selection, available only
	// after preparation. Check them before uploads, builds or native calls.
	if err := requireStageAuth(opts.RepoRoot, prepared.Manifest); err != nil {
		agg.Failed, agg.Reason = true, "normalizer_auth_missing"
		var stageFailure *reviewer.Error
		if errors.As(err, &stageFailure) && stageFailure.Provider == reviewer.Codex {
			agg.Reason = "codex_auth_missing"
		}
		return agg, err
	}
	if err := stage.UploadRun(prepareCtx, env.Store, opts.Bucket, prepared, runDir); err != nil {
		agg.Failed, agg.Reason = true, "upload_failed"
		return agg, err
	}

	if err := env.BuildImages(ctx, opts.RepoRoot, runDir, withFindingsAgentImages(opts.Providers, prepared.Manifest)); err != nil {
		agg.Failed = true
		if ctx.Err() != nil {
			agg.Reason = "interrupted"
			return agg, ctx.Err()
		}
		agg.Reason = "image_build_failed"
		return agg, err
	}

	// Each branch normalizes its own committed native review immediately; the
	// only barrier is before Consolidate.
	attempts := make([]ProviderAttempt, len(opts.Providers))
	var wg sync.WaitGroup
	for i, provider := range opts.Providers {
		wg.Add(1)
		go func(i int, provider, attemptID string) {
			defer wg.Done()
			ctx := logctx.With(ctx, "provider", provider, logctx.ProviderAttemptID, attemptID)
			reviewCtx, cancelReview := context.WithTimeout(ctx, opts.Timeout)
			attempt := runProvider(reviewCtx, opts, env, agg, prepared, provider, attemptID)
			cancelReview()
			attempt.NormalizationStatus = manifests.NormalizationSkippedNativeFailure
			if providerCommitted(attempt) && attempt.Manifest.Outcome == "success" {
				normalizeCtx := logctx.With(ctx, "reviewer_id", attempt.Manifest.ReviewerID, "normalization_attempt_id", normAttemptID)
				attempt.Normalization = runNormalization(normalizeCtx, opts, env, runDir, schemas, stage.NormalizationIdentity{
					RunID:                  runID,
					ReviewerID:             attempt.Manifest.ReviewerID,
					Provider:               provider,
					ProviderAttemptID:      attemptID,
					ConsolidationAttemptID: normAttemptID,
				})
				attempt.NormalizationStatus = attempt.Normalization.Status
			}
			logProviderCompleted(runID, attempt)
			attempts[i] = attempt
		}(i, provider, providerIDs[i])
	}
	wg.Wait()
	agg.Attempts = attempts

	norm := runConsolidate(logctx.With(ctx, "normalization_attempt_id", normAttemptID), opts, env, agg, schemas, normAttemptID)
	if !norm.Skipped {
		agg.Consolidation = &norm
		if norm.Review != nil {
			agg.Preview = previewOrReason(agg.RunID, previewAttribution(norm.AttemptID, attempts), prepared.HeadCommit, *norm.Review)
		}
	}
	publishRun(ctx, opts, env, &agg)

	var firstErr error
	firstReason := ""
	for _, attempt := range attempts {
		if !providerCommitted(attempt) {
			agg.Failed = true
			if firstErr == nil {
				firstErr, firstReason = attempt.Err, "provider_uncommitted"
			}
		}
		if attempt.NormalizationStatus != manifests.NormalizationSkippedNativeFailure && !stage.NormalizationCommitted(attempt.Normalization) {
			agg.Failed = true
			if firstErr == nil {
				firstErr, firstReason = attempt.Normalization.Err, "extraction_uncommitted"
			}
		}
	}
	if agg.Consolidation != nil && !norm.Skipped && !stage.ManifestCommittedConsolidation(stage.ConsolidateResult{
		AttemptID:      norm.AttemptID,
		Manifest:       norm.Manifest,
		ManifestSHA256: norm.ManifestSHA256,
		ManifestSize:   norm.ManifestSize,
		Err:            norm.Err,
	}) && !allCommittedProvidersFailed(attempts) {
		agg.Failed = true
		if firstErr == nil {
			firstErr, firstReason = norm.Err, "normalization_uncommitted"
		}
	}
	if agg.PublishStageErr != nil {
		agg.Failed = true
		if firstErr == nil {
			firstErr, firstReason = agg.PublishStageErr, "finalization_failed"
		}
	}
	printPreviews(env.Printer, agg)
	printSummary(env.Printer, agg)
	agg.Completed = true
	logRunCompleted(agg, firstReason, firstErr)
	if agg.Failed {
		return agg, firstErr
	}
	return agg, nil
}

func providerCommitted(attempt ProviderAttempt) bool {
	return stage.ManifestCommitted(stage.ProviderResult{Manifest: attempt.Manifest, ManifestSHA256: attempt.ManifestSHA256, ManifestSize: attempt.ManifestSize})
}

func allCommittedProvidersFailed(attempts []ProviderAttempt) bool {
	if len(attempts) == 0 {
		return false
	}
	for _, attempt := range attempts {
		if !providerCommitted(attempt) {
			return false
		}
		if attempt.Manifest.Outcome != "failed" {
			return false
		}
	}
	return true
}

func runProvider(ctx context.Context, opts Options, env Env, agg Result, prepared prepare.Result, provider, attemptID string) ProviderAttempt {
	started := env.Now()
	ctx = telemetry.Local(ctx, "review", agg.RunID)
	ctx = telemetry.Reviewer(ctx, provider, provider, attemptID)
	telemetry.RecordMeasurements(ctx)
	telemetry.RecordTaskMetadata(ctx)
	if !artifacts.ValidID(attemptID) {
		return failedAttempt(provider, "", started, env.Now(), reviewer.LaunchFailed, "attempt id could not be minted")
	}
	base := filepath.Join(agg.RunDir, "providers", provider)
	inputDir := filepath.Join(base, "input")
	checkoutDir := filepath.Join(base, "checkout")
	outputDir := filepath.Join(base, "output")
	attempt := ProviderAttempt{Provider: provider, AttemptID: attemptID}
	var capture *reviewer.SealedEvidence
	selection, label := containerrun.Defaults[provider], ""
	if prepared.Manifest.Settings != nil {
		instance, ok := prepared.Manifest.Settings.Settings.FindInstance(provider)
		if !ok {
			return failedAttempt(provider, attemptID, started, env.Now(), reviewer.InvalidRequest, "selected reviewer instance is missing")
		}
		selection, label = instance.Selection, instance.Label
	}
	manifest := stage.NewProviderManifest(agg.RunID, provider, attemptID, selection.Model, selection.Reasoning, prepared.ManifestSHA256, prepared.ManifestSize, started)
	// Record the configuration that ran, as the hosted review stage does.
	manifest.ReviewIntensity, manifest.ReviewerLabel = selection.ReviewIntensity, label

	phase := telemetry.StartStage(ctx, "create_output_directory")
	err := os.MkdirAll(outputDir, 0o755)
	phase(err)
	if err != nil {
		return finishAttempt(ctx, env, opts, attempt, manifest, started, capture, nil, reviewerClass(provider, reviewer.LaunchFailed, "output", "output directory could not be created"))
	}

	phase = telemetry.StartStage(ctx, "download_snapshot")
	err = stage.ConsumePrepared(ctx, env.Store, opts.Bucket, inputDir, prepared)
	phase(err)
	if err != nil {
		return finishAttempt(ctx, env, opts, attempt, manifest, started, capture, nil, reviewerClass(provider, ClassificationArtifactTransfer, "s3-download", "verified S3 input could not be consumed"))
	}

	phase = telemetry.StartStage(ctx, "verify_checkout")
	err = stage.ExtractAndVerifyCheckout(ctx, provider, filepath.Join(inputDir, "checkout.tar.gz"), checkoutDir, prepared.HeadCommit)
	phase(err)
	if err != nil {
		return finishAttempt(ctx, env, opts, attempt, manifest, started, capture, nil, err)
	}

	auth := containerrun.AuthPath(opts.RepoRoot, provider)
	if provider == reviewer.Antigravity {
		if _, err := os.Stat(auth); err != nil {
			return finishAttempt(ctx, env, opts, attempt, manifest, started, capture, nil, reviewerClass(provider, reviewer.AuthenticationRequired, "auth-source", "subscription auth source is absent"))
		}
	} else if !(provider == reviewer.Claude && os.Getenv("MAR_CLAUDE_SETUP_TOKEN_FILE") != "") && !reviewer.HasRequiredCredentials(provider, auth) {
		return finishAttempt(ctx, env, opts, attempt, manifest, started, capture, nil, reviewerClass(provider, reviewer.AuthenticationRequired, "auth-source", "subscription auth source is absent"))
	}
	job := containerrun.Job{
		Provider:          provider,
		Name:              containerrun.ContainerName("pr", agg.RunID, provider),
		Image:             containerrun.ImageName(provider),
		Auth:              auth,
		Checkout:          checkoutDir,
		OutputDir:         outputDir,
		OutputFile:        "native-output",
		CaptureInvocation: attemptID,
		Base:              prepared.BaseCommit,
		Head:              prepared.HeadCommit,
		Model:             selection.Model,
		Reasoning:         selection.Reasoning,
		ReviewIntensity:   selection.ReviewIntensity,
	}
	if provider == reviewer.Claude {
		job.ClaudeSetupTokenFile = os.Getenv("MAR_CLAUDE_SETUP_TOKEN_FILE")
	}
	var secret containerrun.SecretProjection
	if provider == reviewer.Antigravity {
		var secretErr error
		secret, secretErr = env.ProjectSecret(ctx, opts.RepoRoot)
		if secretErr != nil {
			class := reviewer.LaunchFailed
			if errors.Is(secretErr, context.DeadlineExceeded) || errors.Is(secretErr, context.Canceled) {
				class = reviewer.Classify(secretErr)
			}
			return finishAttempt(ctx, env, opts, attempt, manifest, started, capture, nil, reviewerClass(provider, class, "auth-source", "subscription secret could not be projected"))
		}
		secret.LogUnavailable("run_id", agg.RunID, logctx.ProviderAttemptID, attemptID)
		if secret.Cleanup != nil {
			defer secret.Cleanup()
		}
		job.SecretFile = secret.Path
	}

	prefix, err := artifacts.RunKey(agg.RunID, manifests.ReviewPrefix(provider, provider, attemptID))
	if err != nil {
		return failedAttempt(provider, attemptID, started, env.Now(), reviewer.InvalidRequest, "invalid attempt identity")
	}
	finishEvidence := stage.MirrorReviewCapture(ctx, env.Store, opts.Bucket, prefix+"/output", filepath.Join(outputDir, "evidence"), attemptID)
	finishContainer := telemetry.StartStage(ctx, "native_review")
	_, runErr := env.RunContainer(ctx, job)
	finishContainer(runErr)
	containerFailed := runErr != nil
	phase = telemetry.StartStage(ctx, "drain_capture")
	capture, evidenceErr := finishEvidence()
	phase(evidenceErr)
	if capture != nil && capture.Metadata.Provider == "" {
		capture.Metadata.Provider, capture.Metadata.Model, capture.Metadata.Reasoning = provider, selection.Model, selection.Reasoning
	}
	if evidenceErr != nil {
		slog.WarnContext(ctx, "evidence_mirror_failed", "run_id", agg.RunID, "provider", provider, logctx.ProviderAttemptID, attemptID, logctx.CauseOf(evidenceErr).Attr())
		if containerFailed {
			runErr = reviewer.WithSecondary(runErr, reviewerClass(provider, ClassificationArtifactTransfer, "evidence", "sealed local capture could not be verified"))
		}
	}
	outputPath := filepath.Join(outputDir, "native-output")
	phase = telemetry.StartStage(ctx, "inspect_native_output")
	inspected, inspectErr := reviewer.InspectNativeFile(provider, outputPath)
	phase(inspectErr)
	if runErr != nil {
		var containerExit *containerrun.ExitError
		if errors.As(runErr, &containerExit) {
			code := containerExit.Code
			manifest.ContainerExitCode = &code
		}
		if inspected.Body != nil {
			zero(inspected.Body)
			inspected.Body = nil
			_ = os.Remove(outputPath)
		}
		class := reviewer.Classify(runErr)
		if class == reviewer.TimedOut || class == reviewer.Cancelled {
			return finishAttempt(ctx, env, opts, attempt, manifest, started, capture, &inspected, reviewerClass(provider, class, "docker-wait", runErr.Error()))
		}
		if containerFailed {
			if statusErr := containerrun.ReadStatusFile(outputDir, provider, false); statusErr != nil {
				return finishAttempt(ctx, env, opts, attempt, manifest, started, capture, &inspected, secret.ExplainAuthFailure(provider, reviewer.WithSecondary(statusErr, runErr)))
			}
		}
		return finishAttempt(ctx, env, opts, attempt, manifest, started, capture, &inspected, secret.ExplainAuthFailure(provider, classifyRunFailure(provider, runErr)))
	}
	if inspectErr != nil {
		return finishAttempt(ctx, env, opts, attempt, manifest, started, capture, &inspected, inspectErr)
	}
	checkCtx := ctx
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		checkCtx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
	}
	manifest.CheckoutIntegrity = stage.CheckoutIntegrity(checkCtx, checkoutDir, prepared.HeadCommit)
	if manifest.CheckoutIntegrity != "clean" {
		if inspected.Body != nil {
			zero(inspected.Body)
			inspected.Body = nil
		}
		_ = os.Remove(outputPath)
		return finishAttempt(ctx, env, opts, attempt, manifest, started, capture, &inspected, reviewerClass(provider, reviewer.InvalidOutput, "checkout", "provider mutated the reviewed checkout"))
	}
	return finishAttempt(ctx, env, opts, attempt, manifest, started, capture, &inspected, nil)
}

// logProviderCompleted emits one structured record per provider branch so a
// local run can be correlated and each failure told apart without the table.
func logProviderCompleted(runID string, attempt ProviderAttempt) {
	attrs := []any{
		"run_id", runID,
		"provider", attempt.Provider,
		logctx.ProviderAttemptID, attempt.AttemptID,
		"outcome", attempt.Manifest.Outcome,
		"classification", attempt.Manifest.Classification,
		"committed", providerCommitted(attempt),
		"extraction", string(attempt.NormalizationStatus),
	}
	if attempt.Err != nil {
		attrs = append(attrs, "phase", failurePhase(attempt.Err), "detail", reviewer.FailureMessage(attempt.Err))
	}
	if attempt.Normalization.Err != nil {
		attrs = append(attrs, "extraction_classification", string(reviewer.Classify(attempt.Normalization.Err)), "extraction_detail", reviewer.FailureMessage(attempt.Normalization.Err))
	}
	if attempt.Err != nil || !providerCommitted(attempt) || attempt.Normalization.Err != nil {
		slog.Warn("review_pr_provider_completed", attrs...)
		return
	}
}

// logRunCompleted records the aggregate result and the first failure: which
// stage failed (reason), its phase and detail, and its reviewer classification
// when it has one.
func logRunCompleted(agg Result, reason string, firstErr error) {
	attrs := []any{"run_id", agg.RunID, "failed", agg.Failed, "run_dir", agg.RunDir, "publication", publicationSummary(agg)}
	if agg.Consolidation != nil {
		attrs = append(attrs, "normalization_attempt_id", agg.Consolidation.AttemptID)
	}
	if !agg.Failed {
		return
	}
	if class, ok := failureClassification(firstErr); ok {
		attrs = append(attrs, "classification", string(class))
	}
	attrs = append(attrs, "reason", reason)
	attrs = append(attrs, "phase", failurePhase(firstErr), "detail", reviewer.FailureMessage(firstErr))
	slog.Error("review_pr_completed", attrs...)
}

// failureClassification is the reviewer classification of a provider,
// normalization or consolidation failure, or of a deadline or cancellation.
// Any other failure (a Publish task error) has no reviewer classification;
// reviewer.Classify would mislabel it native_failed.
func failureClassification(err error) (reviewer.Classification, bool) {
	var classified *reviewer.Error
	if errors.As(err, &classified) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return reviewer.Classify(err), true
	}
	return "", false
}

// failurePhase is the recorded phase of a classified reviewer or Publish task
// failure, or "" when the error carries none.
func failurePhase(err error) string {
	var classified *reviewer.Error
	if errors.As(err, &classified) {
		return classified.Phase
	}
	var publishErr *publish.Error
	if errors.As(err, &publishErr) {
		return publishErr.Phase
	}
	return ""
}

func finishAttempt(ctx context.Context, env Env, opts Options, attempt ProviderAttempt, manifest AttemptManifest, started time.Time, capture *reviewer.SealedEvidence, inspected *reviewer.InspectedOutput, runErr error) ProviderAttempt {
	committed := stage.CommitProvider(ctx, stage.ProviderCommit{
		Store:     env.Store,
		Now:       env.Now,
		Bucket:    opts.Bucket,
		Manifest:  manifest,
		Started:   started,
		Inspected: inspected,
		RunErr:    runErr,
		Capture:   capture,
	})
	attempt.Manifest = committed.Manifest
	attempt.ManifestSHA256 = committed.ManifestSHA256
	attempt.ManifestSize = committed.ManifestSize
	attempt.Err = committed.Err
	return attempt
}

func failedAttempt(provider, attemptID string, started, completed time.Time, class reviewer.Classification, message string) ProviderAttempt {
	failed := stage.FailedProvider(provider, attemptID, started, completed, class, message)
	return ProviderAttempt{
		Provider:  provider,
		AttemptID: attemptID,
		Err:       failed.Err,
		Manifest:  failed.Manifest,
	}
}

func reviewerClass(provider string, class reviewer.Classification, phase, message string) error {
	return &reviewer.Error{Provider: provider, Classification: class, Phase: phase, Message: message}
}

func zero(buf []byte) {
	for i := range buf {
		buf[i] = 0
	}
}

func publishRun(ctx context.Context, opts Options, env Env, agg *Result) {
	req, err := requestFromRun(opts.Bucket, *agg)
	if err != nil {
		agg.PublishStageErr = err
		return
	}
	if err := writePublishRequest(agg.RunDir, req); err != nil {
		agg.PublishStageErr = err
		return
	}
	publishCtx, cancelPublish := context.WithTimeout(ctx, publish.DefaultTimeout)
	defer cancelPublish()
	result, err := publish.Run(publishCtx, req, publish.Deps{
		Store:       env.Store,
		DB:          env.Database,
		Publisher:   env.Publisher,
		Now:         env.Now,
		AfterGitHub: env.AfterGitHub,
	})
	if err != nil {
		agg.PublishStageErr = err
		if result.Created || result.Reused {
			// GitHub holds this run's review even though publication failed;
			// keep that fact for the summary.
			agg.Publish = &result
		}
		return
	}
	agg.Publish = &result
}

func requestFromRun(bucket string, agg Result) (publish.Request, error) {
	if len(agg.Attempts) < 1 {
		return publish.Request{}, fail("manifest", "completion manifest was not committed")
	}
	req := publish.Request{
		Bucket: bucket,
		RunID:  agg.RunID,
		RunManifest: objectID(
			agg.Attempts[0].Manifest.Input.RunManifestPath,
			agg.Attempts[0].Manifest.Input.RunManifestSizeBytes,
			agg.Attempts[0].Manifest.Input.RunManifestSHA256,
		),
	}
	anySuccess := false
	for _, attempt := range agg.Attempts {
		if attempt.ManifestSHA256 == "" || attempt.ManifestSize < 1 || !artifacts.ValidID(attempt.AttemptID) {
			return publish.Request{}, fail("manifest", "provider completion manifest is missing")
		}
		req.ProviderAttempts = append(req.ProviderAttempts, publish.ProviderAttemptRef{
			Provider:   attempt.Provider,
			ReviewerID: attempt.Manifest.ReviewerID,
			Attempt: objectID(
				manifests.ReviewResultPath(attempt.Manifest.Provider, attempt.Manifest.ReviewerKey(), attempt.AttemptID),
				attempt.ManifestSize,
				attempt.ManifestSHA256,
			),
		})
		if attempt.Manifest.Outcome == "success" {
			anySuccess = true
		}
	}
	if anySuccess {
		if agg.Consolidation == nil || agg.Consolidation.ManifestSHA256 == "" || agg.Consolidation.ManifestSize < 1 || !artifacts.ValidID(agg.Consolidation.AttemptID) {
			return publish.Request{}, fail("manifest", "consolidation completion manifest was not committed")
		}
		id := objectID(
			manifests.ConsolidateResultPath(agg.Consolidation.AttemptID),
			agg.Consolidation.ManifestSize,
			agg.Consolidation.ManifestSHA256,
		)
		req.ConsolidationAttempt = &id
	}
	return req, nil
}

func writePublishRequest(runDir string, req publish.Request) error {
	raw, err := publish.EncodeRequest(req)
	if err != nil {
		return err
	}
	path := filepath.Join(runDir, "finalize.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return fail("manifest", "publication request could not be written")
	}
	return nil
}

func objectID(path string, size int64, sha string) manifests.ObjectIdentity {
	return manifests.ObjectIdentity{Path: path, SizeBytes: size, SHA256: sha}
}

func fail(phase, message string) error {
	return &publish.Error{Phase: phase, Message: message}
}
