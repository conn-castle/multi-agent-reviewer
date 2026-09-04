package reviewpr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
	"github.com/conn-castle/multi-agent-reviewer/internal/finalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// Env is the injectable host, S3, and container boundary for review-pr.
type Env struct {
	Store         artifacts.Store
	Region        string
	Now           func() time.Time
	NewID         func() (string, error)
	Prepare       func(context.Context, prepare.Request, prepare.Deps) (prepare.Result, error)
	GitHubAuth    func(context.Context) error
	BuildImages   func(context.Context, string, []string) error
	RunContainer  func(context.Context, containerrun.Job) ([]int, error)
	RunNormalize  func(context.Context, containerrun.NormalizeJob) ([]int, error)
	ProjectSecret func(context.Context, string) (string, func(), error)
	Printer       func(string)
	Database      finalize.Database
	Publisher     finalize.Publisher
	AfterGitHub   func() error
}

// Result is the aggregate review-pr outcome.
type Result struct {
	RunID    string
	RunDir   string
	Bucket   string
	Prefix   string
	Region   string
	Prepared prepare.Result
	Attempts []ProviderAttempt
	Failed   bool
}

// ProviderAttempt is one selected provider's terminal result.
type ProviderAttempt struct {
	Provider       string
	AttemptID      string
	Manifest       AttemptManifest
	ManifestSHA256 string
	ManifestSize   int64
	Err            error
	Normalization  *NormalizationAttempt
	Preview        string
	Finalization   *finalize.Result
	FinalizerErr   error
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
	if e.RunNormalize == nil {
		e.RunNormalize = containerrun.RunNormalize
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
		return Result{}, err
	}
	if opts.RepoRoot == "" {
		wd, err := os.Getwd()
		if err != nil {
			return Result{}, err
		}
		opts.RepoRoot = wd
	}
	owner, name, err := prepare.ParseRepository(opts.Repository)
	if err != nil {
		return Result{}, err
	}

	if err := env.GitHubAuth(ctx); err != nil {
		return Result{}, err
	}
	if env.Store == nil {
		store, region, err := artifacts.LoadDefault(ctx)
		if err != nil {
			return Result{}, err
		}
		env.Store = store
		env.Region = region
	}
	if env.Region == "" {
		return Result{}, fmt.Errorf("AWS Region is not configured")
	}
	if err := env.Store.HeadBucket(ctx, opts.Bucket); err != nil {
		return Result{}, err
	}
	if err := requireCodexAuth(opts.RepoRoot); err != nil {
		return Result{}, err
	}
	schemaBytes, err := loadNormalizeSchema(opts.RepoRoot)
	if err != nil {
		return Result{}, err
	}
	var closeDB func()
	if env.Database == nil {
		db, err := postgres.Open(ctx, postgres.URLFromEnv())
		if err != nil {
			return Result{}, err
		}
		env.Database = db
		closeDB = db.Close
	}
	if closeDB != nil {
		defer closeDB()
	}
	if env.Publisher == nil {
		pub := finalize.NewGitHubPublisher(githubcli.Run)
		if _, err := pub.Identity(ctx); err != nil {
			return Result{}, err
		}
		env.Publisher = pub
	} else if _, err := env.Publisher.Identity(ctx); err != nil {
		return Result{}, err
	}

	runID, err := env.NewID()
	if err != nil || !artifacts.ValidID(runID) {
		return Result{}, fmt.Errorf("run id could not be minted")
	}
	runDir := filepath.Join(opts.RepoRoot, ".agent-layer", "tmp", "review-pr-"+runID)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return Result{}, fmt.Errorf("run directory could not be created")
	}
	agg := Result{RunID: runID, RunDir: runDir, Bucket: opts.Bucket, Prefix: artifacts.RunPrefix(runID), Region: env.Region}
	env.Printer("run id: " + runID)
	env.Printer("s3 prefix: s3://" + opts.Bucket + "/" + agg.Prefix + "/")
	env.Printer("local run directory: " + runDir)

	prepared, err := env.Prepare(ctx, prepare.Request{
		Owner:      owner,
		Name:       name,
		PullNumber: opts.PullNumber,
		Providers:  opts.Providers,
		RunID:      runID,
		WorkDir:    runDir,
	}, prepare.Deps{})
	if err != nil {
		agg.Failed = true
		return agg, err
	}
	agg.Prepared = prepared
	if err := uploadRun(ctx, env.Store, opts.Bucket, prepared, runDir); err != nil {
		agg.Failed = true
		return agg, err
	}

	if err := env.BuildImages(ctx, opts.RepoRoot, withNormalizerImage(opts.Providers)); err != nil {
		agg.Failed = true
		if ctx.Err() != nil {
			return agg, ctx.Err()
		}
		return agg, err
	}

	attempts := make([]ProviderAttempt, len(opts.Providers))
	var wg sync.WaitGroup
	for i, provider := range opts.Providers {
		wg.Add(1)
		go func(i int, provider string) {
			defer wg.Done()
			reviewCtx, cancelReview := context.WithTimeout(ctx, opts.Timeout)
			attempt := runProvider(reviewCtx, opts, env, agg, prepared, provider)
			cancelReview()
			if reviewer.Classify(attempt.Err) == reviewer.Success && attempt.Manifest.NativeOutput != nil {
				normCtx, cancelNorm := context.WithTimeout(ctx, normalize.DefaultTimeout)
				norm := startNormalization(normCtx, opts, env, agg, prepared, attempt, schemaBytes)
				cancelNorm()
				attempt.Normalization = &norm
				if norm.Review != nil {
					attempt.Preview = renderPreview(agg.RunID, attempt.Provider, prepared.HeadCommit, *norm.Review)
				}
			}
			finalizeAttempt(ctx, opts, env, agg, &attempt)
			attempts[i] = attempt
		}(i, provider)
	}
	wg.Wait()
	agg.Attempts = attempts
	var firstErr error
	for _, attempt := range attempts {
		if attempt.FinalizerErr != nil {
			agg.Failed = true
			if firstErr == nil {
				firstErr = finalizerCause(attempt)
			}
			continue
		}
		if isInfrastructureClassification(attempt.Manifest.Classification) {
			agg.Failed = true
			if firstErr == nil {
				firstErr = attempt.Err
			}
		}
		if attempt.Normalization != nil && isInfrastructureClassification(attempt.Normalization.Manifest.Classification) {
			agg.Failed = true
			if firstErr == nil && attempt.Normalization.Err != nil {
				firstErr = attempt.Normalization.Err
			}
		}
	}
	printPreviews(env.Printer, agg)
	printSummary(env.Printer, agg)
	if agg.Failed {
		return agg, firstErr
	}
	return agg, nil
}

