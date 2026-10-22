package management

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// A customized block is complete. Inherited controls use saved installation
// defaults, regardless of any disabled fields submitted by the browser.
func parseBlockSettings(r *http.Request, doc reviewsettings.Document, v *settingsView) reviewsettings.Override {
	repository := v.Repository.ID > 0
	o := reviewsettings.Override{Name: v.Repository.Name}
	reset := r.PostForm.Get("reset_field")
	allowed := map[string]bool{"reviewers_inherit": true, "followups_inherit": true, "_normalization_inherit": true, "_combination_inherit": true}
	for key, values := range r.PostForm {
		if strings.HasSuffix(key, "_inherit") && !allowed[key] {
			v.Error = "Choose inheritance for a complete settings block."
		}
		if (strings.HasSuffix(key, "_inherit") || strings.HasSuffix(key, "_enabled")) && (len(values) != 1 || values[0] != "on") {
			v.Error = "Settings form contains an invalid checkbox value."
		}
	}
	if reset != "" && reset != "followups" && reset != "_normalization" && reset != "_combination" {
		v.Error = "Invalid settings block reset."
	}
	originals := map[string]string{}
	previous := map[string]reviewsettings.AgentSelection{}
	for _, row := range v.Rows {
		originals[row.ID] = row.Provider
		if row.Synthesis {
			previous[row.ID] = reviewsettings.AgentSelection{Agent: row.Provider, Selection: reviewsettings.Selection{Model: row.Model, Reasoning: row.Reasoning}}
		}
	}
	v.Rows = nil
	v.ReviewersInherited = repository && (r.PostForm.Get("reviewers_inherit") == "on" || r.PostForm.Get("reset_list") == "on")
	instances := []reviewsettings.Instance{}
	if v.ReviewersInherited {
		instances = doc.Defaults.ReviewerInstances()
	} else {
		seen := map[string]bool{}
		for _, id := range r.PostForm["reviewer_order"] {
			if !reviewsettings.ValidInstanceID(id) || seen[id] {
				v.Error = "Reviewer IDs must be valid and unique."
			}
			seen[id] = true
			provider := r.PostForm.Get(id + "_provider")
			row := settingsRow{ID: id, Provider: provider, Name: providerNames[provider], Label: strings.TrimSpace(r.PostForm.Get(id + "_label")), Enabled: r.PostForm.Get(id+"_enabled") == "on", Model: submittedChoice(r, id+"_model"), Reasoning: submittedChoice(r, id+"_reasoning"), Repository: repository, Fields: map[string]bool{}}
			if !reviewsettings.Known(provider) || (originals[id] != "" && originals[id] != provider) {
				row.Error = "Reviewer provider does not match its saved identity or is unknown."
			}
			if provider == "antigravity" {
				row.Model = antigravityModelID(row.Model)
				if fixed := reviewsettings.AntigravityModelEffort(row.Model); fixed != "" && !r.PostForm.Has(id+"_reasoning") {
					row.Reasoning = fixed
				}
			}
			selection := reviewsettings.Selection{Model: row.Model, Reasoning: row.Reasoning}
			if provider == "claude" {
				row.ReviewIntensity = strings.TrimSpace(r.PostForm.Get(id + "_review_intensity"))
				selection.ReviewIntensity = row.ReviewIntensity
				if row.ReviewIntensity == "" {
					row.Error = "Choose low, medium, or high review intensity."
					row.InvalidField = "review_intensity"
				}
			}
			if err := selection.ValidateForProvider(provider); err != nil {
				row.Error = err.Error()
				if field, ok := err.(*reviewsettings.SelectionError); ok {
					row.InvalidField = field.Field
				}
			}
			if row.Error != "" {
				v.Error = "Settings were not saved. Check the highlighted rows below."
				v.HasFieldErrors = true
			}
			instances = append(instances, reviewsettings.Instance{ID: id, Provider: provider, Label: row.Label, Reviewer: reviewsettings.Reviewer{Enabled: row.Enabled, Selection: selection}})
			v.Rows = append(v.Rows, row)
		}
		o.Instances = instances
		if err := reviewsettings.ValidateInstances(instances); err != nil {
			v.Error = err.Error()
		}
	}
	if v.ReviewersInherited {
		for _, item := range instances {
			v.Rows = append(v.Rows, settingsRow{ID: item.ID, Provider: item.Provider, Name: providerNames[item.Provider], Label: item.Label, Enabled: item.Enabled, Model: item.Model, Reasoning: item.Reasoning, ReviewIntensity: item.EffectiveReviewIntensity(), Repository: true, Inherited: true, Fields: map[string]bool{}})
		}
	}
	for _, stage := range agentSettingsRows(doc.Defaults, doc.Defaults, reviewsettings.Override{}, repository) {
		inherited := repository && (r.PostForm.Get(stage.ID+"_inherit") == "on" || reset == stage.ID)
		fields := readAgentSettingsRow(r, &stage, inherited, previous[stage.ID], v.options)
		stage.Inherited = inherited
		if stage.Error != "" {
			v.Error = "Settings were not saved. Check the highlighted rows below."
			v.HasFieldErrors = true
		}
		if !inherited {
			fields = reviewsettings.AgentSelectionOverride{Agent: &stage.Provider, Model: &stage.Model, Reasoning: &stage.Reasoning}
			if stage.ID == "_normalization" {
				o.NormalizationFields = &fields
			} else {
				o.CombinationFields = &fields
			}
		}
		v.Rows = append(v.Rows, stage)
	}
	v.FollowupsInherited = repository && (r.PostForm.Get("followups_inherit") == "on" || reset == "followups")
	if v.FollowupsInherited {
		v.Followups = v.DefaultFollowups
	} else {
		v.Followups = strings.TrimSpace(r.PostForm.Get("automatic_followups"))
		limit, err := strconv.Atoi(v.Followups)
		if err != nil || limit < 0 {
			v.Error = "Automatic follow-ups must be a non-negative whole number."
		} else {
			o.AutomaticFollowups = &limit
		}
	}
	return o
}
