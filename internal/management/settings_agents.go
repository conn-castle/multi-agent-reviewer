package management

import (
	"net/http"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func agentSettingsRows(effective, defaults reviewsettings.Settings, override reviewsettings.Override, repository bool) []settingsRow {
	rows := []settingsRow{}
	for _, stage := range []struct {
		id, name           string
		selected, defaults reviewsettings.AgentSelection
	}{
		{"_normalization", "Normalization", effective.NormalizationSelection(), defaults.NormalizationSelection()},
		{"_combination", "Combination", effective.CombinationSelection(), defaults.CombinationSelection()},
	} {
		fields := override.ExplicitAgentSelection(strings.TrimPrefix(stage.id, "_"))

		rows = append(rows, settingsRow{ID: stage.id, Name: stage.name, Synthesis: true, Provider: stage.selected.Agent, DefaultProvider: stage.defaults.Agent, AgentChoices: reviewsettings.Providers, Model: stage.selected.Model, Reasoning: stage.selected.Reasoning, DefaultModel: stage.defaults.Model, DefaultReasoning: stage.defaults.Reasoning, HasDefault: true, Repository: repository, Inherited: fields.Empty() && override.ExplicitSynthesis().Empty(), Fields: map[string]bool{"agent": fields.Agent == nil, "model": fields.Model == nil, "reasoning": fields.Reasoning == nil}})
	}
	return rows
}

func readAgentSettingsRow(r *http.Request, row *settingsRow, repository bool, previous reviewsettings.AgentSelection, options map[string]reviewerChoices) reviewsettings.AgentSelectionOverride {
	if options == nil {
		options = reviewerOptionCatalog
	}
	fields := reviewsettings.AgentSelectionOverride{}
	read := func(field string) *string {
		key := row.ID + "_" + field
		inherited := repository && (r.PostForm.Get(key+"_inherit") == "on" || r.PostForm.Get("reset_field") == key)
		row.Fields[field] = inherited
		if inherited {
			return nil
		}
		value := submittedChoice(r, key)
		return &value
	}
	fields.Agent = read("agent")
	row.Provider = row.DefaultProvider
	if fields.Agent != nil {
		row.Provider = strings.TrimSpace(*fields.Agent)
	}
	fields.Model = read("model")
	row.Model = row.DefaultModel
	if fields.Model != nil {
		row.Model = *fields.Model
	}
	fields.Reasoning = read("reasoning")
	row.Reasoning = row.DefaultReasoning
	if fields.Reasoning != nil {
		row.Reasoning = *fields.Reasoning
	}
	if row.Provider == "antigravity" {
		row.Model = antigravityModelID(row.Model)
		if fields.Model != nil {
			fields.Model = &row.Model
		}
		if fixed := (reviewsettings.AgentSelection{Agent: row.Provider, Selection: reviewsettings.Selection{Model: row.Model}}).FixedEffort(); fixed != "" && !r.PostForm.Has(row.ID+"_reasoning") {
			row.Reasoning = fixed
			fields.Reasoning = nil
		}
	}
	selection := reviewsettings.AgentSelection{Agent: row.Provider, Selection: reviewsettings.Selection{Model: row.Model, Reasoning: row.Reasoning}}
	if err := selection.Validate(); err != nil {
		row.Error = err.Error()
		row.InvalidField = "agent"
		if fieldErr, ok := err.(*reviewsettings.SelectionError); ok {
			row.InvalidField = fieldErr.Field
		}
	}
	// Without JavaScript the displayed old model can be submitted unchanged
	// after choosing a different agent. Require a new choice only for that
	// catalog transition; explicit Custom IDs and existing tuples stay valid.
	if fields.Model != nil && r.PostForm.Get(row.ID+"_model") != customChoice && row.Provider != previous.Agent && row.Model == previous.Model && catalogChoice(options[previous.Agent].Models, previous.Model) != customChoice && catalogChoice(options[row.Provider].Models, row.Model) == customChoice {
		row.Error = "Choose a model for the selected agent, or choose Custom model ID explicitly."
		row.InvalidField = "model"
		row.Model = ""
		*fields.Model = ""
	}
	return fields
}
