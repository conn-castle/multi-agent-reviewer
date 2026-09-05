package reviewpr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

func requireCodexAuth(repoRoot string) error {
	auth := filepath.Join(repoRoot, containerrun.AuthDir(reviewer.Codex))
	info, err := os.Stat(auth)
	if err != nil || !info.IsDir() {
		return reviewerClass(reviewer.Codex, reviewer.AuthenticationRequired, "auth-source", "normalizer subscription auth source is absent")
	}
	return nil
}

func loadNormalizeSchema(repoRoot string) ([]byte, error) {
	path := filepath.Join(repoRoot, "schemas", normalize.SchemaFileName)
	data, err := os.ReadFile(path)
	if err != nil || len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("normalized review schema is missing")
	}
	return data, nil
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

func startNormalization(ctx context.Context, opts Options, env Env, agg Result, schemaBytes []byte, attemptID string) NormalizationAttempt {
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
		}, stage.NewNormalizationManifest(agg.RunID, attemptID, containerrun.Defaults[reviewer.Codex].Model, containerrun.Defaults[reviewer.Codex].Reasoning, nil, started), started, nil, nil, reviewerClass(reviewer.Codex, ClassificationArtifactTransfer, "s3-download", "reviewed diff could not be verified"))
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
		}, stage.NewNormalizationManifest(agg.RunID, attemptID, containerrun.Defaults[reviewer.Codex].Model, containerrun.Defaults[reviewer.Codex].Reasoning, nil, started), started, nil, nil, err)
	}
	input, err := stage.NormalizationInputFrom(runLoaded.Size, runLoaded.SHA256, runLoaded.Manifest.Artifacts, loaded, modelInput)
	if err != nil {
		return finishLocalNormalization(env, stage.NormalizationWork{
			RunID:                  agg.RunID,
			Bucket:                 opts.Bucket,
			NormalizationAttemptID: attemptID,
			Model:                  containerrun.Defaults[reviewer.Codex].Model,
			Reasoning:              containerrun.Defaults[reviewer.Codex].Reasoning,
		}, stage.NewNormalizationManifest(agg.RunID, attemptID, containerrun.Defaults[reviewer.Codex].Model, containerrun.Defaults[reviewer.Codex].Reasoning, nil, started), started, nil, nil, reviewerClass(reviewer.Codex, ClassificationArtifactTransfer, "input", err.Error()))
	}
	selection := containerrun.Defaults[reviewer.Codex]
	work := stage.NormalizationWork{
		RunID:                  agg.RunID,
		Bucket:                 opts.Bucket,
		NormalizationAttemptID: attemptID,
		Model:                  selection.Model,
		Reasoning:              selection.Reasoning,
		Input:                  input,
		ModelInput:             modelInput,
		SchemaBytes:            append([]byte(nil), schemaBytes...),
	}
	return executeNormalization(ctx, env, opts.RepoRoot, agg.RunDir, work, diff)
}

func executeNormalization(ctx context.Context, env Env, repoRoot, runDir string, work stage.NormalizationWork, diff []byte) NormalizationAttempt {
	started := env.Now()
	manifest := stage.NewNormalizationManifest(work.RunID, work.NormalizationAttemptID, work.Model, work.Reasoning, &work.Input, started)

	base := filepath.Join(runDir, "normalization", work.NormalizationAttemptID)
	inputDir := filepath.Join(base, "input")
	schemaDir := filepath.Join(base, "schema")
	outputDir := filepath.Join(base, "output")
	if err := os.MkdirAll(inputDir, 0o755); err != nil || os.MkdirAll(schemaDir, 0o755) != nil || os.MkdirAll(outputDir, 0o755) != nil {
		return finishLocalNormalization(env, work, manifest, started, nil, nil, reviewerClass(reviewer.Codex, reviewer.LaunchFailed, "output", "normalizer directories could not be created"))
	}

	uploadCtx, cancelUpload := context.WithTimeout(context.Background(), 30*time.Second)
	instructionObj, schemaObj, modelObj, cfgErr := stage.PersistNormalizationConfig(uploadCtx, env.Store, work)
	cancelUpload()
	manifest.Instruction = instructionObj
	manifest.OutputSchema = schemaObj
	manifest.ModelInput = modelObj
	if cfgErr != nil {
		return finishLocalNormalization(env, work, manifest, started, nil, nil, reviewerClass(reviewer.Codex, ClassificationArtifactTransfer, "s3-upload", "normalization configuration could not be uploaded"))
	}

	if err := stage.MaterializeNormalizerInput(inputDir, schemaDir, work.ModelInput, work.SchemaBytes); err != nil {
		return finishLocalNormalization(env, work, manifest, started, nil, nil, reviewerClass(reviewer.Codex, reviewer.LaunchFailed, "output", "normalizer directories could not be created"))
	}

	job := containerrun.NormalizeJob{
		Provider:   reviewer.Codex,
		Name:       containerrun.ContainerName("norm", work.RunID, "aggregate"),
		Image:      containerrun.ImageName(reviewer.Codex),
		Auth:       filepath.Join(repoRoot, containerrun.AuthDir(reviewer.Codex)),
		InputDir:   inputDir,
		SchemaDir:  schemaDir,
		OutputDir:  outputDir,
		OutputFile: normalize.OutputFileName,
		InputFile:  normalize.ModelInputFileName,
		SchemaFile: normalize.SchemaFileName,
		Model:      work.Model,
		Reasoning:  work.Reasoning,
	}
	_, runErr := env.RunNormalize(ctx, job)
	outputPath := filepath.Join(outputDir, normalize.OutputFileName)
	inspected, inspectErr := normalize.InspectRawFile(outputPath)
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
			return finishLocalNormalization(env, work, manifest, started, &inspected, nil, reviewerClass(reviewer.Codex, class, "docker-wait", runErr.Error()))
		}
		if statusErr := readStatus(outputDir, reviewer.Codex); statusErr != nil {
			return finishLocalNormalization(env, work, manifest, started, &inspected, nil, statusErr)
		}
		return finishLocalNormalization(env, work, manifest, started, &inspected, nil, reviewerClass(reviewer.Codex, reviewer.Classify(runErr), "docker-wait", "normalizer container failed"))
	}
	if inspectErr != nil {
		return finishLocalNormalization(env, work, manifest, started, &inspected, nil, inspectErr)
	}
	canonical, canonErr := normalize.Canonicalize(inspected.Body, diff)
	zero(inspected.Body)
	inspected.Body = nil
	if canonErr != nil {
		_ = os.Remove(outputPath)
		return finishLocalNormalization(env, work, manifest, started, &inspected, nil, canonErr)
	}
	if err := stage.WriteLocalCanonical(outputPath, canonical.Canonical); err != nil {
		zero(canonical.Canonical)
		return finishLocalNormalization(env, work, manifest, started, &inspected, nil, reviewerClass(reviewer.Codex, reviewer.LaunchFailed, "output", "normalized output could not be written"))
	}
	return finishLocalNormalization(env, work, manifest, started, &inspected, &canonical, nil)
}

func finishLocalNormalization(env Env, work stage.NormalizationWork, manifest stage.NormalizationManifest, started time.Time, inspected *normalize.InspectedRaw, canonical *normalize.CanonicalResult, runErr error) NormalizationAttempt {
	committed := stage.CommitNormalization(context.Background(), stage.NormalizationCommit{
		Store:     env.Store,
		Now:       env.Now,
		Work:      work,
		Manifest:  manifest,
		Started:   started,
		Inspected: inspected,
		Canonical: canonical,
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
