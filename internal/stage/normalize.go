package stage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

type ProviderAttemptIdentity struct {
	ReviewerID string
	Provider   string
	AttemptID  string
}

type LoadedProviderAttempt struct {
	Provider       string
	AttemptID      string
	Manifest       AttemptManifest
	ManifestPath   string
	ManifestSize   int64
	ManifestSHA256 string
	NativeBody     []byte
}

type NormalizationWork struct {
	RunID                  string
	Bucket                 string
	NormalizationAttemptID string
	Model                  string
	Reasoning              string
	Input                  NormalizationInput
	ModelInput             []byte
	SchemaBytes            []byte
	Schemas                normalize.OperationSchemas
}

type NormalizationResult struct {
	AttemptID      string
	Manifest       NormalizationManifest
	ManifestSHA256 string
	ManifestSize   int64
	Review         *normalize.Review
	Skipped        bool
	Err            error
}

func EncodeNormalization(manifest NormalizationManifest) ([]byte, error) {
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("normalization attempt manifest could not be encoded")
	}
	return append(raw, '\n'), nil
}

func NewNormalizationManifest(runID, attemptID, model, reasoning string, input *NormalizationInput, started time.Time) NormalizationManifest {
	return NormalizationManifest{
		SchemaVersion:          normalizationManifestSchema,
		RunID:                  runID,
		NormalizationAttemptID: attemptID,
		Input:                  input,
		Model:                  model,
		Reasoning:              reasoning,
		StartedAt:              started.Format(time.RFC3339),
	}
}

func LoadProviderAttempts(ctx context.Context, store artifacts.Store, bucket, runID string, selected []ProviderAttemptIdentity) ([]LoadedProviderAttempt, error) {
	if len(selected) < 1 {
		return nil, fmt.Errorf("provider completion manifest is missing")
	}
	out := make([]LoadedProviderAttempt, 0, len(selected))
	for _, item := range selected {
		path := manifests.ProviderAttemptPath(item.Provider, item.AttemptID)
		key, err := artifacts.RunKey(runID, path)
		if err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		size, sum, err := store.GetExact(ctx, bucket, key, &buf, artifacts.MaxManifestBytes)
		if err != nil {
			if artifacts.IsNotFound(err) {
				return nil, fmt.Errorf("provider completion manifest is missing: %w", err)
			}
			return nil, fmt.Errorf("provider completion manifest could not be loaded: %w", err)
		}
		manifest, err := manifests.DecodeProviderAttempt(buf.Bytes())
		if err != nil {
			return nil, fmt.Errorf("provider completion manifest is corrupt: %w", err)
		}
		if manifest.RunID != runID || manifest.Provider != item.Provider || manifest.ProviderAttemptID != item.AttemptID {
			return nil, fmt.Errorf("provider attempt does not match the selected identity")
		}
		if manifest.ReviewerKey() != manifests.ReviewerKey(item.Provider, item.ReviewerID) {
			return nil, fmt.Errorf("provider attempt does not match selected reviewer instance")
		}
		loaded := LoadedProviderAttempt{
			Provider:       item.Provider,
			AttemptID:      item.AttemptID,
			Manifest:       manifest,
			ManifestPath:   path,
			ManifestSize:   size,
			ManifestSHA256: sum,
		}
		if manifest.Outcome == "success" && manifest.NativeOutput != nil {
			nativeIdent := LinkedObject{
				Path:      manifests.ProviderOutputPath(item.Provider, item.AttemptID),
				SizeBytes: manifest.NativeOutput.SizeBytes,
				SHA256:    manifest.NativeOutput.SHA256,
			}
			body, err := getVerifiedRunBytes(ctx, store, bucket, runID, nativeIdent, normalize.NativeBodyLimitBytes)
			if err != nil {
				return nil, err
			}
			loaded.NativeBody = body
		}
		if manifest.RecordedBy == "orchestration" {
			body, err := getVerifiedRunBytes(ctx, store, bucket, runID, *manifest.LaunchEvidence, artifacts.MaxManifestBytes)
			if err != nil {
				return nil, fmt.Errorf("provider launch evidence could not be verified: %w", err)
			}
			if err := manifests.VerifyProviderLaunchEvidence(body, manifest); err != nil {
				return nil, err
			}
		}
		out = append(out, loaded)
	}
	return out, nil
}

func AllProvidersFailed(loaded []LoadedProviderAttempt) bool {
	if len(loaded) < 1 {
		return false
	}
	for _, item := range loaded {
		if item.Manifest.Outcome != "failed" {
			return false
		}
	}
	return true
}

