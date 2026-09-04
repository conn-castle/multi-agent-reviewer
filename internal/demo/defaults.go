package demo

import "github.com/conn-castle/multi-agent-reviewer/internal/reviewer"

// DefaultSelection is one confirmed native model/reasoning pair.
type DefaultSelection struct {
	Model     string
	Reasoning string
}

// Defaults are the four confirmed demo selections. They are recorded in every
// run manifest.
var Defaults = map[string]DefaultSelection{
	reviewer.Codex:       {Model: "gpt-5.6-luna", Reasoning: "low"},
	reviewer.Claude:      {Model: "sonnet", Reasoning: "low"},
	reviewer.Antigravity: {Model: "gemini-3.8-flash-low", Reasoning: "low"},
	reviewer.Grok:        {Model: "grok-4.6", Reasoning: "low"},
}

func hostAuthDir(provider string) string {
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

func imageName(provider string) string {
	return "multi-agent-reviewer-" + provider + ":pr1"
}

func containerName(runID, provider string) string {
	return "mar-native-" + runID + "-" + provider
}
