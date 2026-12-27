package reviewstatus

import (
	"slices"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
)

func validateSuccessfulReviewer(run prepare.Manifest, runRaw []byte, m manifests.ProviderAttempt) error {
	if !slices.Contains(run.ReviewerIDs(), m.ReviewerKey()) {
		return failure.New("the reviewer was not selected for this run")
	}
	if run.Settings != nil {
		selected, ok := run.Settings.Settings.FindInstance(m.ReviewerKey())
		if !ok || selected.Provider != m.Provider {
			return failure.New("the reviewer's settings differ from the settings saved for this run")
		}
	} else if m.ReviewerKey() != m.Provider {
		return failure.New("this run has no saved settings for the reviewer")
	}
	size, sum := artifacts.HashBytes(runRaw)
	if m.Input.RunManifestPath != "run-manifest.json" || m.Input.RunManifestSizeBytes != size || m.Input.RunManifestSHA256 != sum {
		return failure.New("the reviewer did not review the code saved for this run")
	}
	return nil
}
