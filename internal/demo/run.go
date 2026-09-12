package demo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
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
	RunDir     string
	Results    []providerResult
	Failed     bool
	ShortProof *StopProof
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
	if opts.RepoRoot == "" {
		wd, err := os.Getwd()
		if err != nil {
			return Result{}, err
		}
		opts.RepoRoot = wd
	}
	if opts.Timeout <= 0 {
		opts.Timeout = reviewer.DefaultTimeout
	}

	providers, err := selectedProviders(opts.Providers, opts.ShortTimeoutProvider)
	if err != nil {
		return Result{}, err
	}

	runID := newRunID(time.Now())
	runDir := filepath.Join(opts.RepoRoot, ".agent-layer", "tmp", "native-demo-"+runID)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return Result{}, err
	}

	printer := &statePrinter{}
	printer.Line("run directory: " + runDir)

	if err := containerrun.BuildImages(ctx, opts.RepoRoot, providers); err != nil {
		if ctx.Err() != nil {
			return Result{RunDir: runDir}, ctx.Err()
		}
		return Result{RunDir: runDir}, err
	}
	printer.Line("provider images built")

	fixture, err := materializeFixture(runDir, filepath.Join(opts.RepoRoot, "fixtures"))
	if err != nil {
		return Result{RunDir: runDir}, fmt.Errorf("materialize fixture: %w", err)
	}

	type identity struct {
		head, tree, digest string
	}
	identities := make([]identity, 0, len(providers))
	for _, provider := range providers {
		checkout := filepath.Join(runDir, "providers", provider, "checkout")
		if err := cloneCheckout(fixture.RepoDir, checkout); err != nil {
			return Result{RunDir: runDir}, fmt.Errorf("clone %s: %w", provider, err)
		}
		head, err := gitOutput(checkout, "rev-parse", "HEAD")
		if err != nil {
			return Result{RunDir: runDir}, err
		}
		tree, err := gitOutput(checkout, "rev-parse", "HEAD^{tree}")
		if err != nil {
			return Result{RunDir: runDir}, err
		}
		contextDigest, err := fileSHA256(fixture.ContextPath)
		if err != nil {
			return Result{RunDir: runDir}, err
		}
		identities = append(identities, identity{head: head, tree: tree, digest: contextDigest})
		if head != fixture.HeadCommit || tree != fixture.HeadTree || contextDigest != fixture.ContextDigest {
			return Result{RunDir: runDir}, fmt.Errorf("%s fixture identity mismatch", provider)
		}
	}
	for i := 1; i < len(identities); i++ {
		if identities[i] != identities[0] {
			return Result{RunDir: runDir}, fmt.Errorf("providers received different fixture identities")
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
			results[i] = runProvider(reviewCtx, opts.RepoRoot, runDir, runID, fixture, provider, printer)
		}(i, provider)
	}
	wg.Wait()

	agg := Result{RunDir: runDir, Results: results}
	var firstErr error
	for i := range results {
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
				agg.Failed = true
				proofErr := fmt.Errorf("cancellation proof failed: container_absent=%t host_processes_gone=%t captured_pids=%d",
					agg.ShortProof.ContainerAbsent, agg.ShortProof.HostProcessesGone, agg.ShortProof.HostPIDCount)
				if absentErr != nil {
					proofErr = fmt.Errorf("cancellation proof failed: %w", absentErr)
				}
				if firstErr == nil {
					firstErr = proofErr
				}
			} else if class != reviewer.TimedOut && class != reviewer.Cancelled {
				agg.Failed = true
				if firstErr == nil {
					if results[i].Err != nil {
						firstErr = results[i].Err
					} else {
						firstErr = fmt.Errorf("cancellation proof failed: provider completed before timeout")
					}
				}
			}
		} else if class != reviewer.Success {
			agg.Failed = true
			if firstErr == nil {
				firstErr = results[i].Err
			}
		}
	}
	if err := writeComparison(runDir, results); err != nil {
		agg.Failed = true
		printAggregate(printer, agg)
		return agg, err
	}
	printAggregate(printer, agg)
	if agg.Failed {
		return agg, firstErr
	}
	return agg, nil
}

func selectedProviders(requested []string, shortTimeoutProvider string) ([]string, error) {
	if shortTimeoutProvider != "" {
		if len(requested) != 0 {
			return nil, errors.New("provider selection cannot be combined with a short-timeout provider")
		}
		if containerrun.Defaults[shortTimeoutProvider] == (containerrun.Selection{}) {
			return nil, fmt.Errorf("unknown provider %q", shortTimeoutProvider)
		}
		return []string{shortTimeoutProvider}, nil
	}
	return reviewer.SelectIDs(requested)
}

