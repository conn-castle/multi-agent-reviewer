package prepare

import (
	"context"

	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewrecord"
)

// DescriptionCapture is installed only on live Lambda invocations. It keeps
// the screened observation until the snapshot and preparation result commit.
type DescriptionCapture struct {
	observed  *reviewrecord.Description
	Committed *reviewrecord.Description
}

type descriptionCaptureKey struct{}

func WithDescriptionCapture(ctx context.Context, capture *DescriptionCapture) context.Context {
	return context.WithValue(ctx, descriptionCaptureKey{}, capture)
}

func observePullDescription(ctx context.Context, pull map[string]any) {
	if capture, ok := ctx.Value(descriptionCaptureKey{}).(*DescriptionCapture); ok {
		capture.observed = reviewrecord.ProjectDescription(pull)
	}
}

// CaptureDescription binds the observation to the now committed manifest.
func CaptureDescription(ctx context.Context, prepared Result) {
	if capture, ok := ctx.Value(descriptionCaptureKey{}).(*DescriptionCapture); ok && capture.observed != nil {
		d := capture.observed
		d.ObservedAt = prepared.PreparedAt.UTC()
		d.RunManifest = manifests.ObjectIdentity{
			Path: "run-manifest.json", SizeBytes: prepared.ManifestSize, SHA256: prepared.ManifestSHA256,
		}
		capture.Committed = d
	}
}
