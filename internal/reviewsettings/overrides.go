package reviewsettings

import "github.com/conn-castle/multi-agent-reviewer/internal/failure"

func (o Override) Empty() bool {
	return o.Instances == nil && o.AutomaticFollowups == nil && o.NormalizeFields == nil && o.ConsolidateFields == nil
}
func (o Override) ReviewersCustomized() bool { return o.Instances != nil }
func (o Override) validateBlocks() error {
	for _, s := range []*AgentSelectionOverride{o.NormalizeFields, o.ConsolidateFields} {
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
