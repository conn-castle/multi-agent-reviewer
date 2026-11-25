package stage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
)

// ErrMissing marks a required run artifact that does not exist: S3 answered
// not-found, or a denied read was resolved as absent by the exact-key probe.
// A denied or failed probe is never missing.
var ErrMissing = errors.New("required run artifact is missing")
var ErrInvalidProviderCommit = errors.New("invalid review completion")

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

// ConsolidateResult is the committed consolidation identity or an uncommitted
// failure. Warnings are advisory; their reasons stay in protected artifacts.
type ConsolidateResult struct {
	AttemptID      string
	Manifest       ConsolidationManifest
	ManifestSHA256 string
	ManifestSize   int64
	Review         *findings.Review
	Warnings       []manifests.FidelityWarningRecord
	Skipped        bool
	Err            error
}

func EncodeConsolidation(manifest ConsolidationManifest) ([]byte, error) {
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("consolidation attempt manifest could not be encoded")
	}
	if _, err := manifests.DecodeConsolidationAttempt(raw); err != nil {
		return nil, fmt.Errorf("consolidation attempt manifest is invalid: %w", err)
	}
	return append(raw, '\n'), nil
}

func LoadProviderAttempts(ctx context.Context, store artifacts.Store, bucket, runID string, selected []ProviderAttemptIdentity) ([]LoadedProviderAttempt, error) {
	if len(selected) < 1 {
		return nil, fmt.Errorf("provider completion manifest is missing")
	}
	out := make([]LoadedProviderAttempt, 0, len(selected))
	for _, item := range selected {
		loaded, err := LoadProviderAttempt(ctx, store, bucket, runID, item)
		if err != nil {
			return nil, err
		}
		manifest := loaded.Manifest
		if manifest.Outcome == "success" && manifest.NativeOutput != nil && loaded.NativeBody == nil {
			nativeIdent := LinkedObject{
				Path:      manifests.ProviderOutputPath(item.Provider, item.AttemptID),
				SizeBytes: manifest.NativeOutput.SizeBytes,
				SHA256:    manifest.NativeOutput.SHA256,
			}
			body, err := getVerifiedRunBytes(ctx, store, bucket, runID, nativeIdent, findings.NativeBodyLimitBytes)
			if errors.Is(err, ErrMissing) {
				return nil, failure.Wrap("native source is missing", err)
			}
			if err != nil {
				return nil, failure.Wrap("native source could not be verified", err)
			}
			loaded.NativeBody = body
		}
		if err := VerifyProviderLaunch(ctx, store, bucket, runID, manifest); err != nil {
			return nil, err
		}
		out = append(out, loaded)
	}
	return out, nil
}

// VerifyProviderLaunch verifies orchestration evidence attached to a committed attempt.
func VerifyProviderLaunch(ctx context.Context, store artifacts.Store, bucket, runID string, manifest AttemptManifest) error {
	if manifest.RecordedBy != "orchestration" {
		return nil
	}
	if manifest.LaunchEvidence == nil {
		return fmt.Errorf("provider launch evidence identity is missing")
	}
	body, err := getVerifiedRunBytes(ctx, store, bucket, runID, *manifest.LaunchEvidence, artifacts.MaxManifestBytes)
	if err != nil {
		return fmt.Errorf("provider launch evidence could not be verified: %w", err)
	}
	return manifests.VerifyProviderLaunchEvidence(body, manifest)
}

// LoadProviderAttempt selects the layout by committed object existence and
// verifies the selected result, including inline native bytes and capture.
func LoadProviderAttempt(ctx context.Context, store artifacts.Store, bucket, runID string, item ProviderAttemptIdentity) (LoadedProviderAttempt, error) {
	return loadProviderCommit(ctx, store, bucket, runID, item, false)
}

// LoadProviderManifest reads the committed manifest without decoding large members.
func LoadProviderManifest(ctx context.Context, store artifacts.Store, bucket, runID string, item ProviderAttemptIdentity) (LoadedProviderAttempt, error) {
	return loadProviderCommit(ctx, store, bucket, runID, item, true)
}

