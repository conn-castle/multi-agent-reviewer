package demo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// Options configures demo-native.
type Options struct {
	RepoRoot             string
	Providers            []string
	ShortTimeoutProvider string
	Timeout              time.Duration
}

// Result is the aggregate demo outcome.
type Result struct {
	RunID      string
	RunDir     string
	Results    []providerResult
	Failed     bool
	ShortProof *StopProof
	// Reason is the stable snake_case reason of a run that ended before
	// completion (invalid options, image build, fixture or checkout failure),
	// so the caller's failure record differentiates it without parsing the
	// detail. It is empty for a completed run.
	Reason string
	// Completed is true when Run reached its end and logged
	// demo_native_completed, which already records any failure; the caller
	// must not log that failure a second time.
	Completed bool
}

// StopProof records that a named container is gone and every host PID
// observed in that container before termination is gone.
type StopProof struct {
	Provider          string
	Container         string
	ContainerAbsent   bool
	HostProcessesGone bool
	HostPIDCount      int
}

func (r Result) ExitCode() int {
	if r.Failed {
		return 1
	}
	return 0
}

// Run executes the native four-provider demo, or a single-provider short
// timeout proof when those flags are set.
func Run(ctx context.Context, opts Options) (Result, error) {
	return run(ctx, opts, containerrun.BuildImages)
}

// run keeps the image-preparation boundary explicit for orchestration fixtures;
// production Run always builds and prepares native runtimes.
func run(ctx context.Context, opts Options, buildImages func(context.Context, string, string, []string) error) (Result, error) {
	if opts.RepoRoot == "" {
		wd, err := os.Getwd()
		if err != nil {
			return Result{Reason: "working_directory_unavailable"}, failure.Wrap("the working directory could not be determined", err)
		}
		opts.RepoRoot = wd
	}
	if opts.Timeout <= 0 {
		opts.Timeout = reviewer.DefaultTimeout
	}

	providers, err := selectedProviders(opts.Providers, opts.ShortTimeoutProvider)
	if err != nil {
		return Result{Reason: "options_invalid"}, err
	}

	runID := newRunID(time.Now())
	// Records logged with ctx (image builds, containers, providers) carry the
	// run's correlation.
	ctx = logctx.With(ctx, "run_id", runID)
	runDir := filepath.Join(opts.RepoRoot, ".agent-layer", "tmp", "native-demo-"+runID)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return Result{RunID: runID, Reason: "run_directory_unavailable"}, failure.Wrap("run directory could not be created", err)
	}

	printer := &statePrinter{}
	printer.Line("run directory: " + runDir)

	if err := buildImages(ctx, opts.RepoRoot, runDir, providers); err != nil {
		if ctx.Err() != nil {
			return Result{RunID: runID, RunDir: runDir, Reason: "interrupted"}, ctx.Err()
		}
		return Result{RunID: runID, RunDir: runDir, Reason: "image_build_failed"}, err
	}
	printer.Line("provider images built")

	fixture, err := materializeFixture(runDir, filepath.Join(opts.RepoRoot, "fixtures"))
	if err != nil {
		return Result{RunID: runID, RunDir: runDir, Reason: "fixture_unavailable"}, err
	}

	for _, provider := range providers {
		checkout := filepath.Join(runDir, "providers", provider, "checkout")
		if err := cloneCheckout(runDir, fixture.RepoDir, checkout); err != nil {
			return Result{RunID: runID, RunDir: runDir, Reason: "checkout_failed"}, failure.Wrap(provider+" checkout: "+failure.Message(err), err)
		}
		head, err := gitOutput(runDir, checkout, "rev-parse", "HEAD")
		if err != nil {
			return Result{RunID: runID, RunDir: runDir, Reason: "checkout_failed"}, err
		}
		tree, err := gitOutput(runDir, checkout, "rev-parse", "HEAD^{tree}")
		if err != nil {
			return Result{RunID: runID, RunDir: runDir, Reason: "checkout_failed"}, err
		}
		if head != fixture.HeadCommit || tree != fixture.HeadTree {
			return Result{RunID: runID, RunDir: runDir, Reason: "fixture_identity_mismatch"}, failure.New(provider + " fixture identity mismatch")
		}
	}

	reviewCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	results := make([]providerResult, len(providers))
	var wg sync.WaitGroup
	for i, provider := range providers {
		wg.Add(1)
		go func(i int, provider string) {
			defer wg.Done()
			results[i] = runProvider(reviewCtx, opts.RepoRoot, runDir, runID, fixture, provider, provider == opts.ShortTimeoutProvider, printer)
		}(i, provider)
	}
	wg.Wait()

	agg := Result{RunID: runID, RunDir: runDir, Results: results}
	var firstErr error
	failedProviders := []string{}
	for i := range results {
		failed := false
		class := reviewer.Classify(results[i].Err)
		isShortProof := opts.ShortTimeoutProvider == results[i].Provider
		if isShortProof {
			proofCtx, cancelProof := context.WithTimeout(context.Background(), containerrun.CleanupTimeout)
			absent, absentErr := containerrun.ContainerAbsent(proofCtx, results[i].Container)
			cancelProof()
			agg.ShortProof = &StopProof{
				Provider:          results[i].Provider,
				Container:         results[i].Container,
				ContainerAbsent:   absent && absentErr == nil,
				HostProcessesGone: containerrun.HostProcessesGone(results[i].HostPIDs),
				HostPIDCount:      len(results[i].HostPIDs),
			}
			if absentErr != nil || !agg.ShortProof.ContainerAbsent || !agg.ShortProof.HostProcessesGone {
				failed = true
				proofErr := failure.New(fmt.Sprintf("cancellation proof failed: container_absent=%t host_processes_gone=%t captured_pids=%d",
					agg.ShortProof.ContainerAbsent, agg.ShortProof.HostProcessesGone, agg.ShortProof.HostPIDCount))
				if absentErr != nil {
					proofErr = failure.Wrap("cancellation proof failed: container absence could not be confirmed", absentErr)
				}
				if firstErr == nil {
					firstErr = proofErr
				}
			} else if class != reviewer.TimedOut && class != reviewer.Cancelled {
				failed = true
				if firstErr == nil {
					if results[i].Err != nil {
						firstErr = results[i].Err
					} else {
						firstErr = failure.New("cancellation proof failed: provider completed before timeout")
					}
				}
			}
		} else if class != reviewer.Success {
			failed = true
			if firstErr == nil {
				firstErr = results[i].Err
			}
		}
		if failed {
			agg.Failed = true
			failedProviders = append(failedProviders, results[i].Provider)
		}
	}
	// A comparison-write failure fails the run but never replaces an earlier
	// provider failure: the first failure stays the detail and the record
	// says separately that the comparison is missing.
	comparisonErr := writeComparison(runDir, results)
	if comparisonErr != nil {
		agg.Failed = true
		comparisonErr = failure.Wrap("provider comparison could not be written", comparisonErr)
		firstErr = errors.Join(firstErr, comparisonErr)
	}
	printAggregate(printer, agg)
	agg.Completed = true
	logRunCompleted(ctx, agg, failedProviders, comparisonErr == nil, firstErr)
	if agg.Failed {
		return agg, firstErr
	}
	return agg, nil
}

