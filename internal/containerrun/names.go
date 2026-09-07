package containerrun

import (
	"os"
	"path/filepath"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// Selection is one confirmed native model/reasoning pair.
type Selection struct {
	Model     string
	Reasoning string
}

// Defaults are the four confirmed local selections.
var Defaults = map[string]Selection{
	reviewer.Codex:       {Model: "gpt-5.6-luna", Reasoning: "low"},
	reviewer.Claude:      {Model: "sonnet", Reasoning: "low"},
	reviewer.Antigravity: {Model: "gemini-3.8-flash-low", Reasoning: "low"},
	reviewer.Grok:        {Model: "grok-4.6", Reasoning: "low"},
}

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
