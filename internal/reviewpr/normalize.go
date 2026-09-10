package reviewpr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

func requireCodexAuth(repoRoot string) error {
	auth := containerrun.AuthPath(repoRoot, reviewer.Codex)
	if !reviewer.HasRequiredCredentials(reviewer.Codex, auth) {
		return reviewerClass(reviewer.Codex, reviewer.AuthenticationRequired, "auth-source", "normalizer subscription auth source is absent")
	}
	return nil
}

func loadNormalizeSchemas(repoRoot string) (normalize.OperationSchemas, error) {
	schemas, err := normalize.LoadOperationSchemas(filepath.Join(repoRoot, "schemas"))
	if err != nil {
		return normalize.OperationSchemas{}, fmt.Errorf("normalized review schema is missing")
	}
	return schemas, nil
}

func withNormalizerImage(providers []string) []string {
	for _, provider := range providers {
		if provider == reviewer.Codex {
			return append([]string(nil), providers...)
		}
	}
	out := make([]string, len(providers)+1)
	copy(out, providers)
	out[len(providers)] = reviewer.Codex
	return out
}

func startNormalization(ctx context.Context, opts Options, env Env, agg Result, schemas normalize.OperationSchemas, attemptID string) NormalizationAttempt {
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(ctx, normalize.DefaultTimeout)
	defer cancel()
	started := env.Now()
	if !artifacts.ValidID(attemptID) {
		return failedNormalization("", started, env.Now(), reviewer.LaunchFailed, "normalization attempt id could not be minted")
	}
	selected := make([]stage.ProviderAttemptIdentity, 0, len(agg.Attempts))
	for _, attempt := range agg.Attempts {
		selected = append(selected, stage.ProviderAttemptIdentity{Provider: attempt.Provider, AttemptID: attempt.AttemptID})
	}
	loaded, err := stage.LoadProviderAttempts(ctx, env.Store, opts.Bucket, agg.RunID, selected)
	if err != nil {
		return failedNormalization(attemptID, started, env.Now(), ClassificationArtifactTransfer, "provider completion manifest is missing")
	}
	if stage.AllProvidersFailed(loaded) {
		return NormalizationAttempt{AttemptID: attemptID, Skipped: true}
	}
	runLoaded, err := stage.LoadRunManifest(ctx, env.Store, opts.Bucket, agg.RunID)
	if err != nil {
		return failedNormalization(attemptID, started, env.Now(), ClassificationArtifactTransfer, "run manifest could not be verified")
	}
	diff, err := loadPreparedDiff(ctx, env.Store, opts.Bucket, agg.RunID, runLoaded.Manifest)
	if err != nil {
		return finishLocalNormalization(env, stage.NormalizationWork{
			RunID:                  agg.RunID,
			Bucket:                 opts.Bucket,
			NormalizationAttemptID: attemptID,
			Model:                  containerrun.Defaults[reviewer.Codex].Model,
			Reasoning:              containerrun.Defaults[reviewer.Codex].Reasoning,
		}, stage.NewNormalizationManifest(agg.RunID, attemptID, containerrun.Defaults[reviewer.Codex].Model, containerrun.Defaults[reviewer.Codex].Reasoning, nil, started), started, normalize.PipelineResult{}, reviewerClass(reviewer.Codex, ClassificationArtifactTransfer, "s3-download", "reviewed diff could not be verified"))
	}
	defer zero(diff)
	modelInput, err := normalize.ComposeModelInput(stage.ComposeSources(loaded), diff)
	if err != nil {
		return finishLocalNormalization(env, stage.NormalizationWork{
			RunID:                  agg.RunID,
			Bucket:                 opts.Bucket,
			NormalizationAttemptID: attemptID,
			Model:                  containerrun.Defaults[reviewer.Codex].Model,
			Reasoning:              containerrun.Defaults[reviewer.Codex].Reasoning,
		}, stage.NewNormalizationManifest(agg.RunID, attemptID, containerrun.Defaults[reviewer.Codex].Model, containerrun.Defaults[reviewer.Codex].Reasoning, nil, started), started, normalize.PipelineResult{}, err)
	}
	input, err := stage.NormalizationInputFrom(runLoaded.Size, runLoaded.SHA256, runLoaded.Manifest.Artifacts, loaded, modelInput)
	if err != nil {
		return finishLocalNormalization(env, stage.NormalizationWork{
			RunID:                  agg.RunID,
			Bucket:                 opts.Bucket,
			NormalizationAttemptID: attemptID,
			Model:                  containerrun.Defaults[reviewer.Codex].Model,
			Reasoning:              containerrun.Defaults[reviewer.Codex].Reasoning,
		}, stage.NewNormalizationManifest(agg.RunID, attemptID, containerrun.Defaults[reviewer.Codex].Model, containerrun.Defaults[reviewer.Codex].Reasoning, nil, started), started, normalize.PipelineResult{}, reviewerClass(reviewer.Codex, ClassificationArtifactTransfer, "input", err.Error()))
	}
	selection := containerrun.Defaults[reviewer.Codex]
	if runLoaded.Manifest.Settings != nil {
		selection = runLoaded.Manifest.Settings.Settings.Synthesis
	}
	work := stage.NormalizationWork{
		RunID:                  agg.RunID,
		Bucket:                 opts.Bucket,
		NormalizationAttemptID: attemptID,
		Model:                  selection.Model,
		Reasoning:              selection.Reasoning,
		Input:                  input,
		ModelInput:             modelInput,
		SchemaBytes:            append([]byte(nil), schemas.Final...),
		Schemas:                schemas,
	}
	return executeNormalization(ctx, env, opts.RepoRoot, agg.RunDir, work, diff)
}

