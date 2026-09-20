package stage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// ProviderCommit is one provider-attempt completion write.
type ProviderCommit struct {
	Store     artifacts.Store
	Now       func() time.Time
	Bucket    string
	Manifest  AttemptManifest
	Started   time.Time
	Inspected *reviewer.InspectedOutput
	RunErr    error
}

// ProviderResult is the committed attempt identity or an uncommitted failure.
type ProviderResult struct {
	Manifest       AttemptManifest
	ManifestSHA256 string
	ManifestSize   int64
	Err            error
}

func EncodeAttempt(manifest AttemptManifest) ([]byte, error) {
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("provider attempt manifest could not be encoded")
	}
	if _, err := manifests.DecodeProviderAttempt(raw); err != nil {
		return nil, fmt.Errorf("provider attempt manifest is invalid: %w", err)
	}
	return append(raw, '\n'), nil
}

func NewProviderManifest(runID, provider, attemptID, model, reasoning, runSHA string, runSize int64, started time.Time) AttemptManifest {
	return AttemptManifest{
		SchemaVersion:     attemptManifestSchema,
		RunID:             runID,
		ProviderAttemptID: attemptID,
		Provider:          provider,
		Input: InputIdentity{
			RunManifestPath:      "run-manifest.json",
			RunManifestSHA256:    runSHA,
			RunManifestSizeBytes: runSize,
		},
		Model:     model,
		Reasoning: reasoning,
		StartedAt: started.Format(time.RFC3339),
	}
}

func CommitProvider(ctx context.Context, req ProviderCommit) ProviderResult {
	_ = ctx
	if req.Inspected != nil && req.Inspected.Body != nil {
		defer zero(req.Inspected.Body)
	}
	completed := time.Now().UTC()
	if req.Now != nil {
		completed = req.Now()
	}
	uploadCtx, cancelUpload := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelUpload()
	manifest := req.Manifest
	// Completion fields are derived from this invocation, never inherited from
	// a prior result supplied as the manifest template.
	manifest.NativeOutput = nil
	manifest.DiscardedNativeOutput = nil
	manifest.NativeExitCode = nil
	manifest.NativeSignal = ""
	runErr := req.RunErr
	if req.Inspected != nil && req.Inspected.Body != nil {
		// InspectedOutput is an exported value: revalidate its actual bytes and
		// derive their identity instead of trusting mutable caller metadata.
		inspected := reviewer.InspectNativeBytes(req.Manifest.Provider, req.Inspected.Body)
		req.Inspected = &inspected
	}
	if runErr == nil && req.Inspected != nil && req.Inspected.Classification != "" && req.Inspected.Classification != reviewer.Success {
		runErr = Classified(req.Manifest.Provider, req.Inspected.Classification, "output", req.Inspected.Message)
	}
	class := reviewer.Classify(runErr)
	if req.Inspected != nil && req.Inspected.CredentialDetected {
		class = reviewer.CredentialDetected
		runErr = Classified(req.Manifest.Provider, class, "output", req.Inspected.Message)
		manifest.DiscardedNativeOutput = &DiscardedObject{SHA256: req.Inspected.Meta.SHA256, Reason: string(class)}
	} else if req.Inspected != nil && req.Inspected.Classification == reviewer.Success && req.Inspected.Body != nil && runErr == nil {
		manifest.NativeOutput = &RetainedObject{Path: "native-output", SizeBytes: req.Inspected.Meta.Size, SHA256: req.Inspected.Meta.SHA256}
		key, err := artifacts.AttemptKey(req.Manifest.RunID, req.Manifest.Provider, req.Manifest.ProviderAttemptID, "native-output")
		if err != nil {
			class = ClassificationArtifactTransfer
			runErr = Classified(req.Manifest.Provider, class, "s3-upload", "native output could not be uploaded")
			manifest.NativeOutput = nil
		} else if err := req.Store.PutImmutable(uploadCtx, req.Bucket, key, bytes.NewReader(req.Inspected.Body), req.Inspected.Meta.Size, req.Inspected.Meta.SHA256, "text/plain; charset=utf-8"); err != nil {
			class = ClassificationArtifactTransfer
			runErr = Classified(req.Manifest.Provider, class, "s3-upload", "native output could not be uploaded")
			manifest.NativeOutput = nil
		}
	} else if runErr == nil {
		class = reviewer.InvalidOutput
		runErr = Classified(req.Manifest.Provider, class, "output", "native output is missing")
	}
	var classified *reviewer.Error
	if errors.As(runErr, &classified) {
		if class == reviewer.CredentialDetected && classified.DiscardedSHA256 != "" {
			manifest.DiscardedNativeOutput = &DiscardedObject{SHA256: classified.DiscardedSHA256, Reason: string(class)}
		}
		manifest.NativeExitCode = classified.ExitCode
		manifest.NativeSignal = classified.Signal
	}
	manifest.CompletedAt = completed.Format(time.RFC3339)
	manifest.ElapsedMS = elapsedMS(req.Started, completed)
	manifest.Classification = string(class)
	manifest.Failure = reviewer.FailureMessage(runErr)
	manifest.Outcome = outcomeOf(class)
	if manifest.CheckoutIntegrity == "" {
		manifest.CheckoutIntegrity = "unknown"
	}
	return writeProviderManifest(uploadCtx, req, ProviderResult{Err: runErr}, manifest)
}

