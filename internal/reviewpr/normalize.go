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

func startNormalization(ctx context.Context, opts Options, env Env, agg Result, prepared prepare.Result, provider ProviderAttempt, schemaBytes []byte) NormalizationAttempt {
	started := env.Now()
	selection := containerrun.Defaults[reviewer.Codex]
	attemptID, err := env.NewID()
	if err != nil || !artifacts.ValidID(attemptID) {
		return failedNormalization(provider.Provider, "", started, env.Now(), reviewer.LaunchFailed, "normalization attempt id could not be minted")
	}
	work, err := newNormalizationWork(opts, agg.RunID, agg.RunDir, prepared, provider, attemptID, schemaBytes)
	if err != nil {
		return finishNormalization(env, NormalizationWork{
			RunID:                  agg.RunID,
			RunDir:                 agg.RunDir,
			Bucket:                 opts.Bucket,
			RepoRoot:               opts.RepoRoot,
			Provider:               provider.Provider,
			ProviderAttemptID:      provider.AttemptID,
			NormalizationAttemptID: attemptID,
			Model:                  selection.Model,
			Reasoning:              selection.Reasoning,
		}, NormalizationAttempt{AttemptID: attemptID}, newNormalizationManifest(agg.RunID, provider.Provider, provider.AttemptID, attemptID, selection, nil, started), started, nil, nil, reviewerClass(provider.Provider, ClassificationArtifactTransfer, "input", err.Error()))
	}
	return executeNormalization(ctx, env, work)
}

func newNormalizationWork(opts Options, runID, runDir string, prepared prepare.Result, provider ProviderAttempt, attemptID string, schemaBytes []byte) (NormalizationWork, error) {
	input, err := normalizationInput(prepared.ManifestSize, prepared.ManifestSHA256, prepared.Manifest.Artifacts, provider)
	if err != nil {
		return NormalizationWork{}, err
	}
	if len(bytes.TrimSpace(schemaBytes)) == 0 {
		return NormalizationWork{}, fmt.Errorf("normalized review schema is missing")
	}
	selection := containerrun.Defaults[reviewer.Codex]
	return NormalizationWork{
		RunID:                  runID,
		RunDir:                 runDir,
		Bucket:                 opts.Bucket,
		RepoRoot:               opts.RepoRoot,
		Provider:               provider.Provider,
		ProviderAttemptID:      provider.AttemptID,
		NormalizationAttemptID: attemptID,
		Model:                  selection.Model,
		Reasoning:              selection.Reasoning,
		Input:                  input,
		SchemaBytes:            append([]byte(nil), schemaBytes...),
	}, nil
}

func newNormalizationManifest(runID, provider, providerAttemptID, attemptID string, selection containerrun.Selection, input *NormalizationInput, started time.Time) NormalizationManifest {
	return NormalizationManifest{
		SchemaVersion:          normalizationManifestSchema,
		RunID:                  runID,
		Provider:               provider,
		ProviderAttemptID:      providerAttemptID,
		NormalizationAttemptID: attemptID,
		Input:                  input,
		Model:                  selection.Model,
		Reasoning:              selection.Reasoning,
		StartedAt:              started.Format(time.RFC3339),
	}
}