func NormalizationInputFrom(runSize int64, runSHA string, artifactsList []prepare.Artifact, loaded []LoadedProviderAttempt, modelInput []byte) (NormalizationInput, error) {
	if len(loaded) < 1 || len(modelInput) < 1 {
		return NormalizationInput{}, fmt.Errorf("normalization input identity is incomplete")
	}
	diff, ok := artifactByPath(artifactsList, "diff.patch")
	if !ok {
		return NormalizationInput{}, fmt.Errorf("reviewed diff identity is missing")
	}
	_, modelSum := artifacts.HashBytes(modelInput)
	providers := make([]manifests.NormalizationProviderInput, 0, len(loaded))
	for _, item := range loaded {
		entry := manifests.NormalizationProviderInput{
			ReviewerID:        item.Manifest.ReviewerID,
			Provider:          item.Provider,
			ProviderAttemptID: item.AttemptID,
			AttemptManifest: LinkedObject{
				Path:      item.ManifestPath,
				SizeBytes: item.ManifestSize,
				SHA256:    item.ManifestSHA256,
			},
		}
		if item.Manifest.NativeOutput != nil {
			native := LinkedObject{
				Path:      manifests.ProviderOutputPath(item.Provider, item.AttemptID),
				SizeBytes: item.Manifest.NativeOutput.SizeBytes,
				SHA256:    item.Manifest.NativeOutput.SHA256,
			}
			entry.NativeOutput = &native
		}
		providers = append(providers, entry)
	}
	return NormalizationInput{
		RunManifest: LinkedObject{
			Path:      "run-manifest.json",
			SizeBytes: runSize,
			SHA256:    runSHA,
		},
		Diff: LinkedObject{
			Path:      "diff.patch",
			SizeBytes: diff.SizeBytes,
			SHA256:    diff.SHA256,
		},
		ModelInput: LinkedObject{
			Path:      normalize.ModelInputFileName,
			SizeBytes: int64(len(modelInput)),
			SHA256:    modelSum,
		},
		Providers: providers,
	}, nil
}

func ComposeSources(loaded []LoadedProviderAttempt) []normalize.ProviderSource {
	out := make([]normalize.ProviderSource, 0, len(loaded))
	for _, item := range loaded {
		out = append(out, normalize.ProviderSource{
			ReviewerID:      item.Manifest.ReviewerID,
			Label:           item.Manifest.ReviewerLabel,
			Reasoning:       item.Manifest.Reasoning,
			ReviewIntensity: item.Manifest.ReviewIntensity,
			Model:           item.Manifest.Model,
			Attempt:         item.Manifest.ProviderAttemptID,
			Provider:        item.Provider,
			Classification:  item.Manifest.Classification,
			Body:            item.NativeBody,
		})
	}
	return out
}

func PersistNormalizationConfig(ctx context.Context, store artifacts.Store, work NormalizationWork) (*VersionedObject, *VersionedObject, *RetainedObject, error) {
	instruction := []byte(normalize.Instruction)
	instructionObj, err := putNormalizationObject(ctx, store, work, normalize.InstructionFileName, instruction, "text/plain; charset=utf-8", normalize.InstructionVersion)
	if err != nil {
		return nil, nil, nil, err
	}
	schemaObj, err := putNormalizationObject(ctx, store, work, normalize.SchemaObjectName, work.SchemaBytes, "application/json", normalize.SchemaVersion)
	if err != nil {
		return instructionObj, nil, nil, err
	}
	if len(work.ModelInput) < 1 {
		return instructionObj, schemaObj, nil, fmt.Errorf("composed model input is missing")
	}
	key, err := artifacts.NormalizationKey(work.RunID, work.NormalizationAttemptID, normalize.ModelInputFileName)
	if err != nil {
		return instructionObj, schemaObj, nil, err
	}
	size, sum := artifacts.HashBytes(work.ModelInput)
	if err := store.PutImmutable(ctx, work.Bucket, key, bytes.NewReader(work.ModelInput), size, sum, "text/plain; charset=utf-8"); err != nil {
		return instructionObj, schemaObj, nil, err
	}
	modelInput := &RetainedObject{Path: normalize.ModelInputFileName, SizeBytes: size, SHA256: sum}
	return instructionObj, schemaObj, modelInput, nil
}

func putNormalizationObject(ctx context.Context, store artifacts.Store, work NormalizationWork, relative string, body []byte, contentType, version string) (*VersionedObject, error) {
	key, err := artifacts.NormalizationKey(work.RunID, work.NormalizationAttemptID, relative)
	if err != nil {
		return nil, err
	}
	size, sum := artifacts.HashBytes(body)
	if err := store.PutImmutable(ctx, work.Bucket, key, bytes.NewReader(body), size, sum, contentType); err != nil {
		return nil, err
	}
	return &VersionedObject{Path: relative, SizeBytes: size, SHA256: sum, Version: version}, nil
}