// logRunCompleted records the aggregate demo result: INFO when every provider
// met its expectation, otherwise ERROR with the failed providers, whether the
// provider comparison was written, and the first failure's detail. Each
// provider's own record is demo_native_provider_completed.
func logRunCompleted(ctx context.Context, agg Result, failedProviders []string, comparisonWritten bool, firstErr error) {
	attrs := []any{"run_dir", agg.RunDir, "failed", agg.Failed, "failed_providers", failedProviders, "comparison_written", comparisonWritten}
	if !agg.Failed {
		slog.InfoContext(ctx, "demo_native_completed", attrs...)
		return
	}
	attrs = append(attrs, "detail", reviewer.FailureMessage(firstErr))
	var classified *reviewer.Error
	if errors.As(firstErr, &classified) {
		attrs = append(attrs, "classification", string(classified.Classification), "phase", classified.Phase)
	}
	slog.ErrorContext(ctx, "demo_native_completed", attrs...)
}

func selectedProviders(requested []string, shortTimeoutProvider string) ([]string, error) {
	if shortTimeoutProvider != "" {
		if len(requested) != 0 {
			return nil, failure.New("provider selection cannot be combined with a short-timeout provider")
		}
		if !reviewsettings.Known(shortTimeoutProvider) {
			return nil, failure.New("short-timeout provider is not a known provider (" + strings.Join(reviewsettings.Providers, ", ") + ")")
		}
		return []string{shortTimeoutProvider}, nil
	}
	return reviewer.SelectIDs(requested)
}