func executeNormalization(ctx context.Context, env Env, work NormalizationWork) NormalizationAttempt {
	started := env.Now()
	selection := containerrun.Selection{Model: work.Model, Reasoning: work.Reasoning}
	manifest := newNormalizationManifest(work.RunID, work.Provider, work.ProviderAttemptID, work.NormalizationAttemptID, selection, &work.Input, started)
	attempt := NormalizationAttempt{AttemptID: work.NormalizationAttemptID}

	base := filepath.Join(work.RunDir, "providers", work.Provider, "normalization", work.NormalizationAttemptID)
	inputDir := filepath.Join(base, "input")
	schemaDir := filepath.Join(base, "schema")
	outputDir := filepath.Join(base, "output")
	if err := os.MkdirAll(inputDir, 0o755); err != nil || os.MkdirAll(schemaDir, 0o755) != nil || os.MkdirAll(outputDir, 0o755) != nil {
		return finishNormalization(env, work, attempt, manifest, started, nil, nil, reviewerClass(work.Provider, reviewer.LaunchFailed, "output", "normalizer directories could not be created"))
	}

	uploadCtx, cancelUpload := context.WithTimeout(context.Background(), 30*time.Second)
	instructionObj, schemaObj, cfgErr := persistNormalizationConfig(uploadCtx, env.Store, work)
	cancelUpload()
	manifest.Instruction = instructionObj
	manifest.OutputSchema = schemaObj
	if cfgErr != nil {
		return finishNormalization(env, work, attempt, manifest, started, nil, nil, reviewerClass(work.Provider, ClassificationArtifactTransfer, "s3-upload", "normalization configuration could not be uploaded"))
	}

	if err := materializeNormalizerInput(ctx, env.Store, work.Bucket, work.RunID, inputDir, schemaDir, work.Input, work.SchemaBytes); err != nil {
		return finishNormalization(env, work, attempt, manifest, started, nil, nil, reviewerClass(work.Provider, ClassificationArtifactTransfer, "s3-download", "verified S3 normalizer input could not be consumed"))
	}

	job := containerrun.NormalizeJob{
		Provider:   work.Provider,
		Name:       containerrun.ContainerName("norm", work.RunID, work.Provider),
		Image:      containerrun.ImageName(reviewer.Codex),
		Auth:       filepath.Join(work.RepoRoot, containerrun.AuthDir(reviewer.Codex)),
		InputDir:   inputDir,
		SchemaDir:  schemaDir,
		OutputDir:  outputDir,
		OutputFile: normalize.OutputFileName,
		NativeFile: "native-output",
		DiffFile:   "diff.patch",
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
			return finishNormalization(env, work, attempt, manifest, started, &inspected, nil, reviewerClass(work.Provider, class, "docker-wait", runErr.Error()))
		}
		if statusErr := readStatus(outputDir, work.Provider); statusErr != nil {
			return finishNormalization(env, work, attempt, manifest, started, &inspected, nil, statusErr)
		}
		return finishNormalization(env, work, attempt, manifest, started, &inspected, nil, reviewerClass(work.Provider, reviewer.Classify(runErr), "docker-wait", "normalizer container failed"))
	}
	if inspectErr != nil {
		return finishNormalization(env, work, attempt, manifest, started, &inspected, nil, inspectErr)
	}
	diff, err := os.ReadFile(filepath.Join(inputDir, "diff.patch"))
	if err != nil {
		zero(inspected.Body)
		inspected.Body = nil
		return finishNormalization(env, work, attempt, manifest, started, &inspected, nil, reviewerClass(work.Provider, reviewer.InvalidRequest, "diff", "reviewed diff could not be read"))
	}
	canonical, canonErr := normalize.Canonicalize(inspected.Body, diff)
	zero(inspected.Body)
	inspected.Body = nil
	if canonErr != nil {
		_ = os.Remove(outputPath)
		return finishNormalization(env, work, attempt, manifest, started, &inspected, nil, canonErr)
	}
	if err := writeLocalCanonical(outputPath, canonical.Canonical); err != nil {
		zero(canonical.Canonical)
		return finishNormalization(env, work, attempt, manifest, started, &inspected, nil, reviewerClass(work.Provider, reviewer.LaunchFailed, "output", "normalized output could not be written"))
	}
	return finishNormalization(env, work, attempt, manifest, started, &inspected, &canonical, nil)
}

func persistNormalizationConfig(ctx context.Context, store artifacts.Store, work NormalizationWork) (*VersionedObject, *VersionedObject, error) {
	instruction := []byte(normalize.Instruction)
	instructionObj, err := putNormalizationObject(ctx, store, work, normalize.InstructionFileName, instruction, "text/plain; charset=utf-8", normalize.InstructionVersion)
	if err != nil {
		return nil, nil, err
	}
	schemaObj, err := putNormalizationObject(ctx, store, work, normalize.SchemaObjectName, work.SchemaBytes, "application/json", normalize.SchemaVersion)
	if err != nil {
		return instructionObj, nil, err
	}
	return instructionObj, schemaObj, nil
}

func putNormalizationObject(ctx context.Context, store artifacts.Store, work NormalizationWork, relative string, body []byte, contentType, version string) (*VersionedObject, error) {
	key, err := artifacts.NormalizationKey(work.RunID, work.Provider, work.NormalizationAttemptID, relative)
	if err != nil {
		return nil, err
	}
	size, sum := artifacts.HashBytes(body)
	if err := store.PutImmutable(ctx, work.Bucket, key, bytes.NewReader(body), size, sum, contentType); err != nil {
		return nil, err
	}
	return &VersionedObject{Path: relative, SizeBytes: size, SHA256: sum, Version: version}, nil
}

