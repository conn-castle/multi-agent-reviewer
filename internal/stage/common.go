// Package stage holds the shared provider and aggregate normalization attempt
// contracts used by both the local review-pr driver and container stage hosts.
package stage

import (
	"context"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

const attemptManifestSchema = manifests.ProviderAttemptSchema
const normalizationManifestSchema = manifests.NormalizationAttemptSchema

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

// commitContext bounds a commit's uploads. It outlives ctx's cancellation,
// so a result is still recorded after the stage deadline, but keeps ctx's
// values: service_failure and retry records carry the caller's correlation
// (see internal/logctx) and honor its expected-failure hint.
func commitContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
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

func Classified(provider string, class reviewer.Classification, phase, message string) error {
	return &reviewer.Error{Provider: provider, Classification: class, Phase: phase, Message: message}
}

func zero(buf []byte) {
	for i := range buf {
		buf[i] = 0
	}
}

func ContentType(path string) string {
	switch {
	case path == "run-manifest.json" || len(path) >= 5 && path[len(path)-5:] == ".json":
		return "application/json"
	case len(path) >= 3 && path[len(path)-3:] == ".md":
		return "text/markdown; charset=utf-8"
	case path == "diff.patch" || (len(path) >= 6 && path[len(path)-6:] == ".patch"):
		return "text/plain; charset=utf-8"
	case len(path) >= 3 && path[len(path)-3:] == ".gz":
		return "application/gzip"
	default:
		return "application/octet-stream"
	}
}