// runProvider runs one provider. expectTimeout marks the short-timeout
// provider, whose timeout or cancellation is the expected outcome.
func runProvider(ctx context.Context, repoRoot, runDir, runID string, fixture Fixture, provider string, expectTimeout bool, printer *statePrinter) providerResult {
	ctx = logctx.With(ctx, "run_id", runID)
	started := timeNow()
	selection := containerrun.Defaults[provider]
	base := filepath.Join(runDir, "providers", provider)
	checkout := filepath.Join(base, "checkout")
	outputDir := filepath.Join(base, "output")
	auth := containerrun.AuthPath(repoRoot, provider)
	name := containerrun.ContainerName("native", runID, provider)
	result := providerResult{
		Provider:  provider,
		Container: name,
		Output:    filepath.Join(outputDir, "native-output"),
		Manifest: Manifest{
			Provider:          provider,
			BaseCommit:        fixture.BaseCommit,
			HeadCommit:        fixture.HeadCommit,
			CheckoutDigest:    fixture.HeadTree,
			Model:             selection.Model,
			Reasoning:         selection.Reasoning,
			ReviewIntensity:   selection.ReviewIntensity,
			StartedAt:         started.Format(time.RFC3339),
			Termination:       string(reviewer.LaunchFailed),
			CheckoutIntegrity: "unknown",
		},
	}
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		result.Err = reviewerClass(reviewer.LaunchFailed, provider, "output", "output directory could not be created")
		finalizeProvider(ctx, runDir, checkout, fixture, started, expectTimeout, &result, printer)
		return result
	}
	printer.Event(provider, "started")
	if provider == reviewer.Antigravity {
		if _, err := os.Stat(auth); err != nil {
			result.Err = reviewerClass(reviewer.AuthenticationRequired, provider, "auth-source", "subscription auth source is absent")
			finalizeProvider(ctx, runDir, checkout, fixture, started, expectTimeout, &result, printer)
			return result
		}
	} else if !(provider == reviewer.Claude && os.Getenv("MAR_CLAUDE_SETUP_TOKEN_FILE") != "") && !reviewer.HasRequiredCredentials(provider, auth) {
		result.Err = reviewerClass(reviewer.AuthenticationRequired, provider, "auth-source", "subscription auth source is absent")
		finalizeProvider(ctx, runDir, checkout, fixture, started, expectTimeout, &result, printer)
		return result
	}

	job := containerrun.Job{
		Provider:        provider,
		Name:            name,
		Image:           containerrun.ImageName(provider),
		Auth:            auth,
		Checkout:        checkout,
		OutputDir:       outputDir,
		OutputFile:      "native-output",
		Base:            fixture.BaseCommit,
		Head:            fixture.HeadCommit,
		Model:           selection.Model,
		Reasoning:       selection.Reasoning,
		ReviewIntensity: selection.ReviewIntensity,
	}
	if provider == reviewer.Claude {
		job.ClaudeSetupTokenFile = os.Getenv("MAR_CLAUDE_SETUP_TOKEN_FILE")
	}
	var secret containerrun.SecretProjection
	if provider == reviewer.Antigravity {
		var secretErr error
		secret, secretErr = containerrun.ProjectAntigravitySecret(ctx, repoRoot)
		if secretErr != nil {
			if ctx.Err() != nil {
				result.Err = containerrun.ClassifyWait(provider, ctx.Err())
			} else {
				result.Err = reviewerClass(reviewer.LaunchFailed, provider, "auth-source", "subscription secret could not be projected")
			}
			finalizeProvider(ctx, runDir, checkout, fixture, started, expectTimeout, &result, printer)
			return result
		}
		secret.LogUnavailable("run_id", runID, "container", name)
		if secret.Cleanup != nil {
			defer secret.Cleanup()
		}
		job.SecretFile = secret.Path
	}
	pids, runErr := containerrun.Run(ctx, job)
	result.HostPIDs = pids
	if runErr != nil {
		if errors.Is(runErr, context.DeadlineExceeded) || errors.Is(runErr, context.Canceled) {
			// The orchestrator owns the deadline. A container may handle Docker's
			// termination signal and write "cancelled", but that must not hide the
			// host-side timeout which caused the termination.
			result.Err = containerrun.ClassifyWait(provider, runErr)
		} else if statusErr := containerrun.ReadStatusFile(outputDir, provider, false); statusErr != nil {
			result.Err = secret.ExplainAuthFailure(provider, statusErr)
		} else {
			result.Err = containerrun.ClassifyWait(provider, runErr)
		}
	} else if statusErr := containerrun.ReadStatusFile(outputDir, provider, true); statusErr != nil {
		result.Err = secret.ExplainAuthFailure(provider, statusErr)
	} else if _, _, err := artifactMeta(result.Output); err != nil {
		result.Err = reviewerClass(reviewer.InvalidOutput, provider, "output", "native output is missing")
	}
	finalizeProvider(ctx, runDir, checkout, fixture, started, expectTimeout, &result, printer)
	return result
}

