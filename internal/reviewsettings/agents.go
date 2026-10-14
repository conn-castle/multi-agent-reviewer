package reviewsettings

import (
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

// AgentSelection configures a MAR-controlled stage, independently of reviewers.
// Native /review intensity does not apply to extraction or combination.
type AgentSelection struct {
	Agent string `json:"agent"`
	Selection
}

type AgentSelectionOverride struct {
	Agent     *string `json:"agent,omitempty"`
	Model     *string `json:"model,omitempty"`
	Reasoning *string `json:"reasoning,omitempty"`
}

func (s AgentSelection) Validate() error {
	if !Known(s.Agent) {
		return failure.New("stage agent must be a supported native provider")
	}
	if s.ReviewIntensity != "" {
		return failure.New("normalization and combination do not use native review intensity")
	}
	if err := s.Selection.ValidateForProvider(s.Agent); err != nil {
		return err
	}
	if s.Agent == "antigravity" {
		fixed := s.FixedEffort()
		if fixed == "" {
			return &SelectionError{Field: "model", Message: "Antigravity normalization and combination require a model variant ending in -low, -medium, or -high"}
		}
		if s.Reasoning != fixed {
			return &SelectionError{Field: "reasoning", Message: "Antigravity stage reasoning must match the tier in its model variant"}
		}
	}
	return nil
}

// FixedEffort follows Agent Layer's Antigravity dispatch contract: the model
// slug selects its tier; dispatch does not pass a separate native effort flag.
// Raw reviewer settings retain their independent native --effort support.
func (s AgentSelection) FixedEffort() string {
	if s.Agent == "antigravity" {
		for _, level := range []string{"low", "medium", "high"} {
			if strings.HasSuffix(s.Model, "-"+level) {
				return level
			}
		}
	}
	return ""
}

func legacyAgentSelection(s Selection) AgentSelection {
	return AgentSelection{Agent: "codex", Selection: s}
}

func (s Settings) NormalizationSelection() AgentSelection {
	if s.Normalization != nil {
		return *s.Normalization
	}
	return legacyAgentSelection(s.Synthesis)
}

func (s Settings) CombinationSelection() AgentSelection {
	if s.Combination != nil {
		return *s.Combination
	}
	return legacyAgentSelection(s.Synthesis)
}

func (s Settings) validateAgentSelections() error {
	for name, selection := range map[string]*AgentSelection{"normalization": s.Normalization, "combination": s.Combination} {
		if selection != nil {
			if err := selection.Validate(); err != nil {
				return failure.Wrap(name+": "+err.Error(), err)
			}
		}
	}
	return nil
}

func (o AgentSelectionOverride) Empty() bool {
	return o.Agent == nil && o.Model == nil && o.Reasoning == nil
}

func (o *AgentSelectionOverride) partial() bool {
	return o != nil && !o.Empty() && (o.Agent == nil || o.Model == nil || o.Reasoning == nil)
}

func (o AgentSelectionOverride) validate() error {
	if o.Agent != nil && !Known(*o.Agent) {
		return failure.New("stage override names an unknown agent")
	}
	return (SelectionOverride{Model: o.Model, Reasoning: o.Reasoning}).validate("codex")
}

func (o AgentSelectionOverride) apply(s *AgentSelection) {
	if o.Agent != nil {
		s.Agent = *o.Agent
	}
	(SelectionOverride{Model: o.Model, Reasoning: o.Reasoning}).apply(&s.Selection)
	if s.Agent == "antigravity" {
		if fixed := s.FixedEffort(); fixed != "" && o.Reasoning == nil {
			s.Reasoning = fixed
		}
	}
}

// ExplicitAgentSelection preserves historical shared overrides as explicit
// Codex selections when editing them in the separate stage controls.
func (o Override) ExplicitAgentSelection(operation string) AgentSelectionOverride {
	var fields *AgentSelectionOverride
	if operation == "normalization" {
		fields = o.NormalizationFields
	} else if operation == "combination" {
		fields = o.CombinationFields
	}
	if fields != nil {
		return *fields
	}
	legacy := o.ExplicitSynthesis()
	if !legacy.Empty() {
		agent := "codex"
		return AgentSelectionOverride{Agent: &agent, Model: legacy.Model, Reasoning: legacy.Reasoning}
	}
	return AgentSelectionOverride{}
}

func (o Override) applyAgentSelections(s *Settings, defaults Settings) error {
	normalization, combination := defaults.NormalizationSelection(), defaults.CombinationSelection()
	// A stored shared override belonged to Codex. Preserve that existing intent
	// even if the installation later selects a different stage agent.
	if !o.ExplicitSynthesis().Empty() {
		normalization = legacyAgentSelection(s.Synthesis)
		combination = normalization
	}
	if o.NormalizationFields != nil {
		o.NormalizationFields.apply(&normalization)
	}
	if o.CombinationFields != nil {
		o.CombinationFields.apply(&combination)
	}
	s.Normalization, s.Combination = &normalization, &combination
	return s.validateAgentSelections()
}
