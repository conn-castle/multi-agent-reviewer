package reviewpr

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func requireStageAuth(repoRoot string, run prepare.Manifest) error {
	for _, agent := range withFindingsAgentImages(nil, run) {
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

func loadFindingsSchemas(repoRoot string) (findings.OperationSchemas, error) {
	schemas, err := findings.LoadOperationSchemas(filepath.Join(repoRoot, "schemas"))
	if err != nil {
		return findings.OperationSchemas{}, failure.Wrap("consolidated review schema is missing", err)
	}
	return schemas, nil
}

func withFindingsAgentImages(providers []string, run prepare.Manifest) []string {
	out := append([]string(nil), providers...)
	for _, agent := range []string{stage.NormalizeSelection(run).Agent, stage.ConsolidateSelection(run).Agent} {
		if !slices.Contains(out, agent) {
			out = append(out, agent)
		}
	}
	return out
}

// runNormalization normalizes one committed successful native review as soon as
// its manifest commits. It uses the shared durable stage functions, its own
// deadline and its own findings agent containers, so sibling branches proceed
// independently. The returned result is always a committed manifest or an
// explicit uncommitted failure; never an implied zero-finding success.
func runNormalization(ctx context.Context, opts Options, env Env, runDir string, schemas findings.OperationSchemas, id stage.NormalizationIdentity) stage.NormalizationResult {
	ctx, cancel := context.WithTimeout(ctx, findings.DefaultTimeout)
	defer cancel()
	ctx = telemetry.Local(ctx, "normalize", id.RunID)
	telemetry.RecordMeasurements(ctx)
	telemetry.RecordTaskMetadata(ctx)
	started := env.Now()
	work, err := stage.PrepareNormalization(ctx, env.Store, opts.Bucket, id)
	var result findings.PipelineResult
	var containerExit *int
	var capture *reviewer.StepCapture
	if err == nil {
		capture, err = localFindingsCapture(manifests.NormalizeResultPath(id.ReviewerKey(), id.ConsolidationAttemptID))
	}
	if err == nil {
		adapter := &dockerFindingsAgent{
			store: env.Store, bucket: opts.Bucket, run: env.RunFindingsAgent, runID: id.RunID,
			capture:          capture,
			name:             "normalize-" + id.ReviewerKey(),
			repoRoot:         opts.RepoRoot,
			reviewedProvider: id.Provider, reviewerID: id.ReviewerKey(), attemptID: id.ProviderAttemptID,
		}
		result, err = findings.RunNormalize(ctx, adapter, findings.PipelineWork{
			Agent:     work.Agent,
			Model:     work.Model,
			Reasoning: work.Reasoning,
			WorkDir:   filepath.Join(runDir, "normalize", id.ReviewerKey(), id.ConsolidationAttemptID),
			Schemas:   schemas,
			RunID:     id.RunID, ConsolidationAttemptID: id.ConsolidationAttemptID,
		}, work.Source)
		var exit *containerrun.ExitError
		if errors.As(err, &exit) {
			code := exit.Code
			containerExit = &code
		}
		err = deadlineFailure(work.Agent, err)
	}
	return stage.CommitNormalization(ctx, stage.NormalizationCommit{
		Store:             env.Store,
		Now:               env.Now,
		Work:              work,
		Started:           started,
		Result:            result,
		Capture:           capture.Finish(err),
		ContainerExitCode: containerExit,
		RunErr:            err,
	})
}

// runConsolidate groups every verified Normalize result once, after all branches end.
// Stage owns the policy: all natives failed is skipped; a successful native
// without a recorded Normalize result commits a failed consolidation.
func runConsolidate(ctx context.Context, opts Options, env Env, agg Result, schemas findings.OperationSchemas, attemptID string) ConsolidationAttempt {
	ctx, cancel := context.WithTimeout(ctx, findings.DefaultTimeout)
	defer cancel()
	ctx = telemetry.Local(ctx, "consolidate", agg.RunID)
	telemetry.RecordMeasurements(ctx)
	telemetry.RecordTaskMetadata(ctx)
	capture, err := localFindingsCapture(manifests.ConsolidateResultPath(attemptID))
	if err != nil {
		return ConsolidationAttempt{AttemptID: attemptID, Err: err}
	}
	providers := make([]stage.ProviderAttemptIdentity, 0, len(agg.Attempts))
	for _, attempt := range agg.Attempts {
		providers = append(providers, stage.ProviderAttemptIdentity{ReviewerID: attempt.Manifest.ReviewerID, Provider: attempt.Provider, AttemptID: attempt.AttemptID})
	}
	committed := stage.ExecuteConsolidate(ctx, stage.ConsolidateRequest{
		Store:                  env.Store,
		Now:                    env.Now,
		Bucket:                 opts.Bucket,
		RunID:                  agg.RunID,
		ConsolidationAttemptID: attemptID,
		Providers:              providers,
		Schemas:                schemas,
		Capture:                capture,
		FindingsAgent: &dockerFindingsAgent{
			store: env.Store, bucket: opts.Bucket, run: env.RunFindingsAgent, runID: agg.RunID,
			capture:  capture,
			name:     "consolidate",
			repoRoot: opts.RepoRoot,
		},
		WorkDir: filepath.Join(agg.RunDir, "consolidate", attemptID),
	})
	return ConsolidationAttempt{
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
// findings agent container wait rather than an unclassified pipeline error.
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

// dockerFindingsAgent runs each findings agent call in its own isolated container.
// evidence is the run-relative evidence prefix of the calling stage (one
// normalization or the consolidation attempt); name keeps concurrent containers unique.
type dockerFindingsAgent struct {
	store                                   artifacts.Store
	bucket                                  string
	run                                     func(context.Context, containerrun.FindingsAgentJob) ([]int, error)
	runID                                   string
	capture                                 *reviewer.StepCapture
	name                                    string
	repoRoot                                string
	reviewedProvider, reviewerID, attemptID string
}

func (d *dockerFindingsAgent) Run(ctx context.Context, req findings.Request) error {
	agent := req.Agent
	call := req.Sequence
	key, err := artifacts.RunKey(d.runID, reviewer.StepCapturePath(d.capture.Path))
	if err != nil {
		return reviewerClass(agent, reviewer.InvalidRequest, "evidence", "invalid attempt identity")
	}
	job := containerrun.FindingsAgentJob{
		Provider:          agent,
		CaptureInvocation: d.capture.Identity.Local,
		Name:              containerrun.ContainerName(d.name, d.runID, fmt.Sprintf("c%02d", call)),
		Image:             containerrun.ImageName(agent),
		Auth:              containerrun.AuthPath(d.repoRoot, agent),
		InputDir:          filepath.Dir(req.InputPath),
		SchemaDir:         filepath.Dir(req.SchemaPath),
		OutputDir:         filepath.Dir(req.OutputPath),
		OutputFile:        filepath.Base(req.OutputPath),
		InputFile:         filepath.Base(req.InputPath),
		SchemaFile:        filepath.Base(req.SchemaPath),
		Operation:         string(req.Operation),
		Model:             req.Model,
		Reasoning:         req.Reasoning,
	}
	if agent == reviewer.Claude {
		job.ClaudeSetupTokenFile = os.Getenv("MAR_CLAUDE_SETUP_TOKEN_FILE")
	}
	evidence := reviewer.EvidenceConfig{Store: d.store, Bucket: d.bucket, Prefix: key, Provider: agent, Model: req.Model, Reasoning: req.Reasoning, Operation: string(req.Operation), RunID: d.runID, ReviewerID: d.reviewerID, AttemptID: d.attemptID}
	finishEvidence := stage.MirrorFindingsCall(ctx, d.capture, evidence, filepath.Join(job.OutputDir, "evidence"), call)
	_, err = d.run(ctx, job)
	containerFailed := err != nil
	ref, evidenceErr := finishEvidence()
	if req.Evidence != nil {
		*req.Evidence = ref
	}
	if evidenceErr != nil {
		attrs := []any{"run_id", d.runID, "provider", agent, "container", job.Name, "detail", evidenceErr.Error()}
		if req.Operation == findings.OpNormalize {
			attrs = append(attrs, "reviewed_provider", d.reviewedProvider, "reviewer_id", d.reviewerID, logctx.ProviderAttemptID, d.attemptID)
		}
		slog.WarnContext(ctx, "evidence_mirror_failed", attrs...)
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

func localFindingsCapture(path string) (*reviewer.StepCapture, error) {
	id, err := artifacts.NewID()
	if err != nil {
		return nil, failure.Wrap("capture invocation identity could not be created", err)
	}
	return &reviewer.StepCapture{Identity: agentoutput.Invocation{Local: id}, Path: path}, nil
}