func finishNormalization(env Env, work NormalizationWork, attempt NormalizationAttempt, manifest NormalizationManifest, started time.Time, inspected *normalize.InspectedRaw, canonical *normalize.CanonicalResult, runErr error) NormalizationAttempt {
	if inspected != nil && inspected.Body != nil {
		defer zero(inspected.Body)
	}
	if canonical != nil && canonical.Canonical != nil {
		defer zero(canonical.Canonical)
	}
	completed := env.Now()
	uploadCtx, cancelUpload := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelUpload()
	class := reviewer.Classify(runErr)
	if inspected != nil && inspected.SHA256 != "" {
		manifest.RawModelOutputSHA256 = inspected.SHA256
	}
	switch {
	case inspected != nil && inspected.CredentialDetected:
		class = reviewer.CredentialDetected
		runErr = reviewerClass(manifest.Provider, class, "output", inspected.Message)
		manifest.DiscardedNormalizedOutput = &DiscardedObject{SHA256: inspected.SHA256, Reason: string(class)}
	case canonical != nil && runErr == nil:
		size, sum := artifacts.HashBytes(canonical.Canonical)
		accepted := canonical.AcceptedInlineCount
		relocated := canonical.RelocatedInlineCount
		manifest.AcceptedInlineCount = &accepted
		manifest.RelocatedInlineCount = &relocated
		manifest.NormalizedOutput = &RetainedObject{Path: normalize.OutputFileName, SizeBytes: size, SHA256: sum}
		key, err := artifacts.NormalizationKey(work.RunID, manifest.Provider, attempt.AttemptID, normalize.OutputFileName)
		if err != nil {
			class = ClassificationArtifactTransfer
			runErr = reviewerClass(manifest.Provider, class, "s3-upload", "normalized output could not be uploaded")
			manifest.NormalizedOutput = nil
			manifest.AcceptedInlineCount = nil
			manifest.RelocatedInlineCount = nil
			canonical = nil
		} else if err := env.Store.PutImmutable(uploadCtx, work.Bucket, key, bytes.NewReader(canonical.Canonical), size, sum, "application/json"); err != nil {
			class = ClassificationArtifactTransfer
			runErr = reviewerClass(manifest.Provider, class, "s3-upload", "normalized output could not be uploaded")
			manifest.NormalizedOutput = nil
			manifest.AcceptedInlineCount = nil
			manifest.RelocatedInlineCount = nil
			canonical = nil
		} else {
			reviewCopy := canonical.Review
			attempt.Review = &reviewCopy
		}
	case runErr == nil:
		class = reviewer.InvalidOutput
		runErr = reviewerClass(manifest.Provider, class, "output", "normalized output is missing")
	}
	var classifiedErr *reviewer.Error
	if errors.As(runErr, &classifiedErr) {
		if classifiedErr.Provider == "" || classifiedErr.Provider == "normalizer" {
			classifiedErr.Provider = manifest.Provider
		}
		manifest.NativeExitCode = classifiedErr.ExitCode
		manifest.NativeSignal = classifiedErr.Signal
		if classifiedErr.Classification == reviewer.CredentialDetected && manifest.DiscardedNormalizedOutput == nil && inspected != nil && inspected.SHA256 != "" {
			manifest.DiscardedNormalizedOutput = &DiscardedObject{SHA256: inspected.SHA256, Reason: string(reviewer.CredentialDetected)}
			manifest.RawModelOutputSHA256 = inspected.SHA256
			class = reviewer.CredentialDetected
		}
	}
	manifest.CompletedAt = completed.Format(time.RFC3339)
	manifest.ElapsedMS = elapsedMS(started, completed)
	manifest.Classification = string(class)
	manifest.Outcome = outcomeOf(class)
	raw, err := encodeNormalization(manifest)
	if err != nil {
		manifest = markNormalizationUncommitted(manifest)
		attempt.Err = reviewerClass(manifest.Provider, ClassificationArtifactTransfer, "manifest", "normalization manifest could not be encoded")
		attempt.Manifest = manifest
		attempt.Review = nil
		return attempt
	}
	key, err := artifacts.NormalizationKey(work.RunID, manifest.Provider, attempt.AttemptID, "manifest.json")
	if err != nil {
		manifest = markNormalizationUncommitted(manifest)
		attempt.Err = reviewerClass(manifest.Provider, ClassificationArtifactTransfer, "manifest", "normalization manifest could not be uploaded")
		attempt.Manifest = manifest
		attempt.Review = nil
		return attempt
	}
	size, sum := artifacts.HashBytes(raw)
	if err := env.Store.PutImmutable(uploadCtx, work.Bucket, key, bytes.NewReader(raw), size, sum, "application/json"); err != nil {
		manifest = markNormalizationUncommitted(manifest)
		attempt.Err = reviewerClass(manifest.Provider, ClassificationArtifactTransfer, "manifest", "normalization manifest could not be uploaded")
		attempt.Manifest = manifest
		attempt.Review = nil
		return attempt
	}
	attempt.Manifest = manifest
	attempt.ManifestSHA256 = sum
	attempt.ManifestSize = size
	attempt.Err = runErr
	return attempt
}