func writeProviderManifest(ctx context.Context, req ProviderCommit, result ProviderResult, manifest AttemptManifest) ProviderResult {
	raw, err := EncodeAttempt(manifest)
	if err != nil {
		manifest = markAttemptUncommitted(manifest)
		result.Err = Classified(req.Manifest.Provider, ClassificationArtifactTransfer, "manifest", err.Error())
		result.Manifest = manifest
		return result
	}
	key, err := artifacts.AttemptKey(req.Manifest.RunID, req.Manifest.Provider, req.Manifest.ProviderAttemptID, "manifest.json")
	if err != nil {
		manifest = markAttemptUncommitted(manifest)
		result.Err = Classified(req.Manifest.Provider, ClassificationArtifactTransfer, "manifest", "attempt manifest could not be uploaded")
		result.Manifest = manifest
		return result
	}
	size, sum := artifacts.HashBytes(raw)
	if err := req.Store.PutImmutable(ctx, req.Bucket, key, bytes.NewReader(raw), size, sum, "application/json"); err != nil {
		manifest = markAttemptUncommitted(manifest)
		result.Err = Classified(req.Manifest.Provider, ClassificationArtifactTransfer, "manifest", "attempt manifest could not be uploaded")
		result.Manifest = manifest
		return result
	}
	result.Manifest = manifest
	result.ManifestSHA256 = sum
	result.ManifestSize = size
	return result
}

func markAttemptUncommitted(manifest AttemptManifest) AttemptManifest {
	manifest.Outcome = "failed"
	manifest.Classification = string(ClassificationArtifactTransfer)
	manifest.NativeOutput = nil
	manifest.DiscardedNativeOutput = nil
	return manifest
}

func FailedProvider(provider, attemptID string, started, completed time.Time, class reviewer.Classification, message string) ProviderResult {
	return ProviderResult{
		Err: Classified(provider, class, "launch", message),
		Manifest: AttemptManifest{
			SchemaVersion:     attemptManifestSchema,
			Provider:          provider,
			ProviderAttemptID: attemptID,
			Outcome:           "failed",
			Classification:    string(class),
			StartedAt:         started.Format(time.RFC3339),
			CompletedAt:       completed.Format(time.RFC3339),
			ElapsedMS:         elapsedMS(started, completed),
		},
	}
}

func ManifestCommitted(result ProviderResult) bool {
	return result.ManifestSHA256 != "" && result.ManifestSize > 0 && artifacts.ValidID(result.Manifest.ProviderAttemptID)
}
