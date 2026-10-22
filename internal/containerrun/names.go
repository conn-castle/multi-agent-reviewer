package containerrun

import (
	"path/filepath"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// Selection is one confirmed native model/reasoning pair.
type Selection = reviewsettings.Selection

// Defaults contains the default model/reasoning pairs for every known provider,
// including opt-in Muse.
var Defaults = func() map[string]Selection {
	selections := map[string]Selection{}
	for _, r := range reviewsettings.Defaults().ReviewerInstances() {
		selections[r.Provider] = r.Selection
	}
	return selections
}()

// AuthPath is the canonical gitignored product credential directory.
func AuthPath(repoRoot, provider string) string {
	return filepath.Join(repoRoot, ".mar-auth", provider)
}

// ImageName is the local image tag for a provider.
func ImageName(provider string) string {
	return "multi-agent-reviewer-" + provider + ":pr1"
}

// ContainerName is the Docker name for one provider job.
func ContainerName(kind, runID, provider string) string {
	return "mar-" + kind + "-" + runID + "-" + provider
}
