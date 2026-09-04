package reviewpr

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

const attemptManifestSchema = manifests.ProviderAttemptSchema

// ClassificationArtifactTransfer is a handoff failure, distinct from model failure.
const ClassificationArtifactTransfer reviewer.Classification = manifests.ClassificationArtifactTransfer

type (
	AttemptManifest       = manifests.ProviderAttempt
	InputIdentity         = manifests.InputIdentity
	RetainedObject        = manifests.RetainedObject
	DiscardedObject       = manifests.DiscardedObject
	NormalizationManifest = manifests.NormalizationAttempt
	NormalizationInput    = manifests.NormalizationInput
	LinkedObject          = manifests.LinkedObject
	VersionedObject       = manifests.VersionedObject
)

const normalizationManifestSchema = manifests.NormalizationAttemptSchema

// NormalizationAttempt is one provider branch's terminal normalization result.
type NormalizationAttempt struct {
	AttemptID      string
	Manifest       NormalizationManifest
	ManifestSHA256 string
	ManifestSize   int64
	Review         *normalize.Review
	Err            error
}

// NormalizationWork is the explicit immutable identity for one normalization
// attempt. Execution consumes only this request, not live provider state.
type NormalizationWork struct {
	RunID                  string
	RunDir                 string
	Bucket                 string
	RepoRoot               string
	Provider               string
	ProviderAttemptID      string
	NormalizationAttemptID string
	Model                  string
	Reasoning              string
	Input                  NormalizationInput
	SchemaBytes            []byte
}

func encodeAttempt(manifest AttemptManifest) ([]byte, error) {
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("provider attempt manifest could not be encoded")
	}
	return append(raw, '\n'), nil
}

func encodeNormalization(manifest NormalizationManifest) ([]byte, error) {
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("normalization attempt manifest could not be encoded")
	}
	return append(raw, '\n'), nil
}

func outcomeOf(class reviewer.Classification) string {
	if class == reviewer.Success {
		return "success"
	}
	return "failed"
}

func elapsedMS(started, completed time.Time) int64 {
	ms := completed.Sub(started).Milliseconds()
	if ms < 0 {
		return 0
	}
	return ms
}