func executeNormalization(ctx context.Context, env Env, repoRoot, runDir string, work stage.NormalizationWork, diff []byte) NormalizationAttempt {
	started := env.Now()
	manifest := stage.NewNormalizationManifest(work.RunID, work.NormalizationAttemptID, work.Model, work.Reasoning, &work.Input, started)

	base := filepath.Join(runDir, "normalization", work.NormalizationAttemptID)
	if err := os.MkdirAll(base, 0o755); err != nil {
		return finishLocalNormalization(env, work, manifest, started, normalize.PipelineResult{}, reviewerClass(reviewer.Codex, reviewer.LaunchFailed, "output", "normalizer directories could not be created"))
	}

	uploadCtx, cancelUpload := context.WithTimeout(context.Background(), 30*time.Second)
	instructionObj, schemaObj, modelObj, cfgErr := stage.PersistNormalizationConfig(uploadCtx, env.Store, work)
	cancelUpload()
	manifest.Instruction = instructionObj
	manifest.OutputSchema = schemaObj
	manifest.ModelInput = modelObj
	if cfgErr != nil {
		return finishLocalNormalization(env, work, manifest, started, normalize.PipelineResult{}, reviewerClass(reviewer.Codex, ClassificationArtifactTransfer, "s3-upload", "normalization configuration could not be uploaded"))
	}

	adapter := dockerNormalizer{
		store: env.Store, bucket: work.Bucket, attempt: work.NormalizationAttemptID,
		run:   env.RunNormalize,
		runID: work.RunID,
		auth:  containerrun.AuthPath(repoRoot, reviewer.Codex),
	}
	piped, pipeErr := normalize.RunPipeline(ctx, &adapter, normalize.PipelineWork{
		Model:      work.Model,
		Reasoning:  work.Reasoning,
		ModelInput: work.ModelInput,
		Diff:       diff,
		WorkDir:    base,
		Schemas:    work.Schemas,
	})
	if len(piped.Log) > 0 {
		encoded, err := normalize.EncodeCallLog(piped.Log)
		if err != nil && pipeErr == nil {
			pipeErr = err
		} else if err == nil {
			piped.LogBytes = encoded
		}
	}
	if pipeErr != nil {
		var containerExit *containerrun.ExitError
		if errors.As(pipeErr, &containerExit) {
			code := containerExit.Code
			manifest.ContainerExitCode = &code
		}
		class := reviewer.Classify(pipeErr)
		if class == reviewer.TimedOut || class == reviewer.Cancelled {
			return finishLocalNormalization(env, work, manifest, started, piped, reviewerClass(reviewer.Codex, class, "docker-wait", pipeErr.Error()))
		}
		return finishLocalNormalization(env, work, manifest, started, piped, pipeErr)
	}
	if piped.Final == nil {
		return finishLocalNormalization(env, work, manifest, started, piped, reviewerClass(reviewer.Codex, reviewer.InvalidOutput, "output", "normalized output is missing"))
	}
	outputPath := filepath.Join(base, normalize.OutputFileName)
	if err := stage.WriteLocalCanonical(outputPath, piped.Final.Canonical); err != nil {
		return finishLocalNormalization(env, work, manifest, started, piped, reviewerClass(reviewer.Codex, reviewer.LaunchFailed, "output", "normalized output could not be written"))
	}
	return finishLocalNormalization(env, work, manifest, started, piped, nil)
}

type dockerNormalizer struct {
	store           artifacts.Store
	bucket, attempt string
	run             func(context.Context, containerrun.NormalizeJob) ([]int, error)
	runID           string
	auth            string
	call            atomic.Int64
}

