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

func (s Settings) NormalizationSelection() AgentSelection {
	if s.Normalization == nil {
		return AgentSelection{}
	}
	return *s.Normalization
}
func (s Settings) CombinationSelection() AgentSelection {
	if s.Combination == nil {
		return AgentSelection{}
	}
	return *s.Combination
}

func (s Settings) validateAgentSelections() error {
	for name, selection := range map[string]*AgentSelection{"normalization": s.Normalization, "combination": s.Combination} {
		if selection == nil {
			return failure.New(name + " selection is required")
		}
		if err := selection.Validate(); err != nil {
			return failure.Wrap(name+": "+err.Error(), err)
		}
	}
	return nil
}

func (o AgentSelectionOverride) Empty() bool {
	return o.Agent == nil && o.Model == nil && o.Reasoning == nil
}

func (o AgentSelectionOverride) apply(s *AgentSelection) {
	*s = AgentSelection{Agent: *o.Agent, Selection: Selection{Model: *o.Model, Reasoning: *o.Reasoning}}
}

func (o Override) ExplicitAgentSelection(operation string) AgentSelectionOverride {
	if operation == "normalization" && o.NormalizationFields != nil {
		return *o.NormalizationFields
	}
	if operation == "combination" && o.CombinationFields != nil {
		return *o.CombinationFields
	}
	return AgentSelectionOverride{}
}

func (o Override) applyAgentSelections(s *Settings, defaults Settings) error {
	normalization, combination := defaults.NormalizationSelection(), defaults.CombinationSelection()
	if o.NormalizationFields != nil {
		o.NormalizationFields.apply(&normalization)
	}
	if o.CombinationFields != nil {
		o.CombinationFields.apply(&combination)
	}
	s.Normalization, s.Combination = &normalization, &combination
	return s.validateAgentSelections()
}
