package reviewpr

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

func requireStageAuth(repoRoot string, run prepare.Manifest) error {
	for _, agent := range withNormalizerImages(nil, run) {
		if tokenFile := os.Getenv("MAR_CLAUDE_SETUP_TOKEN_FILE"); agent == reviewer.Claude && tokenFile != "" {
			if err := containerrun.ValidateClaudeSetupTokenFile(tokenFile); err != nil {
				return err
			}
			continue
		}
		if !reviewer.HasRequiredCredentials(agent, containerrun.AuthPath(repoRoot, agent)) {
			return reviewerClass(agent, reviewer.AuthenticationRequired, "auth-source", "normalizer subscription auth source is absent")
		}
	}
	return nil
}

func loadNormalizeSchemas(repoRoot string) (normalize.OperationSchemas, error) {
	schemas, err := normalize.LoadOperationSchemas(filepath.Join(repoRoot, "schemas"))
	if err != nil {
		return normalize.OperationSchemas{}, failure.Wrap("normalized review schema is missing", err)
	}
	return schemas, nil
}

func withNormalizerImages(providers []string, run prepare.Manifest) []string {
	out := append([]string(nil), providers...)
	for _, agent := range []string{stage.NormalizationSelection(run).Agent, stage.CombinationSelection(run).Agent} {
		if !slices.Contains(out, agent) {
			out = append(out, agent)
		}
	}
	return out
}

// runExtraction extracts one committed successful native review as soon as
// its manifest commits. It uses the shared durable stage functions, its own
// deadline and its own normalizer containers, so sibling branches proceed
// independently. The returned result is always a committed manifest or an
// explicit uncommitted failure; never an implied zero-finding success.
func runExtraction(ctx context.Context, opts Options, env Env, runDir string, schemas normalize.OperationSchemas, id stage.ExtractionIdentity) stage.ExtractionResult {
	ctx, cancel := context.WithTimeout(ctx, normalize.DefaultTimeout)
	defer cancel()
	started := env.Now()
	work, err := stage.PrepareExtraction(ctx, env.Store, opts.Bucket, id)
	var result normalize.PipelineResult
	var containerExit *int
	if err == nil {
		adapter := &dockerNormalizer{
			store: env.Store, bucket: opts.Bucket, run: env.RunNormalize, runID: id.RunID,
			evidence:         manifests.ExtractionPath(id.ReviewerKey(), id.NormalizationAttemptID, "evidence"),
			name:             "extract-" + id.ReviewerKey(),
			auth:             containerrun.AuthPath(opts.RepoRoot, work.Agent),
			repoRoot:         opts.RepoRoot,
			reviewedProvider: id.Provider, reviewerID: id.ReviewerKey(), attemptID: id.ProviderAttemptID,
		}
		result, err = normalize.RunExtraction(ctx, adapter, normalize.PipelineWork{
			Agent:     work.Agent,
			Model:     work.Model,
			Reasoning: work.Reasoning,
			WorkDir:   filepath.Join(runDir, "extraction", id.ReviewerKey(), id.NormalizationAttemptID),
			Schemas:   schemas,
			RunID:     id.RunID, NormalizationAttemptID: id.NormalizationAttemptID,
		}, work.Source)
		var exit *containerrun.ExitError
		if errors.As(err, &exit) {
			code := exit.Code
			containerExit = &code
		}
		err = deadlineFailure(work.Agent, err)
	}
	return stage.CommitExtraction(ctx, stage.ExtractionCommit{
		Store:             env.Store,
		Now:               env.Now,
		Work:              work,
		Started:           started,
		Result:            result,
		ContainerExitCode: containerExit,
		RunErr:            err,
	})
}

// runGrouping groups every verified extraction once, after all branches end.
// Stage owns the policy: all natives failed is skipped; a successful native
// without a recorded extraction commits a failed normalization.
func runGrouping(ctx context.Context, opts Options, env Env, agg Result, schemas normalize.OperationSchemas, attemptID string) NormalizationAttempt {
	ctx, cancel := context.WithTimeout(ctx, normalize.DefaultTimeout)
	defer cancel()
	providers := make([]stage.ProviderAttemptIdentity, 0, len(agg.Attempts))
	for _, attempt := range agg.Attempts {
		providers = append(providers, stage.ProviderAttemptIdentity{ReviewerID: attempt.Manifest.ReviewerID, Provider: attempt.Provider, AttemptID: attempt.AttemptID})
	}
	committed := stage.ExecuteGrouping(ctx, stage.GroupingRequest{
		Store:                  env.Store,
		Now:                    env.Now,
		Bucket:                 opts.Bucket,
		RunID:                  agg.RunID,
		NormalizationAttemptID: attemptID,
		Providers:              providers,
		Schemas:                schemas,
		Normalizer: &dockerNormalizer{
			store: env.Store, bucket: opts.Bucket, run: env.RunNormalize, runID: agg.RunID,
			evidence: "normalization/" + attemptID + "/evidence",
			name:     "group",
			auth:     containerrun.AuthPath(opts.RepoRoot, stage.CombinationSelection(agg.Prepared.Manifest).Agent),
			repoRoot: opts.RepoRoot,
		},
		WorkDir: filepath.Join(agg.RunDir, "normalization", attemptID),
	})
	return NormalizationAttempt{
		AttemptID:      committed.AttemptID,
		Manifest:       committed.Manifest,
		ManifestSHA256: committed.ManifestSHA256,
		ManifestSize:   committed.ManifestSize,
		Review:         committed.Review,
		Warnings:       committed.Warnings,
		Skipped:        committed.Skipped,
		Err:            committed.Err,
	}
}