func loadProviderCommit(ctx context.Context, store artifacts.Store, bucket, runID string, item ProviderAttemptIdentity, manifestOnly bool) (LoadedProviderAttempt, error) {
	var loaded LoadedProviderAttempt
	reviewer := manifests.ReviewerKey(item.Provider, item.ReviewerID)
	if !artifacts.ValidID(item.AttemptID) || !manifests.ValidReviewerKey(item.Provider, item.ReviewerID) {
		return loaded, fmt.Errorf("provider attempt identity is invalid")
	}
	if store == nil {
		return loaded, fmt.Errorf("provider artifact store is unavailable")
	}
	oldPath := manifests.ProviderAttemptPath(item.Provider, item.AttemptID)
	newPath := manifests.ReviewResultPath(item.Provider, reviewer, item.AttemptID)
	old, oldErr := readProviderCommit(ctx, store, bucket, runID, oldPath, artifacts.MaxManifestBytes)
	if oldErr != nil && !errors.Is(oldErr, ErrMissing) {
		return loaded, providerCommitReadError(oldErr)
	}
	newErr := withProviderCommit(ctx, store, bucket, runID, newPath, func(key string) error {
		var err error
		if manifestOnly {
			loaded.Manifest, loaded.ManifestSize, loaded.ManifestSHA256, err = manifests.ReadReviewManifest(ctx, store, bucket, key)
		} else {
			var result manifests.ReviewResult
			result, loaded.ManifestSize, loaded.ManifestSHA256, err = manifests.ReadReviewResult(ctx, store, bucket, key)
			loaded.Manifest, loaded.NativeBody = result.Manifest, result.NativeOutput
		}
		return err
	})
	if newErr != nil && !errors.Is(newErr, ErrMissing) {
		return LoadedProviderAttempt{}, providerCommitReadError(newErr)
	}
	loaded.ManifestPath = newPath
	if old != nil && newErr == nil {
		return LoadedProviderAttempt{}, bothProviderLayouts(reviewer, item.AttemptID)
	}
	if newErr == nil {
		return validateProviderCommit(runID, item, loaded)
	}
	if old == nil {
		return LoadedProviderAttempt{}, failure.Wrap("provider completion manifest is missing", errors.Join(oldErr, newErr))
	}
	manifest, err := manifests.DecodeProviderAttempt(old)
	if err != nil {
		return LoadedProviderAttempt{}, fmt.Errorf("%w: provider completion manifest is corrupt: %w", ErrInvalidProviderCommit, err)
	}
	loaded.Manifest, loaded.ManifestPath = manifest, oldPath
	loaded.ManifestSize, loaded.ManifestSHA256 = artifacts.HashBytes(old)
	return validateProviderCommit(runID, item, loaded)
}

func providerCommitReadError(err error) error {
	if errors.Is(err, manifests.ErrReviewManifest) || errors.Is(err, manifests.ErrReviewResult) || errors.Is(err, artifacts.ErrSizeLimit) {
		return fmt.Errorf("%w: %w", ErrInvalidProviderCommit, err)
	}
	return failure.Wrap("provider completion manifest could not be loaded", err)
}

func bothProviderLayouts(reviewer, attemptID string) error {
	return fmt.Errorf("%w: both review result layouts exist for %s/%s", ErrInvalidProviderCommit, reviewer, attemptID)
}

func validateProviderCommit(runID string, item ProviderAttemptIdentity, loaded LoadedProviderAttempt) (LoadedProviderAttempt, error) {
	m := loaded.Manifest
	if m.RunID != runID || m.Provider != item.Provider || m.ProviderAttemptID != item.AttemptID || m.ReviewerKey() != manifests.ReviewerKey(item.Provider, item.ReviewerID) {
		return LoadedProviderAttempt{}, fmt.Errorf("%w: provider attempt does not match the selected identity", ErrInvalidProviderCommit)
	}
	loaded.Provider, loaded.AttemptID = item.Provider, item.AttemptID
	return loaded, nil
}

func readProviderCommit(ctx context.Context, store artifacts.Store, bucket, runID, path string, limit int64) ([]byte, error) {
	var buf bytes.Buffer
	err := withProviderCommit(ctx, store, bucket, runID, path, func(key string) error {
		_, _, err := store.GetExact(ctx, bucket, key, &buf, limit)
		return err
	})
	if err != nil {
		return nil, err
	}
	body := buf.Bytes()
	if body == nil {
		body = []byte{}
	}
	return body, nil
}

func withProviderCommit(ctx context.Context, store artifacts.Store, bucket, runID, path string, read func(string) error) error {
	key, err := artifacts.RunKey(runID, path)
	if err != nil {
		return err
	}
	found, probed, err := artifacts.ProbeExists(ctx, store, bucket, key)
	if err != nil {
		return fmt.Errorf("check %s: %w", path, err)
	}
	if probed && !found {
		return ErrMissing
	}
	if err := read(key); err != nil {
		if !probed && artifacts.IsNotFound(err) {
			return errors.Join(ErrMissing, err)
		}
		return fmt.Errorf("read %s: %w", path, err)
	}
	return nil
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

func ManifestCommittedConsolidation(result ConsolidateResult) bool {
	return result.ManifestSHA256 != "" && result.ManifestSize > 0 && artifacts.ValidID(result.AttemptID)
}
