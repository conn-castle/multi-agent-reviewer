package cloudstage

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func Normalize(ctx context.Context, raw []byte, host Host) (outcome Outcome, retErr error) {
	defer describeStage("normalize", raw, &outcome, &retErr)
	host = host.defaults()
	req, err := DecodeNormalize(raw)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	ctx = telemetry.Local(ctx, "normalize", req.RunID)
	storePhase := telemetry.Start(ctx, "open_store")
	store, err := host.loadStore(ctx)
	storePhase(err)
	if err != nil {
		return uncommittedNormalize(req, host, reviewer.LaunchFailed, "S3 store could not be opened")
	}
	hydratePhase := telemetry.Start(ctx, "hydrate_input")
	err = req.hydrate(ctx, store)
	hydratePhase(err)
	if err != nil {
		return uncommittedNormalize(req, host, reviewer.InvalidRequest, "stored normalization input could not be verified: "+err.Error())
	}
	var cancel context.CancelFunc
	ctx, cancel = withStageTimeout(ctx, normalize.DefaultTimeout)
	defer cancel()
	started := host.Now()
	timingPrefix, _ := artifacts.NormalizationPrefix(req.RunID, req.NormalizationAttemptID)
	ctx, trace, err := telemetry.With(ctx, store, req.Bucket, timingPrefix+"/timing")
	if err != nil {
		return uncommittedNormalize(req, host, reviewer.LaunchFailed, "timing identity could not be created")
	}
	defer finishStageTrace(&outcome, &retErr, trace)
	selected := make([]stage.ProviderAttemptIdentity, 0, len(req.Providers))
	for _, item := range req.Providers {
		selected = append(selected, stage.ProviderAttemptIdentity{Provider: item.Provider, AttemptID: item.ProviderAttemptID, ReviewerID: item.ReviewerID})
	}
	phase := telemetry.Start(ctx, "download_provider_results")
	loaded, err := stage.LoadProviderAttempts(ctx, store, req.Bucket, req.RunID, selected)
	phase(err)
	if err != nil {
		return uncommittedNormalize(req, host, stage.ClassificationArtifactTransfer, providerLoadDiagnostic(err))
	}
	if stage.AllProvidersFailed(loaded) {
		out := Outcome{Status: StatusNoop, Classification: string(reviewer.NativeFailed)}
		return out, nil
	}
	phase = telemetry.Start(ctx, "download_run_manifest")
	runLoaded, err := stage.LoadRunManifest(ctx, store, req.Bucket, req.RunID)
	phase(err)
	if err != nil {
		return commitNormalize(ctx, host, store, req, started, nil, nil, reviewerClass(reviewer.Codex, stage.ClassificationArtifactTransfer, "s3-download", "run manifest could not be verified"))
	}
	phase = telemetry.Start(ctx, "download_diff")
	diff, err := loadRunDiff(ctx, store, req.Bucket, req.RunID, runLoaded.Manifest)
	phase(err)
	if err != nil {
		return commitNormalize(ctx, host, store, req, started, nil, nil, reviewerClass(reviewer.Codex, stage.ClassificationArtifactTransfer, "s3-download", "reviewed diff could not be verified"))
	}
	modelInput, err := normalize.ComposeModelInput(stage.ComposeSources(loaded), diff)
	if err != nil {
		return commitNormalize(ctx, host, store, req, started, nil, nil, err)
	}
	schemas, err := host.Schemas()
	if err != nil {
		return commitNormalize(ctx, host, store, req, started, nil, nil, err)
	}
	input, err := stage.NormalizationInputFrom(runLoaded.Size, runLoaded.SHA256, runLoaded.Manifest.Artifacts, loaded, modelInput)
	if err != nil {
		return commitNormalize(ctx, host, store, req, started, nil, nil, reviewerClass(reviewer.Codex, stage.ClassificationArtifactTransfer, "input", err.Error()))
	}
	selection := containerrun.Defaults[reviewer.Codex]
	if runLoaded.Manifest.Settings != nil {
		selection = runLoaded.Manifest.Settings.Settings.Synthesis
	}
	work := stage.NormalizationWork{
		RunID:                  req.RunID,
		Bucket:                 req.Bucket,
		NormalizationAttemptID: req.NormalizationAttemptID,
		Model:                  selection.Model,
		Reasoning:              selection.Reasoning,
		Input:                  input,
		ModelInput:             modelInput,
		SchemaBytes:            schemas.Final,
		Schemas:                schemas,
	}
	manifest := stage.NewNormalizationManifest(work.RunID, work.NormalizationAttemptID, work.Model, work.Reasoning, &work.Input, started)
	phase = telemetry.Start(ctx, "upload_configuration")
	instructionObj, schemaObj, modelObj, cfgErr := stage.PersistNormalizationConfig(ctx, store, work)
	phase(cfgErr)
	manifest.Instruction = instructionObj
	manifest.OutputSchema = schemaObj
	manifest.ModelInput = modelObj
	if cfgErr != nil {
		return commitNormalize(ctx, host, store, req, started, &work, &manifest, reviewerClass(reviewer.Codex, stage.ClassificationArtifactTransfer, "s3-upload", "normalization configuration could not be uploaded"))
	}
	if req.Fixture {
		return fixtureNormalizedResult(ctx, host, store, req, started, work, manifest)
	}
	workDir := filepath.Join(WorkRoot, "normalization")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return commitNormalize(ctx, host, store, req, started, &work, &manifest, reviewerClass(reviewer.Codex, reviewer.LaunchFailed, "output", "private output directory could not be created"))
	}
	if err := PrepareNativeRuntime(); err != nil {
		return commitNormalize(ctx, host, store, req, started, &work, &manifest, err)
	}
	cfg, err := StageReviewerConfig(reviewer.Codex)
	if err != nil {
		return commitNormalize(ctx, host, store, req, started, &work, &manifest, err)
	}
	prefix, err := artifacts.NormalizationPrefix(req.RunID, req.NormalizationAttemptID)
	if err != nil {
		return commitNormalize(ctx, host, store, req, started, &work, &manifest, err)
	}
	if err := cfg.ConfigureEvidence(reviewer.EvidenceConfig{Store: store, Bucket: req.Bucket, Prefix: prefix + "/evidence", Provider: reviewer.Codex, Model: work.Model, Reasoning: work.Reasoning, Operation: "normalize"}); err != nil {
		return commitNormalize(ctx, host, store, req, started, &work, &manifest, err)
	}
	piped, pipeErr := normalize.RunPipeline(ctx, hostedNormalizer{cfg: cfg}, normalize.PipelineWork{
		Model:      work.Model,
		Reasoning:  work.Reasoning,
		ModelInput: work.ModelInput,
		Diff:       diff,
		WorkDir:    workDir,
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
		return finishHostedNormalization(ctx, host, store, req, started, work, manifest, piped, pipeErr)
	}
	if piped.Final == nil {
		return finishHostedNormalization(ctx, host, store, req, started, work, manifest, piped, reviewerClass(reviewer.Codex, reviewer.InvalidOutput, "output", "normalized output is missing"))
	}
	outputPath := filepath.Join(workDir, normalize.OutputFileName)
	if err := stage.WriteLocalCanonical(outputPath, piped.Final.Canonical); err != nil {
		return finishHostedNormalization(ctx, host, store, req, started, work, manifest, piped, reviewerClass(reviewer.Codex, reviewer.LaunchFailed, "output", "normalized output could not be written"))
	}
	return finishHostedNormalization(ctx, host, store, req, started, work, manifest, piped, nil)
}