func runProvider(ctx context.Context, opts Options, env Env, agg Result, prepared prepare.Result, provider string) ProviderAttempt {
	started := env.Now()
	attemptID, err := env.NewID()
	if err != nil || !artifacts.ValidID(attemptID) {
		return failedAttempt(provider, "", started, env.Now(), reviewer.LaunchFailed, "attempt id could not be minted")
	}
	base := filepath.Join(agg.RunDir, "providers", provider)
	inputDir := filepath.Join(base, "input")
	checkoutDir := filepath.Join(base, "checkout")
	outputDir := filepath.Join(base, "output")
	attempt := ProviderAttempt{Provider: provider, AttemptID: attemptID}
	selection := containerrun.Defaults[provider]
	manifest := AttemptManifest{
		SchemaVersion:     attemptManifestSchema,
		RunID:             agg.RunID,
		ProviderAttemptID: attemptID,
		Provider:          provider,
		Input: InputIdentity{
			RunManifestPath:      "run-manifest.json",
			RunManifestSHA256:    prepared.ManifestSHA256,
			RunManifestSizeBytes: prepared.ManifestSize,
		},
		Model:     selection.Model,
		Reasoning: selection.Reasoning,
		StartedAt: started.Format(time.RFC3339),
	}

	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return finishAttempt(ctx, env, opts, agg, attempt, manifest, started, nil, reviewerClass(provider, reviewer.LaunchFailed, "output", "output directory could not be created"))
	}

	if _, _, err := consumeRun(ctx, env.Store, opts.Bucket, inputDir, prepared); err != nil {
		return finishAttempt(ctx, env, opts, agg, attempt, manifest, started, nil, reviewerClass(provider, ClassificationArtifactTransfer, "s3-download", "verified S3 input could not be consumed"))
	}

	if err := prepare.ExtractCheckout(filepath.Join(inputDir, "checkout.tar.gz"), checkoutDir); err != nil {
		return finishAttempt(ctx, env, opts, agg, attempt, manifest, started, nil, reviewerClass(provider, reviewer.InvalidRequest, "extract", err.Error()))
	}
	head, err := gitRevParse(ctx, checkoutDir)
	if err != nil || head != prepared.HeadCommit {
		return finishAttempt(ctx, env, opts, agg, attempt, manifest, started, nil, reviewerClass(provider, reviewer.InvalidRequest, "checkout", "extracted checkout is not the reviewed head"))
	}
	integrity := checkoutIntegrity(ctx, checkoutDir, prepared.HeadCommit)
	if integrity != "clean" {
		return finishAttempt(ctx, env, opts, agg, attempt, manifest, started, nil, reviewerClass(provider, reviewer.InvalidRequest, "checkout", "extracted checkout is not clean"))
	}

	auth := filepath.Join(opts.RepoRoot, containerrun.AuthDir(provider))
	if _, err := os.Stat(auth); err != nil {
		return finishAttempt(ctx, env, opts, agg, attempt, manifest, started, nil, reviewerClass(provider, reviewer.AuthenticationRequired, "auth-source", "subscription auth source is absent"))
	}
	job := containerrun.Job{
		Provider:   provider,
		Name:       containerrun.ContainerName("pr", agg.RunID, provider),
		Image:      containerrun.ImageName(provider),
		Auth:       auth,
		Checkout:   checkoutDir,
		InputDir:   inputDir,
		OutputDir:  outputDir,
		OutputFile: "native-output",
		Base:       prepared.BaseCommit,
		Head:       prepared.HeadCommit,
		Model:      selection.Model,
		Reasoning:  selection.Reasoning,
	}
	if provider == reviewer.Antigravity {
		secret, cleanup, secretErr := env.ProjectSecret(ctx, opts.RepoRoot)
		if secretErr != nil {
			class := reviewer.LaunchFailed
			if errors.Is(secretErr, context.DeadlineExceeded) || errors.Is(secretErr, context.Canceled) {
				class = reviewer.Classify(secretErr)
			}
			return finishAttempt(ctx, env, opts, agg, attempt, manifest, started, nil, reviewerClass(provider, class, "auth-source", "subscription secret could not be projected"))
		}
		if cleanup != nil {
			defer cleanup()
		}
		job.SecretFile = secret
	}

	_, runErr := env.RunContainer(ctx, job)
	outputPath := filepath.Join(outputDir, "native-output")
	inspected, inspectErr := reviewer.InspectNativeFile(provider, outputPath)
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
			return finishAttempt(ctx, env, opts, agg, attempt, manifest, started, &inspected, reviewerClass(provider, class, "docker-wait", runErr.Error()))
		}
		if statusErr := readStatus(outputDir, provider); statusErr != nil {
			return finishAttempt(ctx, env, opts, agg, attempt, manifest, started, &inspected, statusErr)
		}
		return finishAttempt(ctx, env, opts, agg, attempt, manifest, started, &inspected, reviewerClass(provider, reviewer.Classify(runErr), "docker-wait", "provider container failed"))
	}
	if inspectErr != nil {
		return finishAttempt(ctx, env, opts, agg, attempt, manifest, started, &inspected, inspectErr)
	}
	checkCtx := ctx
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		checkCtx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
	}
	manifest.CheckoutIntegrity = checkoutIntegrity(checkCtx, checkoutDir, prepared.HeadCommit)
	if manifest.CheckoutIntegrity != "clean" {
		if inspected.Body != nil {
			zero(inspected.Body)
			inspected.Body = nil
		}
		_ = os.Remove(outputPath)
		return finishAttempt(ctx, env, opts, agg, attempt, manifest, started, &inspected, reviewerClass(provider, reviewer.InvalidOutput, "checkout", "provider mutated the reviewed checkout"))
	}
	return finishAttempt(ctx, env, opts, agg, attempt, manifest, started, &inspected, nil)
}

