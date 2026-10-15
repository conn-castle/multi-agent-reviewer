package management

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// The current form expresses whole blocks. Reuse the released row parser for
// input validation, but never expose or accept its per-field inheritance in v4.
func parseBlockSettings(r *http.Request, doc reviewsettings.Document, v *settingsView) reviewsettings.Override {
	values := make(url.Values, len(r.PostForm))
	allowed := map[string]bool{"reviewers_inherit": true, "followups_inherit": true, "_normalization_inherit": true, "_combination_inherit": true}
	for key, entries := range r.PostForm {
		if strings.HasSuffix(key, "_inherit") && !allowed[key] {
			v.Error = "Individual fields no longer inherit independently. Reload settings and choose a complete block."
		}
		values[key] = append([]string(nil), entries...)
	}
	reset := values.Get("reset_field")
	if reset != "" && reset != "followups" {
		if reset != "_normalization" && reset != "_combination" {
			v.Error = "Invalid settings block reset. Reload settings before retrying."
		} else {
			values.Set(reset+"_inherit", "on")
			values.Del("reset_field")
		}
	}
	inheritList := values.Get("reviewers_inherit") == "on" || values.Get("reset_list") == "on"
	for _, item := range doc.Defaults.ReviewerInstances() {
		if inheritList {
			for _, field := range []string{"label", "enabled", "model", "reasoning", "review_intensity"} {
				values.Set(item.ID+"_"+field+"_inherit", "on")
			}
		}
	}
	for _, id := range []string{"_normalization", "_combination"} {
		if values.Get(id+"_inherit") == "on" {
			for _, field := range []string{"agent", "model", "reasoning"} {
				values.Set(id+"_"+field+"_inherit", "on")
			}
		}
	}
	copyRequest := *r
	copyRequest.PostForm = values
	o := parseSparseSettings(&copyRequest, doc, v)
	for i := range v.Rows {
		row := &v.Rows[i]
		row.Inherited = inheritList
		if row.Synthesis {
			row.Inherited = values.Get(row.ID+"_inherit") == "on"
		}
	}
	return o
}