func providerLoadDiagnostic(err error) string {
	if message, ok := artifacts.ServiceMessage(err); ok {
		return message
	}
	for _, diagnosis := range []string{
		"provider completion manifest is missing",
		"provider completion manifest is corrupt",
		"provider launch evidence could not be verified",
		"provider launch evidence linkage is invalid",
	} {
		if strings.Contains(err.Error(), diagnosis) {
			return diagnosis
		}
	}
	return "provider completion manifest could not be verified"
}

type hostedNormalizer struct {
	cfg reviewer.Config
}

func (h hostedNormalizer) Normalize(ctx context.Context, req normalize.Request) error {
	inputDir := filepath.Dir(req.InputPath)
	schemaDir := filepath.Dir(req.SchemaPath)
	outputDir := filepath.Dir(req.OutputPath)
	if err := HandOffReadableTree(inputDir); err != nil {
		return err
	}
	if err := HandOffReadableTree(schemaDir); err != nil {
		return err
	}
	if err := HandOffSearchPath(inputDir, WorkRoot); err != nil {
		return err
	}
	if err := HandOffSearchPath(schemaDir, WorkRoot); err != nil {
		return err
	}
	if err := HandOffSearchPath(outputDir, WorkRoot); err != nil {
		return err
	}
	cfg := h.cfg
	callID := filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(req.InputPath)))) + "-" + filepath.Base(filepath.Dir(filepath.Dir(req.InputPath)))
	cfg.Runtime = filepath.Join(RuntimeRoot, callID)
	if err := prepareNativeRuntime(cfg.Runtime, "/tmp", NativeUID, NativeGID); err != nil {
		return err
	}
	if cfg.Evidence != nil {
		e := *cfg.Evidence
		e.Prefix += "/" + callID
		e.Operation = string(req.Operation)
		e.Result = req.Evidence
		cfg.Evidence = &e
	}
	return normalize.NewCodex(cfg).Normalize(ctx, req)
}

func finishHostedNormalization(ctx context.Context, host Host, store artifacts.Store, req NormalizeRequest, started time.Time, work stage.NormalizationWork, manifest stage.NormalizationManifest, piped normalize.PipelineResult, runErr error) (Outcome, error) {
	phase := telemetry.Start(ctx, "upload_normalization_result")
	committed := stage.CommitNormalization(ctx, stage.NormalizationCommit{
		Store:     store,
		Now:       host.Now,
		Work:      work,
		Manifest:  manifest,
		Started:   started,
		Inspected: piped.Inspected,
		Canonical: piped.Final,
		Draft:     piped.Draft,
		DraftRaw:  hostedDraftRaw(piped),
		LogBytes:  piped.LogBytes,
		RunErr:    runErr,
	})
	phase(committed.Err)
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
	return finishHostedNormalization(ctx, host, store, req, started, *work, *manifest, normalize.PipelineResult{}, runErr)
}

func hostedDraftRaw(piped normalize.PipelineResult) *normalize.InspectedRaw {
	if piped.DraftRaw.SHA256 == "" && piped.DraftRaw.Body == nil && !piped.DraftRaw.CredentialDetected {
		return piped.Inspected
	}
	raw := piped.DraftRaw
	return &raw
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
