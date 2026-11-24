package reviewpr

import (
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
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
	ConsolidationManifest = manifests.ConsolidationAttempt
	ConsolidationInput    = manifests.ConsolidationInput
	LinkedObject          = manifests.LinkedObject
	VersionedObject       = manifests.VersionedObject
)

const consolidationManifestSchema = manifests.ConsolidationAttemptSchema

// ConsolidationAttempt is the run-scoped terminal consolidation result.
type ConsolidationAttempt struct {
	AttemptID      string
	Manifest       ConsolidationManifest
	ManifestSHA256 string
	ManifestSize   int64
	Review         *findings.Review
	Warnings       []manifests.FidelityWarningRecord
	Skipped        bool
	Err            error
}
