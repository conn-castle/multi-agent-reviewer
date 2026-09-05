package cloudstage

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

func Normalize(ctx context.Context, raw []byte, host Host) (Outcome, error) {
	host = host.defaults()
	req, err := DecodeNormalize(raw)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	store, err := host.loadStore(ctx)
	if err != nil {
		return uncommittedNormalize(req, host, reviewer.LaunchFailed, "S3 store could not be opened")
	}
	var cancel context.CancelFunc
	ctx, cancel = withStageTimeout(ctx, normalize.DefaultTimeout)
	defer cancel()
	started := host.Now()
	selected := make([]stage.ProviderAttemptIdentity, 0, len(req.Providers))
	for _, item := range req.Providers {
		selected = append(selected, stage.ProviderAttemptIdentity{Provider: item.Provider, AttemptID: item.ProviderAttemptID})
	}
	loaded, err := stage.LoadProviderAttempts(ctx, store, req.Bucket, req.RunID, selected)
	if err != nil {
		return uncommittedNormalize(req, host, stage.ClassificationArtifactTransfer, "provider completion manifest is missing")
	}
	if stage.AllProvidersFailed(loaded) {
		out := Outcome{Status: StatusNoop, Classification: string(reviewer.NativeFailed)}
		return out, nil
	}
	runLoaded, err := stage.LoadRunManifest(ctx, store, req.Bucket, req.RunID)
	if err != nil {
		return commitNormalize(ctx, host, store, req, started, nil, nil, reviewerClass(reviewer.Codex, stage.ClassificationArtifactTransfer, "s3-download", "run manifest could not be verified"))
	}
	diff, err := loadRunDiff(ctx, store, req.Bucket, req.RunID, runLoaded.Manifest)
	if err != nil {
		return commitNormalize(ctx, host, store, req, started, nil, nil, reviewerClass(reviewer.Codex, stage.ClassificationArtifactTransfer, "s3-download", "reviewed diff could not be verified"))
	}
	modelInput, err := normalize.ComposeModelInput(stage.ComposeSources(loaded), diff)
	if err != nil {
		return commitNormalize(ctx, host, store, req, started, nil, nil, err)
	}
	schemaBytes, err := loadNormalizationSchema()
	if err != nil {
		return commitNormalize(ctx, host, store, req, started, nil, nil, err)
	}
	input, err := stage.NormalizationInputFrom(runLoaded.Size, runLoaded.SHA256, runLoaded.Manifest.Artifacts, loaded, modelInput)
	if err != nil {
		return commitNormalize(ctx, host, store, req, started, nil, nil, reviewerClass(reviewer.Codex, stage.ClassificationArtifactTransfer, "input", err.Error()))
	}
	selection := containerrun.Defaults[reviewer.Codex]
	work := stage.NormalizationWork{
		RunID:                  req.RunID,
		Bucket:                 req.Bucket,
		NormalizationAttemptID: req.NormalizationAttemptID,
		Model:                  selection.Model,
		Reasoning:              selection.Reasoning,
		Input:                  input,
		ModelInput:             modelInput,
		SchemaBytes:            schemaBytes,
	}
	manifest := stage.NewNormalizationManifest(work.RunID, work.NormalizationAttemptID, work.Model, work.Reasoning, &work.Input, started)
	instructionObj, schemaObj, modelObj, cfgErr := stage.PersistNormalizationConfig(ctx, store, work)
	manifest.Instruction = instructionObj
	manifest.OutputSchema = schemaObj
	manifest.ModelInput = modelObj
	if cfgErr != nil {
		return commitNormalize(ctx, host, store, req, started, &work, &manifest, reviewerClass(reviewer.Codex, stage.ClassificationArtifactTransfer, "s3-upload", "normalization configuration could not be uploaded"))
	}
	if req.Fixture {
		return fixtureNormalizedResult(ctx, host, store, req, started, work, manifest)
	}
	inputDir := filepath.Join(WorkRoot, "norm-input")
	schemaDir := filepath.Join(WorkRoot, "norm-schema")
	outputDir := filepath.Join(WorkRoot, "norm-output")
	if err := os.MkdirAll(outputDir, 0o700); err != nil {
		return commitNormalize(ctx, host, store, req, started, &work, &manifest, reviewerClass(reviewer.Codex, reviewer.LaunchFailed, "output", "private output directory could not be created"))
	}
	if err := PrepareNativeRuntime(); err != nil {
		return commitNormalize(ctx, host, store, req, started, &work, &manifest, err)
	}
	if err := stage.MaterializeNormalizerInput(inputDir, schemaDir, work.ModelInput, work.SchemaBytes); err != nil {
		return commitNormalize(ctx, host, store, req, started, &work, &manifest, reviewerClass(reviewer.Codex, reviewer.LaunchFailed, "output", "normalizer directories could not be created"))
	}
	if err := HandOffReadableTree(inputDir); err != nil {
		return commitNormalize(ctx, host, store, req, started, &work, &manifest, err)
	}
	if err := HandOffReadableTree(schemaDir); err != nil {
		return commitNormalize(ctx, host, store, req, started, &work, &manifest, err)
	}
	cfg, err := StageReviewerConfig(reviewer.Codex)
	if err != nil {
		return commitNormalize(ctx, host, store, req, started, &work, &manifest, err)
	}
	outputPath := filepath.Join(outputDir, normalize.OutputFileName)
	runErr := normalize.NewCodex(cfg).Normalize(ctx, normalize.Request{
		InputPath:  filepath.Join(inputDir, normalize.ModelInputFileName),
		SchemaPath: filepath.Join(schemaDir, normalize.SchemaFileName),
		OutputPath: outputPath,
		Model:      work.Model,
		Reasoning:  work.Reasoning,
	})
	inspected, inspectErr := normalize.InspectRawFile(outputPath)
	if runErr != nil {
		return finishHostedNormalization(ctx, host, store, req, started, work, manifest, &inspected, nil, runErr)
	}
	if inspectErr != nil {
		return finishHostedNormalization(ctx, host, store, req, started, work, manifest, &inspected, nil, inspectErr)
	}
	canonical, canonErr := normalize.Canonicalize(inspected.Body)
	if canonErr != nil {
		_ = os.Remove(outputPath)
		return finishHostedNormalization(ctx, host, store, req, started, work, manifest, &inspected, nil, canonErr)
	}
	if err := stage.WriteLocalCanonical(outputPath, canonical.Canonical); err != nil {
		return finishHostedNormalization(ctx, host, store, req, started, work, manifest, &inspected, nil, reviewerClass(reviewer.Codex, reviewer.LaunchFailed, "output", "normalized output could not be written"))
	}
	return finishHostedNormalization(ctx, host, store, req, started, work, manifest, &inspected, &canonical, nil)
}