func finishAttempt(ctx context.Context, env Env, opts Options, agg Result, attempt ProviderAttempt, manifest AttemptManifest, started time.Time, inspected *reviewer.InspectedOutput, runErr error) ProviderAttempt {
	if inspected != nil && inspected.Body != nil {
		defer zero(inspected.Body)
	}
	completed := env.Now()
	uploadCtx, cancelUpload := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelUpload()
	class := reviewer.Classify(runErr)
	if inspected != nil && inspected.CredentialDetected {
		class = reviewer.CredentialDetected
		runErr = reviewerClass(attempt.Provider, class, "output", inspected.Message)
		manifest.DiscardedNativeOutput = &DiscardedObject{SHA256: inspected.Meta.SHA256, Reason: string(class)}
	} else if inspected != nil && inspected.Classification == reviewer.Success && inspected.Body != nil && runErr == nil {
		manifest.NativeOutput = &RetainedObject{Path: "native-output", SizeBytes: inspected.Meta.Size, SHA256: inspected.Meta.SHA256}
		key, err := artifacts.AttemptKey(agg.RunID, attempt.Provider, attempt.AttemptID, "native-output")
		if err != nil {
			class = ClassificationArtifactTransfer
			runErr = reviewerClass(attempt.Provider, class, "s3-upload", "native output could not be uploaded")
			manifest.NativeOutput = nil
		} else if err := env.Store.PutImmutable(uploadCtx, opts.Bucket, key, bytes.NewReader(inspected.Body), inspected.Meta.Size, inspected.Meta.SHA256, "text/plain; charset=utf-8"); err != nil {
			class = ClassificationArtifactTransfer
			runErr = reviewerClass(attempt.Provider, class, "s3-upload", "native output could not be uploaded")
			manifest.NativeOutput = nil
		}
	} else if runErr == nil {
		class = reviewer.InvalidOutput
		runErr = reviewerClass(attempt.Provider, class, "output", "native output is missing")
	}
	_ = ctx
	var classified *reviewer.Error
	if errors.As(runErr, &classified) {
		manifest.NativeExitCode = classified.ExitCode
		manifest.NativeSignal = classified.Signal
	}
	manifest.CompletedAt = completed.Format(time.RFC3339)
	manifest.ElapsedMS = elapsedMS(started, completed)
	manifest.Classification = string(class)
	manifest.Outcome = outcomeOf(class)
	if manifest.CheckoutIntegrity == "" {
		manifest.CheckoutIntegrity = "unknown"
	}
	raw, err := encodeAttempt(manifest)
	if err != nil {
		manifest = markAttemptUncommitted(manifest)
		attempt.Err = reviewerClass(attempt.Provider, ClassificationArtifactTransfer, "manifest", "attempt manifest could not be encoded")
		attempt.Manifest = manifest
		return attempt
	}
	key, err := artifacts.AttemptKey(agg.RunID, attempt.Provider, attempt.AttemptID, "manifest.json")
	if err != nil {
		manifest = markAttemptUncommitted(manifest)
		attempt.Err = reviewerClass(attempt.Provider, ClassificationArtifactTransfer, "manifest", "attempt manifest could not be uploaded")
		attempt.Manifest = manifest
		return attempt
	}
	size, sum := artifacts.HashBytes(raw)
	if err := env.Store.PutImmutable(uploadCtx, opts.Bucket, key, bytes.NewReader(raw), size, sum, "application/json"); err != nil {
		manifest = markAttemptUncommitted(manifest)
		attempt.Err = reviewerClass(attempt.Provider, ClassificationArtifactTransfer, "manifest", "attempt manifest could not be uploaded")
		attempt.Manifest = manifest
		return attempt
	}
	attempt.Manifest = manifest
	attempt.ManifestSHA256 = sum
	attempt.ManifestSize = size
	attempt.Err = runErr
	return attempt
}

