package containerrun

import (
	"os"
	"path/filepath"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// Selection is one confirmed native model/reasoning pair.
type Selection = reviewsettings.Selection

// Defaults contains the default model/reasoning pairs for every known provider,
// including opt-in Muse.
var Defaults = func() map[string]Selection {
	selections := map[string]Selection{}
	for p, r := range reviewsettings.Defaults().Reviewers {
		selections[p] = r.Selection
	}
	return selections
}()

// AuthDir is the gitignored host auth directory for a provider.
func AuthDir(provider string) string {
	switch provider {
	case reviewer.Codex:
		return ".codex"
	case reviewer.Claude:
		return ".claude-config"
	case reviewer.Antigravity:
		return ".agy"
	case reviewer.Grok:
		return ".grok-config"
	case reviewer.Muse:
		return ".muse-config"
	default:
		return ""
	}
}

// AuthPath prefers the canonical product store once it exists. The legacy
// workspace directory is only an initial import source, never a refresh sink.
func AuthPath(repoRoot, provider string) string {
	shared := filepath.Join(repoRoot, ".mar-auth", provider)
	if _, err := os.Lstat(shared); !os.IsNotExist(err) {
		return shared
	}
	return filepath.Join(repoRoot, AuthDir(provider))
}

// ImageName is the local image tag for a provider.
func ImageName(provider string) string {
	return "multi-agent-reviewer-" + provider + ":pr1"
}

// ContainerName is the Docker name for one provider job.
func ContainerName(kind, runID, provider string) string {
	return "mar-" + kind + "-" + runID + "-" + provider
}