func markNormalizationUncommitted(manifest NormalizationManifest) NormalizationManifest {
	manifest.Outcome = "failed"
	manifest.Classification = string(ClassificationArtifactTransfer)
	manifest.NormalizedOutput = nil
	manifest.DiscardedNormalizedOutput = nil
	manifest.AcceptedInlineCount = nil
	manifest.RelocatedInlineCount = nil
	return manifest
}

func failedNormalization(provider, attemptID string, started, completed time.Time, class reviewer.Classification, message string) NormalizationAttempt {
	return NormalizationAttempt{
		AttemptID: attemptID,
		Err:       reviewerClass(provider, class, "launch", message),
		Manifest: NormalizationManifest{
			SchemaVersion:          normalizationManifestSchema,
			Provider:               provider,
			NormalizationAttemptID: attemptID,
			Outcome:                "failed",
			Classification:         string(class),
			StartedAt:              started.Format(time.RFC3339),
			CompletedAt:            completed.Format(time.RFC3339),
			ElapsedMS:              elapsedMS(started, completed),
		},
	}
}

func writeLocalCanonical(path string, body []byte) error {
	_ = os.Remove(path)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	success := false
	defer func() {
		_ = file.Close()
		if !success {
			_ = os.Remove(path)
		}
	}()
	if _, err := file.Write(body); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	success = true
	return nil
}

func normalizationInput(runManifestSize int64, runManifestSHA256 string, artifactsList []prepare.Artifact, provider ProviderAttempt) (NormalizationInput, error) {
	if provider.Manifest.NativeOutput == nil || provider.ManifestSHA256 == "" || provider.ManifestSize < 1 {
		return NormalizationInput{}, fmt.Errorf("provider attempt identity is incomplete")
	}
	diff, ok := artifactByPath(artifactsList, "diff.patch")
	if !ok {
		return NormalizationInput{}, fmt.Errorf("reviewed diff identity is missing")
	}
	return NormalizationInput{
		RunManifest: LinkedObject{
			Path:      "run-manifest.json",
			SizeBytes: runManifestSize,
			SHA256:    runManifestSHA256,
		},
		ProviderAttempt: LinkedObject{
			Path:      "providers/" + provider.Provider + "/review/" + provider.AttemptID + "/manifest.json",
			SizeBytes: provider.ManifestSize,
			SHA256:    provider.ManifestSHA256,
		},
		NativeOutput: LinkedObject{
			Path:      "providers/" + provider.Provider + "/review/" + provider.AttemptID + "/native-output",
			SizeBytes: provider.Manifest.NativeOutput.SizeBytes,
			SHA256:    provider.Manifest.NativeOutput.SHA256,
		},
		Diff: LinkedObject{
			Path:      "diff.patch",
			SizeBytes: diff.SizeBytes,
			SHA256:    diff.SHA256,
		},
	}, nil
}

func artifactByPath(arts []prepare.Artifact, path string) (prepare.Artifact, bool) {
	for _, art := range arts {
		if art.Path == path {
			return art, true
		}
	}
	return prepare.Artifact{}, false
}

func materializeNormalizerInput(ctx context.Context, store artifacts.Store, bucket, runID, inputDir, schemaDir string, input NormalizationInput, schemaBytes []byte) error {
	if err := getVerifiedRunObject(ctx, store, bucket, runID, input.NativeOutput, filepath.Join(inputDir, "native-output")); err != nil {
		return err
	}
	if err := getVerifiedRunObject(ctx, store, bucket, runID, input.Diff, filepath.Join(inputDir, "diff.patch")); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(schemaDir, normalize.SchemaFileName), schemaBytes, 0o600)
}

func getVerifiedRunObject(ctx context.Context, store artifacts.Store, bucket, runID string, obj LinkedObject, dest string) error {
	key, err := artifacts.RunKey(runID, obj.Path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	file, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	getErr := store.GetVerified(ctx, bucket, key, file, obj.SizeBytes, obj.SHA256)
	closeErr := file.Close()
	if getErr != nil {
		_ = os.Remove(dest)
		return getErr
	}
	return closeErr
}