func (d *dockerNormalizer) Normalize(ctx context.Context, req normalize.Request) error {
	call := d.call.Add(1)
	job := containerrun.NormalizeJob{
		Provider:   reviewer.Codex,
		Name:       containerrun.ContainerName("norm", d.runID, fmt.Sprintf("c%02d", call)),
		Image:      containerrun.ImageName(reviewer.Codex),
		Auth:       d.auth,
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
	prefix, err := artifacts.NormalizationPrefix(d.runID, d.attempt)
	if err != nil {
		return reviewerClass(reviewer.Codex, reviewer.InvalidRequest, "evidence", "invalid attempt identity")
	}
	finishEvidence := stage.MirrorEvidence(d.store, d.bucket, fmt.Sprintf("%s/evidence/call-%02d", prefix, call), filepath.Join(job.OutputDir, "evidence"))
	_, err = d.run(ctx, job)
	containerFailed := err != nil
	if req.Evidence != nil {
		*req.Evidence = *reviewer.LocalEvidenceReference(filepath.Join(job.OutputDir, "evidence"), fmt.Sprintf("%s/evidence/call-%02d/index.json", prefix, call))
	}
	if evidenceErr := finishEvidence(); evidenceErr != nil {
		if req.Evidence != nil {
			req.Evidence.Complete = false
			req.Evidence.Gap = "local evidence mirror failed"
		}
		if containerFailed {
			err = reviewer.WithSecondary(err, reviewerClass(reviewer.Codex, ClassificationArtifactTransfer, "evidence", evidenceErr.Error()))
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
		if statusErr := readStatus(job.OutputDir, reviewer.Codex); statusErr != nil {
			return reviewer.WithSecondary(statusErr, err)
		}
	}
	return classifyRunFailure(reviewer.Codex, err)
}

func finishLocalNormalization(env Env, work stage.NormalizationWork, manifest stage.NormalizationManifest, started time.Time, piped normalize.PipelineResult, runErr error) NormalizationAttempt {
	committed := stage.CommitNormalization(context.Background(), stage.NormalizationCommit{
		Store:     env.Store,
		Now:       env.Now,
		Work:      work,
		Manifest:  manifest,
		Started:   started,
		Inspected: piped.Inspected,
		Canonical: piped.Final,
		Draft:     piped.Draft,
		DraftRaw:  draftRawPtr(piped),
		LogBytes:  piped.LogBytes,
		RunErr:    runErr,
	})
	return NormalizationAttempt{
		AttemptID:      committed.AttemptID,
		Manifest:       committed.Manifest,
		ManifestSHA256: committed.ManifestSHA256,
		ManifestSize:   committed.ManifestSize,
		Review:         committed.Review,
		Err:            committed.Err,
	}
}

func draftRawPtr(piped normalize.PipelineResult) *normalize.InspectedRaw {
	if piped.DraftRaw.SHA256 == "" && piped.DraftRaw.Body == nil && !piped.DraftRaw.CredentialDetected {
		return piped.Inspected
	}
	raw := piped.DraftRaw
	return &raw
}

func failedNormalization(attemptID string, started, completed time.Time, class reviewer.Classification, message string) NormalizationAttempt {
	failed := stage.FailedNormalization(attemptID, started, completed, class, message)
	return NormalizationAttempt{AttemptID: failed.AttemptID, Manifest: failed.Manifest, Err: failed.Err}
}

func loadPreparedDiff(ctx context.Context, store artifacts.Store, bucket, runID string, run prepare.Manifest) ([]byte, error) {
	for _, art := range run.Artifacts {
		if art.Path == "diff.patch" {
			return getLinkedObject(ctx, store, bucket, runID, stage.LinkedObject{Path: art.Path, SizeBytes: art.SizeBytes, SHA256: art.SHA256}, normalize.DiffLimitBytes)
		}
	}
	return nil, reviewerClass(reviewer.Codex, reviewer.InvalidRequest, "diff", "reviewed diff identity is missing")
}

func getLinkedObject(ctx context.Context, store artifacts.Store, bucket, runID string, obj stage.LinkedObject, maxSize int64) ([]byte, error) {
	if obj.SizeBytes > maxSize {
		return nil, reviewerClass(reviewer.Codex, reviewer.InvalidRequest, "diff", "reviewed diff exceeds the size limit")
	}
	key, err := artifacts.RunKey(runID, obj.Path)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := store.GetVerified(ctx, bucket, key, &buf, obj.SizeBytes, obj.SHA256); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
