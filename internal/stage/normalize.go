package stage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
)

// ErrMissing marks a required run artifact that does not exist: S3 answered
// not-found, or a denied read was resolved as absent by the exact-key probe.
// A denied or failed probe is never missing.
var ErrMissing = errors.New("required run artifact is missing")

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

// NormalizationResult is the committed grouping identity or an uncommitted
// failure. Warnings are advisory; their reasons stay in protected artifacts.
type NormalizationResult struct {
	AttemptID      string
	Manifest       NormalizationManifest
	ManifestSHA256 string
	ManifestSize   int64
	Review         *normalize.Review
	Warnings       []manifests.FidelityWarningRecord
	Skipped        bool
	Err            error
}

func EncodeNormalization(manifest NormalizationManifest) ([]byte, error) {
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("normalization attempt manifest could not be encoded")
	}
	if _, err := manifests.DecodeNormalizationAttempt(raw); err != nil {
		return nil, fmt.Errorf("normalization attempt manifest is invalid: %w", err)
	}
	return append(raw, '\n'), nil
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
			absent, probeErr := artifacts.Absent(ctx, store, bucket, key, err)
			if probeErr != nil {
				return nil, fmt.Errorf("provider completion manifest could not be loaded: %w", errors.Join(err, probeErr))
			}
			if absent {
				return nil, failure.Wrap("provider completion manifest is missing", errors.Join(ErrMissing, err))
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
			if errors.Is(err, ErrMissing) {
				return nil, failure.Wrap("native source is missing", err)
			}
			if err != nil {
				return nil, failure.Wrap("native source could not be verified", err)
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
		absent, probeErr := artifacts.Absent(ctx, store, bucket, key, err)
		if probeErr != nil {
			return nil, failure.Wrap(obj.Path+" could not be verified", errors.Join(err, probeErr))
		}
		if absent {
			return nil, failure.Wrap(obj.Path+" is missing", errors.Join(ErrMissing, err))
		}
		return nil, err
	}
	return buf.Bytes(), nil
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