func markAttemptUncommitted(manifest AttemptManifest) AttemptManifest {
	manifest.Outcome = "failed"
	manifest.Classification = string(ClassificationArtifactTransfer)
	manifest.NativeOutput = nil
	manifest.DiscardedNativeOutput = nil
	return manifest
}

func failedAttempt(provider, attemptID string, started, completed time.Time, class reviewer.Classification, message string) ProviderAttempt {
	return ProviderAttempt{
		Provider:  provider,
		AttemptID: attemptID,
		Err:       reviewerClass(provider, class, "launch", message),
		Manifest: AttemptManifest{
			SchemaVersion:     attemptManifestSchema,
			Provider:          provider,
			ProviderAttemptID: attemptID,
			Outcome:           "failed",
			Classification:    string(class),
			StartedAt:         started.Format(time.RFC3339),
			CompletedAt:       completed.Format(time.RFC3339),
			ElapsedMS:         elapsedMS(started, completed),
		},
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

func isInfrastructureClassification(class string) bool {
	return class == string(ClassificationArtifactTransfer)
}

func finalizerCause(attempt ProviderAttempt) error {
	if attempt.Err != nil && isInfrastructureClassification(attempt.Manifest.Classification) {
		return attempt.Err
	}
	return attempt.FinalizerErr
}

func finalizeAttempt(ctx context.Context, opts Options, env Env, agg Result, attempt *ProviderAttempt) {
	req, err := requestFromAttempt(opts.Bucket, agg.RunID, *attempt)
	if err != nil {
		attempt.FinalizerErr = err
		return
	}
	if err := writeFinalizeRequest(agg.RunDir, req); err != nil {
		attempt.FinalizerErr = err
		return
	}
	finalizeCtx, cancelFinalize := context.WithTimeout(ctx, finalize.DefaultTimeout)
	defer cancelFinalize()
	result, err := finalize.Run(finalizeCtx, req, finalize.Deps{
		Store:       env.Store,
		DB:          env.Database,
		Publisher:   env.Publisher,
		Now:         env.Now,
		AfterGitHub: env.AfterGitHub,
	})
	if err != nil {
		attempt.FinalizerErr = err
		return
	}
	attempt.Finalization = &result
}

func requestFromAttempt(bucket, runID string, attempt ProviderAttempt) (finalize.Request, error) {
	if attempt.ManifestSHA256 == "" || attempt.ManifestSize < 1 || !artifacts.ValidID(attempt.AttemptID) {
		return finalize.Request{}, fail("manifest", "completion manifest was not committed")
	}
	req := finalize.Request{
		Bucket:      bucket,
		RunID:       runID,
		Provider:    attempt.Provider,
		RunManifest: objectID(attempt.Manifest.Input.RunManifestPath, attempt.Manifest.Input.RunManifestSizeBytes, attempt.Manifest.Input.RunManifestSHA256),
		ProviderAttempt: objectID(
			"providers/"+attempt.Provider+"/review/"+attempt.AttemptID+"/manifest.json",
			attempt.ManifestSize,
			attempt.ManifestSHA256,
		),
	}
	if attempt.Manifest.Outcome == "success" {
		if attempt.Normalization == nil || attempt.Normalization.ManifestSHA256 == "" || attempt.Normalization.ManifestSize < 1 || !artifacts.ValidID(attempt.Normalization.AttemptID) {
			return finalize.Request{}, fail("manifest", "normalization completion manifest was not committed")
		}
		id := objectID(
			"providers/"+attempt.Provider+"/normalization/"+attempt.Normalization.AttemptID+"/manifest.json",
			attempt.Normalization.ManifestSize,
			attempt.Normalization.ManifestSHA256,
		)
		req.NormalizationAttempt = &id
	}
	return req, nil
}

func writeFinalizeRequest(runDir string, req finalize.Request) error {
	raw, err := finalize.EncodeRequest(req)
	if err != nil {
		return err
	}
	path := filepath.Join(runDir, "finalize-"+req.Provider+".json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return fail("manifest", "finalization request could not be written")
	}
	return nil
}

func objectID(path string, size int64, sha string) manifests.ObjectIdentity {
	return manifests.ObjectIdentity{Path: path, SizeBytes: size, SHA256: sha}
}

func fail(phase, message string) error {
	return &finalize.Error{Phase: phase, Message: message}
}