// deadlineFailure keeps a timeout or cancellation attributable to the
// normalizer container wait rather than an unclassified pipeline error.
func deadlineFailure(agent string, err error) error {
	if err == nil {
		return nil
	}
	if class := reviewer.Classify(err); class == reviewer.TimedOut || class == reviewer.Cancelled {
		var classified *reviewer.Error
		if errors.As(err, &classified) {
			return err
		}
		return reviewerClass(agent, class, "docker-wait", err.Error())
	}
	return err
}

// dockerNormalizer runs each normalizer call in its own isolated container.
// evidence is the run-relative evidence prefix of the calling stage (one
// extraction or the grouping attempt); name keeps concurrent containers unique.
type dockerNormalizer struct {
	store                                   artifacts.Store
	bucket                                  string
	run                                     func(context.Context, containerrun.NormalizeJob) ([]int, error)
	runID                                   string
	evidence                                string
	name                                    string
	auth                                    string
	repoRoot                                string
	call                                    atomic.Int64
	reviewedProvider, reviewerID, attemptID string
}

func (d *dockerNormalizer) Normalize(ctx context.Context, req normalize.Request) error {
	agent := req.SelectedAgent()
	auth := d.auth
	if d.repoRoot != "" {
		auth = containerrun.AuthPath(d.repoRoot, agent)
	}
	call := d.call.Add(1)
	key, err := artifacts.RunKey(d.runID, fmt.Sprintf("%s/call-%02d", d.evidence, call))
	if err != nil {
		return reviewerClass(agent, reviewer.InvalidRequest, "evidence", "invalid attempt identity")
	}
	job := containerrun.NormalizeJob{
		Provider:   agent,
		Name:       containerrun.ContainerName(d.name, d.runID, fmt.Sprintf("c%02d", call)),
		Image:      containerrun.ImageName(agent),
		Auth:       auth,
		InputDir:   filepath.Dir(req.InputPath),
		SchemaDir:  filepath.Dir(req.SchemaPath),
		OutputDir:  filepath.Dir(req.OutputPath),
		OutputFile: filepath.Base(req.OutputPath),
		InputFile:  filepath.Base(req.InputPath),
		SchemaFile: filepath.Base(req.SchemaPath),
		Operation:  string(req.Operation),
		Model:      req.Model,
		Reasoning:  req.Reasoning,
	}
	if agent == reviewer.Claude {
		job.ClaudeSetupTokenFile = os.Getenv("MAR_CLAUDE_SETUP_TOKEN_FILE")
	}
	finishEvidence := stage.MirrorEvidence(ctx, d.store, d.bucket, key, filepath.Join(job.OutputDir, "evidence"))
	_, err = d.run(ctx, job)
	containerFailed := err != nil
	if req.Evidence != nil {
		// Evidence writers reference full object keys, as hosted capture does.
		*req.Evidence = *reviewer.LocalEvidenceReference(filepath.Join(job.OutputDir, "evidence"), key+"/index.json")
	}
	if evidenceErr := finishEvidence(); evidenceErr != nil {
		// Mirror failures are fixed MAR messages naming the specific cause.
		attrs := []any{"run_id", d.runID, "provider", agent, "container", job.Name, "detail", evidenceErr.Error()}
		if req.Operation == normalize.OpExtract {
			attrs = append(attrs, "reviewed_provider", d.reviewedProvider, "reviewer_id", d.reviewerID, "attempt_id", d.attemptID)
		}
		slog.WarnContext(ctx, "evidence_mirror_failed", attrs...)
		if req.Evidence != nil {
			req.Evidence.Complete = false
			req.Evidence.Gap = "local evidence mirror failed: " + evidenceErr.Error()
		}
		if containerFailed {
			err = reviewer.WithSecondary(err, reviewerClass(agent, ClassificationArtifactTransfer, "evidence", evidenceErr.Error()))
		}
	}
	if err == nil {
		return nil
	}
	class := reviewer.Classify(err)
	if class == reviewer.TimedOut || class == reviewer.Cancelled {
		return err
	}
	if containerFailed {
		if statusErr := containerrun.ReadStatusFile(job.OutputDir, agent, false); statusErr != nil {
			return reviewer.WithSecondary(statusErr, err)
		}
	}
	return classifyRunFailure(agent, err)
}