func MaterializeNormalizerInput(inputDir, schemaDir string, modelInput, schemaBytes []byte) error {
	if err := os.MkdirAll(inputDir, 0o755); err != nil {
		return fmt.Errorf("normalizer input directory could not be created: %w", pathCause(err))
	}
	if err := os.MkdirAll(schemaDir, 0o755); err != nil {
		return fmt.Errorf("normalizer schema directory could not be created: %w", pathCause(err))
	}
	if err := os.WriteFile(filepath.Join(inputDir, normalize.ModelInputFileName), modelInput, 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(schemaDir, normalize.SchemaFileName), schemaBytes, 0o600)
}

func pathCause(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) && pe.Err != nil {
		return pe.Err
	}
	return err
}

func getVerifiedRunBytes(ctx context.Context, store artifacts.Store, bucket, runID string, obj LinkedObject, maxSize int64) ([]byte, error) {
	if obj.SizeBytes > maxSize {
		return nil, fmt.Errorf("artifact exceeds the size limit")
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

type NormalizationCommit struct {
	Store     artifacts.Store
	Now       func() time.Time
	Work      NormalizationWork
	Manifest  NormalizationManifest
	Started   time.Time
	Inspected *normalize.InspectedRaw
	Canonical *normalize.CanonicalResult
	Draft     *normalize.CanonicalResult
	DraftRaw  *normalize.InspectedRaw
	LogBytes  []byte
	RunErr    error
}

func CommitNormalization(ctx context.Context, req NormalizationCommit) NormalizationResult {
	_ = ctx
	if req.Inspected != nil && req.Inspected.Body != nil {
		defer zero(req.Inspected.Body)
	}
	if req.DraftRaw != nil && req.DraftRaw.Body != nil {
		defer zero(req.DraftRaw.Body)
	}
	if req.Canonical != nil && req.Canonical.Canonical != nil {
		defer zero(req.Canonical.Canonical)
	}
	if req.Draft != nil && req.Draft.Canonical != nil {
		defer zero(req.Draft.Canonical)
	}
	now := time.Now().UTC()
	if req.Now != nil {
		now = req.Now()
	}
	completed := now
	uploadCtx, cancelUpload := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelUpload()
	work := req.Work
	manifest := req.Manifest
	runErr := req.RunErr
	class := reviewer.Classify(runErr)
	attempt := NormalizationResult{AttemptID: work.NormalizationAttemptID}
	if req.DraftRaw != nil && req.DraftRaw.SHA256 != "" {
		manifest.RawModelOutputSHA256 = req.DraftRaw.SHA256
	} else if req.Inspected != nil && req.Inspected.SHA256 != "" {
		manifest.RawModelOutputSHA256 = req.Inspected.SHA256
	}
	if obj, err := putOptionalNormalizationObject(uploadCtx, req.Store, work, normalize.DraftOutputFileName, canonicalBytes(req.Draft), "application/json"); err != nil {
		class = ClassificationArtifactTransfer
		runErr = Classified(manifests.ScopeAggregate, class, "s3-upload", "draft output could not be uploaded")
		req.Canonical = nil
	} else if obj != nil {
		manifest.DraftOutput = obj
	}
	if obj, err := putOptionalNormalizationObject(uploadCtx, req.Store, work, normalize.CallLogFileName, req.LogBytes, "application/json"); err != nil {
		class = ClassificationArtifactTransfer
		runErr = Classified(manifests.ScopeAggregate, class, "s3-upload", "call log could not be uploaded")
		req.Canonical = nil
		manifest.NormalizedOutput = nil
	} else if obj != nil {
		manifest.CallLog = obj
	}
	switch {
	case req.Inspected != nil && req.Inspected.CredentialDetected:
		class = reviewer.CredentialDetected
		runErr = Classified(manifests.ScopeAggregate, class, "output", req.Inspected.Message)
		manifest.DiscardedNormalizedOutput = &DiscardedObject{SHA256: req.Inspected.SHA256, Reason: string(class)}
	case req.Canonical != nil && runErr == nil:
		size, sum := artifacts.HashBytes(req.Canonical.Canonical)
		manifest.NormalizedOutput = &RetainedObject{Path: normalize.OutputFileName, SizeBytes: size, SHA256: sum}
		key, err := artifacts.NormalizationKey(work.RunID, attempt.AttemptID, normalize.OutputFileName)
		if err != nil {
			class = ClassificationArtifactTransfer
			runErr = Classified(manifests.ScopeAggregate, class, "s3-upload", "normalized output could not be uploaded")
			manifest.NormalizedOutput = nil
			req.Canonical = nil
		} else if err := req.Store.PutImmutable(uploadCtx, work.Bucket, key, bytes.NewReader(req.Canonical.Canonical), size, sum, "application/json"); err != nil {
			class = ClassificationArtifactTransfer
			runErr = Classified(manifests.ScopeAggregate, class, "s3-upload", "normalized output could not be uploaded")
			manifest.NormalizedOutput = nil
			req.Canonical = nil
		} else {
			reviewCopy := req.Canonical.Review
			attempt.Review = &reviewCopy
		}
	case runErr == nil:
		class = reviewer.InvalidOutput
		runErr = Classified(manifests.ScopeAggregate, class, "output", "normalized output is missing")
	}
	var classifiedErr *reviewer.Error
	if errors.As(runErr, &classifiedErr) {
		if class == reviewer.CredentialDetected && classifiedErr.DiscardedSHA256 != "" {
			manifest.DiscardedNormalizedOutput = &DiscardedObject{SHA256: classifiedErr.DiscardedSHA256, Reason: string(class)}
		}
		if classifiedErr.Provider == "" {
			classifiedErr.Provider = manifests.ScopeAggregate
		}
		manifest.NativeExitCode = classifiedErr.ExitCode
		manifest.NativeSignal = classifiedErr.Signal
		if classifiedErr.Classification == reviewer.CredentialDetected && manifest.DiscardedNormalizedOutput == nil && req.Inspected != nil && req.Inspected.SHA256 != "" {
			manifest.DiscardedNormalizedOutput = &DiscardedObject{SHA256: req.Inspected.SHA256, Reason: string(reviewer.CredentialDetected)}
			manifest.RawModelOutputSHA256 = req.Inspected.SHA256
			class = reviewer.CredentialDetected
		}
	}
	manifest.CompletedAt = completed.Format(time.RFC3339)
	manifest.ElapsedMS = elapsedMS(req.Started, completed)
	manifest.Classification = string(class)
	manifest.Failure = reviewer.FailureMessage(runErr)
	manifest.Outcome = outcomeOf(class)
	raw, err := EncodeNormalization(manifest)
	if err != nil {
		manifest = markNormalizationUncommitted(manifest)
		attempt.Err = Classified(manifests.ScopeAggregate, ClassificationArtifactTransfer, "manifest", "normalization manifest could not be encoded")
		attempt.Manifest = manifest
		attempt.Review = nil
		return attempt
	}
	key, err := artifacts.NormalizationKey(work.RunID, attempt.AttemptID, "manifest.json")
	if err != nil {
		manifest = markNormalizationUncommitted(manifest)
		attempt.Err = Classified(manifests.ScopeAggregate, ClassificationArtifactTransfer, "manifest", "normalization manifest could not be uploaded")
		attempt.Manifest = manifest
		attempt.Review = nil
		return attempt
	}
	size, sum := artifacts.HashBytes(raw)
	if err := req.Store.PutImmutable(uploadCtx, work.Bucket, key, bytes.NewReader(raw), size, sum, "application/json"); err != nil {
		manifest = markNormalizationUncommitted(manifest)
		attempt.Err = Classified(manifests.ScopeAggregate, ClassificationArtifactTransfer, "manifest", "normalization manifest could not be uploaded")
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
	return manifest
}

func canonicalBytes(result *normalize.CanonicalResult) []byte {
	if result == nil {
		return nil
	}
	return result.Canonical
}

func putOptionalNormalizationObject(ctx context.Context, store artifacts.Store, work NormalizationWork, relative string, body []byte, contentType string) (*RetainedObject, error) {
	if len(body) < 1 {
		return nil, nil
	}
	key, err := artifacts.NormalizationKey(work.RunID, work.NormalizationAttemptID, relative)
	if err != nil {
		return nil, err
	}
	size, sum := artifacts.HashBytes(body)
	if err := store.PutImmutable(ctx, work.Bucket, key, bytes.NewReader(body), size, sum, contentType); err != nil {
		return nil, err
	}
	return &RetainedObject{Path: relative, SizeBytes: size, SHA256: sum}, nil
}

func FailedNormalization(attemptID string, started, completed time.Time, class reviewer.Classification, message string) NormalizationResult {
	return NormalizationResult{
		AttemptID: attemptID,
		Err:       Classified(manifests.ScopeAggregate, class, "launch", message),
		Manifest: NormalizationManifest{
			SchemaVersion:          normalizationManifestSchema,
			NormalizationAttemptID: attemptID,
			Outcome:                "failed",
			Classification:         string(class),
			StartedAt:              started.Format(time.RFC3339),
			CompletedAt:            completed.Format(time.RFC3339),
			ElapsedMS:              elapsedMS(started, completed),
		},
	}
}

func WriteLocalCanonical(path string, body []byte) error {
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

func artifactByPath(arts []prepare.Artifact, path string) (prepare.Artifact, bool) {
	for _, art := range arts {
		if art.Path == path {
			return art, true
		}
	}
	return prepare.Artifact{}, false
}

func ManifestCommittedNormalization(result NormalizationResult) bool {
	return result.ManifestSHA256 != "" && result.ManifestSize > 0 && artifacts.ValidID(result.AttemptID)
}