func runProvider(ctx context.Context, repoRoot, runDir, runID string, fixture Fixture, provider string, printer *statePrinter) providerResult {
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
			CheckoutDigest:    fixture.CheckoutDigest,
			ContextDigest:     fixture.ContextDigest,
			Model:             selection.Model,
			Reasoning:         selection.Reasoning,
			StartedAt:         started.Format(time.RFC3339),
			Termination:       string(reviewer.LaunchFailed),
			CheckoutIntegrity: "unknown",
		},
	}
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		result.Err = reviewerClass(reviewer.LaunchFailed, provider, "output", "output directory could not be created")
		finalizeProvider(runDir, checkout, fixture, started, &result, printer)
		return result
	}
	printer.Event(provider, "started")
	if provider == reviewer.Antigravity {
		if _, err := os.Stat(auth); err != nil {
			result.Err = reviewerClass(reviewer.AuthenticationRequired, provider, "auth-source", "subscription auth source is absent")
			finalizeProvider(runDir, checkout, fixture, started, &result, printer)
			return result
		}
	} else if !(provider == reviewer.Claude && os.Getenv("MAR_CLAUDE_SETUP_TOKEN_FILE") != "") && !reviewer.HasRequiredCredentials(provider, auth) {
		result.Err = reviewerClass(reviewer.AuthenticationRequired, provider, "auth-source", "subscription auth source is absent")
		finalizeProvider(runDir, checkout, fixture, started, &result, printer)
		return result
	}

	job := containerrun.Job{
		Provider:        provider,
		Name:            name,
		Image:           containerrun.ImageName(provider),
		Auth:            auth,
		Checkout:        checkout,
		ContextDir:      filepath.Dir(fixture.ContextPath),
		ContextRel:      filepath.Base(fixture.ContextPath),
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
	if provider == reviewer.Antigravity {
		secretFile, cleanup, secretErr := containerrun.ProjectAntigravitySecret(ctx, repoRoot)
		if secretErr != nil {
			if ctx.Err() != nil {
				result.Err = containerrun.ClassifyWait(provider, ctx.Err())
			} else {
				result.Err = reviewerClass(reviewer.LaunchFailed, provider, "auth-source", "subscription secret could not be projected")
			}
			finalizeProvider(runDir, checkout, fixture, started, &result, printer)
			return result
		}
		if cleanup != nil {
			defer cleanup()
		}
		job.SecretFile = secretFile
	}
	pids, runErr := containerrun.Run(ctx, job)
	result.HostPIDs = pids
	if runErr != nil {
		if errors.Is(runErr, context.DeadlineExceeded) || errors.Is(runErr, context.Canceled) {
			// The orchestrator owns the deadline. A container may handle Docker's
			// termination signal and write "cancelled", but that must not hide the
			// host-side timeout which caused the termination.
			result.Err = containerrun.ClassifyWait(provider, runErr)
		} else if statusErr := readStatusError(outputDir, provider); statusErr != nil {
			result.Err = statusErr
		} else {
			result.Err = containerrun.ClassifyWait(provider, runErr)
		}
	} else if statusErr := readStatusError(outputDir, provider); statusErr != nil {
		result.Err = statusErr
	} else if _, _, err := artifactMeta(result.Output); err != nil {
		result.Err = reviewerClass(reviewer.InvalidOutput, provider, "output", "native output is missing")
	}
	finalizeProvider(runDir, checkout, fixture, started, &result, printer)
	return result
}

func finalizeProvider(runDir, checkout string, fixture Fixture, started time.Time, result *providerResult, printer *statePrinter) {
	completed := timeNow()
	result.Elapsed = completed.Sub(started)
	integrity, integrityErr := checkoutIntegrity(checkout, fixture.HeadCommit, fixture.HeadTree)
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
	if err := writeManifest(filepath.Join(runDir, "providers", result.Provider, "output", "manifest.json"), result.Manifest); err != nil {
		result.Err = reviewerClass(reviewer.LaunchFailed, result.Provider, "manifest", "manifest could not be written")
		class = reviewer.LaunchFailed
		result.Manifest.Termination = string(class)
		result.Manifest.Outcome = outcomeOf(class)
	}
	printer.Event(result.Provider, string(class), result.Manifest.Elapsed, integrity)
}

func readStatusError(outputDir, provider string) error {
	data, err := os.ReadFile(filepath.Join(outputDir, "status.json"))
	if err != nil {
		return nil
	}
	var status struct {
		Classification reviewer.Classification `json:"classification"`
		Phase          string                  `json:"phase"`
		Message        string                  `json:"message"`
		ExitCode       *int                    `json:"exit_code"`
		Signal         string                  `json:"signal"`
	}
	if err := json.Unmarshal(data, &status); err != nil {
		return reviewerClass(reviewer.InvalidOutput, provider, "status", "status file could not be parsed")
	}
	if status.Classification == "" || status.Classification == reviewer.Success {
		return nil
	}
	return &reviewer.Error{
		Provider:       provider,
		Classification: status.Classification,
		Phase:          status.Phase,
		Message:        status.Message,
		ExitCode:       status.ExitCode,
		Signal:         status.Signal,
	}
}

func reviewerClass(class reviewer.Classification, provider, phase, message string) error {
	return &reviewer.Error{Provider: provider, Classification: class, Phase: phase, Message: message}
}

func timeNow() time.Time { return time.Now().UTC() }