func finishHostedNormalization(ctx context.Context, host Host, store artifacts.Store, req NormalizeRequest, started time.Time, work stage.NormalizationWork, manifest stage.NormalizationManifest, inspected *normalize.InspectedRaw, canonical *normalize.CanonicalResult, runErr error) (Outcome, error) {
	committed := stage.CommitNormalization(ctx, stage.NormalizationCommit{
		Store:     store,
		Now:       host.Now,
		Work:      work,
		Manifest:  manifest,
		Started:   started,
		Inspected: inspected,
		Canonical: canonical,
		RunErr:    runErr,
	})
	if !stage.ManifestCommittedNormalization(committed) {
		out := Outcome{Status: StatusFinalizerFailed, Classification: committed.Manifest.Classification}
		if committed.Err != nil {
			return out, committed.Err
		}
		return out, reviewerClass(reviewer.Codex, stage.ClassificationArtifactTransfer, "manifest", "normalization manifest could not be uploaded")
	}
	out := Outcome{Status: StatusRecorded, Classification: committed.Manifest.Classification}
	return withFailureDetail(out, runErr), nil
}

func commitNormalize(ctx context.Context, host Host, store artifacts.Store, req NormalizeRequest, started time.Time, work *stage.NormalizationWork, manifest *stage.NormalizationManifest, runErr error) (Outcome, error) {
	if work == nil {
		w := stage.NormalizationWork{
			RunID:                  req.RunID,
			Bucket:                 req.Bucket,
			NormalizationAttemptID: req.NormalizationAttemptID,
			Model:                  containerrun.Defaults[reviewer.Codex].Model,
			Reasoning:              containerrun.Defaults[reviewer.Codex].Reasoning,
		}
		work = &w
	}
	if manifest == nil {
		m := stage.NewNormalizationManifest(work.RunID, work.NormalizationAttemptID, work.Model, work.Reasoning, nil, started)
		manifest = &m
	}
	return finishHostedNormalization(ctx, host, store, req, started, *work, *manifest, nil, nil, runErr)
}

func uncommittedNormalize(req NormalizeRequest, host Host, class reviewer.Classification, message string) (Outcome, error) {
	out := Outcome{Status: StatusFinalizerFailed, Classification: string(class)}
	return out, reviewerClass(reviewer.Codex, class, "launch", message)
}

func loadRunDiff(ctx context.Context, store artifacts.Store, bucket, runID string, run stage.ManifestView) ([]byte, error) {
	for _, art := range run.Artifacts {
		if art.Path == "diff.patch" {
			return stageGetDiff(ctx, store, bucket, runID, art.SizeBytes, art.SHA256)
		}
	}
	return nil, reviewerClass(reviewer.Codex, reviewer.InvalidRequest, "diff", "reviewed diff identity is missing")
}

func stageGetDiff(ctx context.Context, store artifacts.Store, bucket, runID string, size int64, sha string) ([]byte, error) {
	ident := stage.LinkedObject{Path: "diff.patch", SizeBytes: size, SHA256: sha}
	key, err := artifacts.RunKey(runID, ident.Path)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := store.GetVerified(ctx, bucket, key, &buf, ident.SizeBytes, ident.SHA256); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
