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
	Normalization string `json:"normalization"`
	Combination   string `json:"combination"`
}

func (a StageAgents) Validate() error {
	if !reviewsettings.Known(a.Normalization) || !reviewsettings.Known(a.Combination) {
		return failure.New("stage routing agents must be supported native providers")
	}
	return nil
}

func StageAgentsFor(settings *reviewsettings.Snapshot) *StageAgents {
	if settings == nil {
		return &StageAgents{Normalization: reviewer.Codex, Combination: reviewer.Codex}
	}
	return &StageAgents{Normalization: settings.Settings.NormalizationSelection().Agent, Combination: settings.Settings.CombinationSelection().Agent}
}