func finalizeProvider(ctx context.Context, runDir, checkout string, fixture Fixture, started time.Time, expectTimeout bool, result *providerResult, printer *statePrinter) {
	completed := timeNow()
	result.Elapsed = completed.Sub(started)
	integrity, integrityErr := checkoutIntegrity(runDir, checkout, fixture.HeadCommit, fixture.HeadTree)
	if integrityErr != nil {
		integrity = "unknown"
	}
	if size, sum, err := artifactMeta(result.Output); err == nil {
		result.Manifest.ArtifactRelativePath = relativeArtifact(runDir, result.Output)
		result.Manifest.ArtifactSizeBytes = size
		result.Manifest.ArtifactSHA256 = sum
	}
	class := reviewer.Classify(result.Err)
	var providerErr *reviewer.Error
	if errors.As(result.Err, &providerErr) {
		result.Manifest.NativeExitCode = providerErr.ExitCode
		result.Manifest.NativeSignal = providerErr.Signal
	}
	if class == reviewer.Success && result.Manifest.ArtifactRelativePath == "" {
		result.Err = reviewerClass(reviewer.InvalidOutput, result.Provider, "output", "native output is missing")
		class = reviewer.InvalidOutput
	}
	if integrity != "clean" {
		if class == reviewer.Success {
			result.Err = reviewerClass(reviewer.NativeFailed, result.Provider, "checkout-integrity", "checkout integrity is "+integrity)
			class = reviewer.NativeFailed
		} else if result.Err == nil {
			result.Err = reviewerClass(reviewer.NativeFailed, result.Provider, "checkout-integrity", "checkout integrity is "+integrity)
			class = reviewer.NativeFailed
		}
	}
	result.Manifest.CompletedAt = completed.Format(time.RFC3339)
	result.Manifest.Elapsed = result.Elapsed.Round(time.Millisecond).String()
	result.Manifest.Termination = string(class)
	result.Manifest.Outcome = outcomeOf(class)
	result.Manifest.CheckoutIntegrity = integrity
	recordFailure(&result.Manifest, result.Err)
	if err := writeManifest(filepath.Join(runDir, "providers", result.Provider, "output", "manifest.json"), result.Manifest); err != nil {
		result.Err = reviewerClass(reviewer.LaunchFailed, result.Provider, "manifest", "manifest could not be written")
		class = reviewer.LaunchFailed
		result.Manifest.Termination = string(class)
		result.Manifest.Outcome = outcomeOf(class)
		recordFailure(&result.Manifest, result.Err)
	}
	extra := []string{result.Manifest.Elapsed, integrity}
	if result.Manifest.FailurePhase != "" {
		extra = append(extra, "phase="+result.Manifest.FailurePhase)
	}
	printer.Event(result.Provider, string(class), extra...)
	logProviderCompleted(ctx, *result, class, expectTimeout)
}

// logProviderCompleted emits one structured record per provider: INFO on
// success or on the short-timeout provider's expected timeout, WARN on any
// other failure (the aggregate demo_native_completed is the run's ERROR, and
// also reports a failed cancellation proof), with the provider's own
// classification, phase and detail.
func logProviderCompleted(ctx context.Context, result providerResult, class reviewer.Classification, expectTimeout bool) {
	attrs := []any{"provider", result.Provider, "container", result.Container, "classification", string(class),
		"elapsed_ms", result.Elapsed.Milliseconds(), "checkout_integrity", result.Manifest.CheckoutIntegrity}
	if expectTimeout {
		attrs = append(attrs, "expected_timeout", true)
	}
	if result.Err == nil {
		slog.InfoContext(ctx, "demo_native_provider_completed", attrs...)
		return
	}
	attrs = append(attrs, "phase", result.Manifest.FailurePhase, "detail", reviewer.FailureMessage(result.Err))
	level := slog.LevelWarn
	if expectTimeout && (class == reviewer.TimedOut || class == reviewer.Cancelled) {
		level = slog.LevelInfo
	}
	if result.Manifest.NativeExitCode != nil {
		attrs = append(attrs, "exit_code", *result.Manifest.NativeExitCode)
	}
	if result.Manifest.NativeSignal != "" {
		attrs = append(attrs, "signal", result.Manifest.NativeSignal)
	}
	slog.Log(ctx, level, "demo_native_provider_completed", attrs...)
}

// recordFailure keeps each provider's own failure phase and MAR-authored
// message in its manifest, so every failed provider stays diagnosable.
func recordFailure(manifest *Manifest, err error) {
	manifest.FailurePhase = ""
	manifest.Failure = ""
	if err == nil {
		return
	}
	var classified *reviewer.Error
	if errors.As(err, &classified) {
		manifest.FailurePhase = classified.Phase
	}
	manifest.Failure = reviewer.FailureMessage(err)
}

func reviewerClass(class reviewer.Classification, provider, phase, message string) error {
	return &reviewer.Error{Provider: provider, Classification: class, Phase: phase, Message: message}
}

func timeNow() time.Time { return time.Now().UTC() }
