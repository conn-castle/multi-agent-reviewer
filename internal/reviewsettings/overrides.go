package reviewsettings

import "github.com/conn-castle/multi-agent-reviewer/internal/failure"

type SelectionOverride struct {
	Model           *string
	Reasoning       *string
	ReviewIntensity *string
}
type InstanceOverride struct {
	Provider string
	Label    *string
	Enabled  *bool
	SelectionOverride
}

func (o Override) Empty() bool {
	return o.Instances == nil && o.AutomaticFollowups == nil && o.NormalizationFields == nil && o.CombinationFields == nil
}
func (o Override) ReviewersCustomized() bool { return o.Instances != nil }
func (o Override) validateBlocks() error {
	for _, s := range []*AgentSelectionOverride{o.NormalizationFields, o.CombinationFields} {
		if s == nil {
			continue
		}
		if s.Agent == nil || s.Model == nil || s.Reasoning == nil {
			return failure.New("a customized stage requires agent, model and reasoning")
		}
		if err := (AgentSelection{Agent: *s.Agent, Selection: Selection{Model: *s.Model, Reasoning: *s.Reasoning}}).Validate(); err != nil {
			return err
		}
	}
	return nil
}
func (o Override) ExplicitFields(id string) InstanceOverride {
	for _, item := range o.Instances {
		if item.ID == id {
			intensity := item.EffectiveReviewIntensity()
			return InstanceOverride{Provider: item.Provider, Label: &item.Label, Enabled: &item.Enabled, SelectionOverride: SelectionOverride{Model: &item.Model, Reasoning: &item.Reasoning, ReviewIntensity: &intensity}}
		}
	}
	return InstanceOverride{}
}