// parseSparseSettings records form intent. Disabled inherited controls are never
// trusted: the server obtains their values from canonical installation defaults.
func parseSparseSettings(r *http.Request, doc reviewsettings.Document, v *settingsView) reviewsettings.Override {
	o := reviewsettings.Override{Name: v.Repository.Name, ReviewerFields: map[string]reviewsettings.InstanceOverride{}}
	reset := r.PostForm.Get("reset_field")
	if reset != "" && reset != "followups" {
		valid := false
		for _, row := range v.Rows {
			for _, field := range []string{"label", "enabled", "agent", "model", "reasoning", "review_intensity"} {
				if reset == row.ID+"_"+field {
					valid = true
				}
			}
		}
		if !valid {
			v.Error = "Invalid setting reset. Reload settings before retrying."
		}
	}
	inherit := func(key string) bool { return r.PostForm.Get(key+"_inherit") == "on" || reset == key }
	v.ReviewersInherited = r.PostForm.Get("reviewers_inherit") == "on" || r.PostForm.Get("reset_list") == "on"
	for key, values := range r.PostForm {
		if (strings.HasSuffix(key, "_inherit") || strings.HasSuffix(key, "_enabled")) && len(values) == 1 && values[0] != "on" {
			v.Error = "Settings form contains an invalid checkbox value."
		}
	}
	seen := map[string]bool{}
	for _, id := range r.PostForm["reviewer_order"] {
		if !reviewsettings.ValidInstanceID(id) || seen[id] {
			v.Error = "Reviewer IDs must be valid and unique."
		}
		seen[id] = true
	}
	order := r.PostForm["reviewer_order"]
	if v.ReviewersInherited {
		order = []string{}
		for _, item := range doc.Defaults.ReviewerInstances() {
			order = append(order, item.ID)
		}
	} else {
		order = append([]string{}, order...)
		o.ReviewerOrder = &order
	}
	originalProviders := map[string]string{}
	previousStages := map[string]reviewsettings.AgentSelection{}
	for _, row := range v.Rows {
		originalProviders[row.ID] = row.Provider
		if row.Synthesis {
			previousStages[row.ID] = reviewsettings.AgentSelection{Agent: row.Provider, Selection: reviewsettings.Selection{Model: row.Model, Reasoning: row.Reasoning}}
		}
	}
	v.Rows = nil
	addRow := func(id string, synthesis bool) {
		defaults, exists := doc.Defaults.FindInstance(id)
		provider := r.PostForm.Get(id + "_provider")
		localReset := !synthesis && v.ReviewersInherited && exists && provider != defaults.Provider && originalProviders[id] == provider
		if v.ReviewersInherited && !synthesis {
			if provider != "" && provider != defaults.Provider && !localReset {
				v.Error = "Reviewer provider does not match its installation identity."
			}
			provider = defaults.Provider
		}
		// Preserve historical complete local rows with a different provider for an
		// installation ID. A forged form cannot change the loaded stable identity.
		if !synthesis && !v.ReviewersInherited && exists && provider != defaults.Provider && originalProviders[id] == provider {
			exists = false
		}
		row := settingsRow{ID: id, Provider: provider, Name: providerNames[provider], Repository: true, HasDefault: exists, Synthesis: synthesis, DefaultLabel: defaults.Label, DefaultEnabled: defaults.Enabled, DefaultModel: defaults.Model, DefaultReasoning: defaults.Reasoning, DefaultReviewIntensity: defaults.EffectiveReviewIntensity(), Fields: map[string]bool{}}
		if synthesis {
			row.Name = "Final review · Codex"
			row.HasDefault = true
			row.DefaultModel = doc.Defaults.Synthesis.Model
			row.DefaultReasoning = doc.Defaults.Synthesis.Reasoning
		}
		if !synthesis && (!reviewsettings.Known(provider) || (exists && provider != defaults.Provider)) {
			row.Error = "Reviewer provider does not match its installation identity or is unknown."
		}
		fields := reviewsettings.InstanceOverride{Provider: provider}
		missingRow := !synthesis && exists && !r.PostForm.Has(id+"_provider") && v.ReviewersInherited
		storedFields := reviewsettings.InstanceOverride{}
		if missingRow {
			// Released v2/v3 forms reset membership/order only. A missing row keeps
			// its stored field intent; a different provider is a local identity.
			storedFields = doc.Repositories[strconv.FormatInt(v.Repository.ID, 10)].ExplicitFields(id)
			if storedFields.Provider != defaults.Provider {
				storedFields = reviewsettings.InstanceOverride{}
			}
		}
		read := func(field string, storedValue *string) *string {
			inherited := localReset || inherit(id+"_"+field) || (missingRow && storedValue == nil)
			row.Fields[field] = inherited
			if inherited {
				if !row.HasDefault {
					row.Error = "Repository-only reviewers need explicit complete settings."
				}
				return nil
			}
			if missingRow {
				return storedValue
			}
			value := strings.TrimSpace(r.PostForm.Get(id + "_" + field))
			if field != "label" {
				value = submittedChoice(r, id+"_"+field)
			}
			return &value
		}
		if !synthesis {
			fields.Label = read("label", storedFields.Label)
			row.Label = row.DefaultLabel
			if fields.Label != nil {
				row.Label = *fields.Label
			}
			row.Fields["enabled"] = localReset || inherit(id+"_enabled") || (missingRow && storedFields.Enabled == nil)
			row.Enabled = row.DefaultEnabled
			if !row.Fields["enabled"] {
				enabled := r.PostForm.Get(id+"_enabled") == "on"
				if missingRow {
					enabled = *storedFields.Enabled
				}
				fields.Enabled = &enabled
				row.Enabled = enabled
			} else if !exists {
				row.Error = "Repository-only reviewers need explicit complete settings."
			}
		}
		fields.Model = read("model", storedFields.Model)
		row.Model = row.DefaultModel
		if fields.Model != nil {
			row.Model = *fields.Model
		}
		if provider == "antigravity" {
			row.Model = antigravityModelID(row.Model)
			if fields.Model != nil {
				fields.Model = &row.Model
			}
		}
		fields.Reasoning = read("reasoning", storedFields.Reasoning)
		row.Reasoning = row.DefaultReasoning
		if fields.Reasoning != nil {
			row.Reasoning = *fields.Reasoning
		}
		if provider == "antigravity" {
			if fixed := reviewsettings.AntigravityModelEffort(row.Model); fixed != "" {
				// A contradictory submitted effort is rejected. Omitted controls derive
				// from the effective variant and never create an independent exception.
				if r.PostForm.Has(id+"_reasoning") && fields.Reasoning != nil && *fields.Reasoning != fixed {
					row.Error = "Antigravity reasoning conflicts with its model variant."
					row.InvalidField = "reasoning"
				} else {
					fields.Reasoning = nil
					row.Reasoning = fixed
					row.Fields["reasoning"] = true
				}
			}
		}
		row.ReviewIntensity = row.DefaultReviewIntensity
		if provider == "claude" {
			fields.ReviewIntensity = read("review_intensity", storedFields.ReviewIntensity)
			if fields.ReviewIntensity != nil {
				row.ReviewIntensity = *fields.ReviewIntensity
			}
		}
		selection := reviewsettings.Selection{Model: row.Model, Reasoning: row.Reasoning}
		if provider == "claude" {
			selection.ReviewIntensity = row.ReviewIntensity
		}
		if err := selection.ValidateForProvider(provider); err != nil {
			row.Error = err.Error()
			if fieldErr, ok := err.(*reviewsettings.SelectionError); ok {
				row.InvalidField = fieldErr.Field
			}
		}
		if row.Error != "" {
			v.Error = "Settings were not saved. Check the highlighted rows below."
			v.HasFieldErrors = true
			if row.InvalidField == "" {
				row.InvalidField = "model"
			}
		}
		if synthesis {
			if !fields.SelectionOverride.Empty() {
				o.SynthesisFields = &fields.SelectionOverride
			}
		} else if !fields.Empty() {
			o.ReviewerFields[id] = fields
		}
		v.Rows = append(v.Rows, row)
	}
	for _, id := range order {
		addRow(id, false)
	}
	if v.LegacyStageForm {
		addRow("synthesis", true)
	} else {
		for _, row := range agentSettingsRows(doc.Defaults, doc.Defaults, reviewsettings.Override{}, true) {
			fields := readAgentSettingsRow(r, &row, true, previousStages[row.ID], v.options)
			if row.Error != "" {
				v.Error = "Settings were not saved. Check the highlighted rows below."
				v.HasFieldErrors = true
			}
			if !fields.Empty() {
				if row.ID == "_normalization" {
					o.NormalizationFields = &fields
				} else {
					o.CombinationFields = &fields
				}
			}
			v.Rows = append(v.Rows, row)
		}
	}
	v.FollowupsInherited = inherit("followups")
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
	// Resolve also validates duplicates, complete repository-only rows and
	// provider binding; render submitted rows unchanged when it refuses the form.
	candidate := doc
	candidate.Repositories = map[string]reviewsettings.Override{strconv.FormatInt(v.Repository.ID, 10): o}
	if _, err := candidate.Resolve(v.Repository.ID); err != nil && v.Error == "" {
		v.Error = err.Error()
	}
	return o
}
