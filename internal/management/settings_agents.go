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
		{"_normalization", "Normalize", effective.NormalizeSelection(), defaults.NormalizeSelection()},
		{"_combination", "Consolidate", effective.ConsolidateSelection(), defaults.ConsolidateSelection()},
	} {
		fields := override.ExplicitAgentSelection(strings.TrimPrefix(stage.id, "_"))

		rows = append(rows, settingsRow{ID: stage.id, Name: stage.name, StageAgent: true, Provider: stage.selected.Agent, DefaultProvider: stage.defaults.Agent, AgentChoices: reviewsettings.Providers, Model: stage.selected.Model, Reasoning: stage.selected.Reasoning, DefaultModel: stage.defaults.Model, DefaultReasoning: stage.defaults.Reasoning, HasDefault: true, Repository: repository, Inherited: fields.Empty()})
	}
	return rows
}

func readAgentSettingsRow(r *http.Request, row *settingsRow, inherited bool, previous reviewsettings.AgentSelection, options map[string]reviewerChoices) {
	if options == nil {
		options = reviewerOptionCatalog
	}
	row.Provider = row.DefaultProvider
	row.Model = row.DefaultModel
	row.Reasoning = row.DefaultReasoning
	if !inherited {
		row.Provider = strings.TrimSpace(submittedChoice(r, row.ID+"_agent"))
		row.Model = submittedChoice(r, row.ID+"_model")
		row.Reasoning = submittedChoice(r, row.ID+"_reasoning")
	}
	if row.Provider == "antigravity" {
		row.Model = antigravityModelID(row.Model)
		if fixed := (reviewsettings.AgentSelection{Agent: row.Provider, Selection: reviewsettings.Selection{Model: row.Model}}).FixedEffort(); fixed != "" && !r.PostForm.Has(row.ID+"_reasoning") {
			row.Reasoning = fixed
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
	if !inherited && r.PostForm.Get(row.ID+"_model") != customChoice && row.Provider != previous.Agent && row.Model == previous.Model && catalogChoice(options[previous.Agent].Models, previous.Model) != customChoice && catalogChoice(options[row.Provider].Models, row.Model) == customChoice {
		row.Error = "Choose a model for the selected agent, or choose Custom model ID explicitly."
		row.InvalidField = "model"
		row.Model = ""
	}
}
