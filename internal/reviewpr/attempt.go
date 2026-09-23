package reviewpr

import (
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

// NormalizationAttempt is the run-scoped terminal normalization result.
type NormalizationAttempt struct {
	AttemptID      string
	Manifest       NormalizationManifest
	ManifestSHA256 string
	ManifestSize   int64
	Review         *normalize.Review
	Warnings       []manifests.FidelityWarningRecord
	Skipped        bool
	Err            error
}
