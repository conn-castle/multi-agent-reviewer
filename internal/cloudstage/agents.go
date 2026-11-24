package cloudstage

import (
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// StageAgents are scheduling hints for compact immutable-input envelopes.
// Models and efforts remain in the canonical snapshot; each stage verifies
// its chosen agent against that snapshot before starting the native runtime.
type StageAgents struct {
	Normalize   string `json:"normalization"`
	Consolidate string `json:"combination"`
}

func (a StageAgents) Validate() error {
	if !reviewsettings.Known(a.Normalize) || !reviewsettings.Known(a.Consolidate) {
		return failure.New("stage routing agents must be supported native providers")
	}
	return nil
}

func StageAgentsFor(settings *reviewsettings.Snapshot) *StageAgents {
	if settings == nil {
		return &StageAgents{Normalize: reviewer.Codex, Consolidate: reviewer.Codex}
	}
	return &StageAgents{Normalize: settings.Settings.NormalizeSelection().Agent, Consolidate: settings.Settings.ConsolidateSelection().Agent}
}
