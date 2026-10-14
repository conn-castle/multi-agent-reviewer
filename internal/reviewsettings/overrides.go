package reviewsettings

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

// Pointers represent explicit intent, including false and same-as-default values.
// Provider binds inherited fields to a stable identity. Complete local list rows
// also preserve historical repository-only provider selections.
type InstanceOverride struct {
	Provider string  `json:"provider"`
	Label    *string `json:"label,omitempty"`
	Enabled  *bool   `json:"enabled,omitempty"`
	SelectionOverride
}

type SelectionOverride struct {
	Model           *string `json:"model,omitempty"`
	Reasoning       *string `json:"reasoning,omitempty"`
	ReviewIntensity *string `json:"review_intensity,omitempty"`
}

func (o SelectionOverride) Empty() bool {
	return o.Model == nil && o.Reasoning == nil && o.ReviewIntensity == nil
}
func (o InstanceOverride) Empty() bool {
	return o.Label == nil && o.Enabled == nil && o.SelectionOverride.Empty()
}
func (o Override) Empty() bool {
	return o.Instances == nil && len(o.Reviewers) == 0 && o.Synthesis == nil && o.AutomaticFollowups == nil && o.ReviewerOrder == nil && len(o.ReviewerFields) == 0 && (o.SynthesisFields == nil || o.SynthesisFields.Empty()) && (o.NormalizationFields == nil || o.NormalizationFields.Empty()) && (o.CombinationFields == nil || o.CombinationFields.Empty())
}

// ReviewersCustomized includes released sparse and provider-map overrides.
func (o Override) ReviewersCustomized() bool {
	return o.Instances != nil || o.ReviewerOrder != nil || len(o.ReviewerFields) > 0 || len(o.Reviewers) > 0
}

func (o Override) needsFreeze() bool {
	return o.Instances == nil && o.ReviewersCustomized() || !o.ExplicitSynthesis().Empty() || o.NormalizationFields.partial() || o.CombinationFields.partial()
}

func (d Document) needsFreeze() bool {
	for _, override := range d.Repositories {
		if override.needsFreeze() {
			return true
		}
	}
	return false
}

// FreezeOverrides converts mutable repository settings to complete independent
// blocks. priorDefaults must be the installation defaults before this write.
// Loading and resolving released documents do not perform this migration.
func (d *Document) FreezeOverrides(priorDefaults Settings) error {
	prior := *d
	prior.Defaults = priorDefaults
	if err := prior.validateStored(); err != nil {
		return err
	}
	converted := make(map[string]Override, len(d.Repositories))
	for id, o := range d.Repositories {
		if o.needsFreeze() {
			legacyList := o.Instances == nil && o.ReviewersCustomized()
			legacyStages := !o.ExplicitSynthesis().Empty()
			repositoryID, err := strconv.ParseInt(id, 10, 64)
			if err != nil {
				return failure.New("invalid repository identity")
			}
			effective, err := prior.resolve(repositoryID)
			if err != nil {
				// Already-unresolvable history has no effective values to freeze.
				// Preserve it intact; Validate/Resolve still report its repair error.
				converted[id] = o
				continue
			}
			if legacyList {
				o.Instances = append([]Instance{}, effective.ReviewerInstances()...)
				o.ReviewerOrder, o.ReviewerFields, o.Reviewers = nil, nil, nil
			}
			complete := func(selection AgentSelection) *AgentSelectionOverride {
				return &AgentSelectionOverride{Agent: &selection.Agent, Model: &selection.Model, Reasoning: &selection.Reasoning}
			}
			if legacyStages || o.NormalizationFields.partial() {
				o.NormalizationFields = complete(effective.NormalizationSelection())
			}
			if legacyStages || o.CombinationFields.partial() {
				o.CombinationFields = complete(effective.CombinationSelection())
			}
			o.Synthesis, o.SynthesisFields = nil, nil
		}
		converted[id] = o
	}
	d.Repositories = converted
	return nil
}

func (o SelectionOverride) apply(s *Selection) {
	if o.Model != nil {
		s.Model = *o.Model
	}
	if o.Reasoning != nil {
		s.Reasoning = *o.Reasoning
	}
	if o.ReviewIntensity != nil {
		s.ReviewIntensity = *o.ReviewIntensity
	}
}

func (o SelectionOverride) validate(provider string) error {
	if o.Model != nil && !modelID.MatchString(*o.Model) {
		return failure.New("invalid override model ID")
	}
	if o.Reasoning != nil && !effort.MatchString(*o.Reasoning) {
		return failure.New("invalid override reasoning effort")
	}
	if o.ReviewIntensity != nil {
		if provider != "claude" {
			return failure.New("review intensity is only supported for Claude")
		}
		switch *o.ReviewIntensity {
		case "low", "medium", "high":
		default:
			return failure.New("Claude review intensity must be low, medium, or high")
		}
	}
	return nil
}

func (o Override) validateSparse() error {
	for _, fields := range []*AgentSelectionOverride{o.NormalizationFields, o.CombinationFields} {
		if fields != nil {
			if err := fields.validate(); err != nil {
				return err
			}
		}
	}
	if (o.ReviewerOrder != nil || len(o.ReviewerFields) > 0) && (o.Instances != nil || len(o.Reviewers) > 0) {
		return failure.New("choose sparse reviewer overrides or a historical reviewer format")
	}
	if o.SynthesisFields != nil && o.Synthesis != nil {
		return failure.New("choose sparse or complete synthesis override")
	}
	if o.ReviewerOrder != nil {
		if *o.ReviewerOrder == nil {
			return failure.New("custom reviewer order must be an array; use an empty array for no reviewers")
		}
		seen := map[string]bool{}
		for _, id := range *o.ReviewerOrder {
			if !ValidInstanceID(id) || seen[id] {
				return failure.New("reviewer IDs must be unique lowercase identifiers (1–64 characters)")
			}
			seen[id] = true
		}
		for id := range o.ReviewerFields {
			if !seen[id] {
				return failure.New("reviewer field override is absent from the customized reviewer list")
			}
		}
	}
	for id, item := range o.ReviewerFields {
		if !ValidInstanceID(id) || !Known(item.Provider) {
			return failure.New("invalid reviewer override identity or provider")
		}
		if item.Label != nil && (strings.TrimSpace(*item.Label) == "" || utf8.RuneCountInString(*item.Label) > 100 || strings.ContainsAny(*item.Label, "\r\n")) {
			return failure.New("reviewer override needs a single-line label (1–100 characters)")
		}
		if err := item.SelectionOverride.validate(item.Provider); err != nil {
			return err
		}
	}
	if o.SynthesisFields != nil {
		return o.SynthesisFields.validate("codex")
	}
	return nil
}

func (o InstanceOverride) complete() bool {
	return o.Label != nil && o.Enabled != nil && o.Model != nil && (o.Reasoning != nil || (o.Provider == "antigravity" && AntigravityModelEffort(*o.Model) != "")) && (o.Provider != "claude" || o.ReviewIntensity != nil)
}

func (o Override) applySparse(s *Settings, defaults Settings) error {
	if o.ReviewerOrder != nil || len(o.ReviewerFields) > 0 {
		items := s.ReviewerInstances()
		if o.ReviewerOrder != nil {
			items = make([]Instance, 0, len(*o.ReviewerOrder))
			for _, id := range *o.ReviewerOrder {
				item, exists := defaults.FindInstance(id)
				fields, hasFields := o.ReviewerFields[id]
				if !exists || (hasFields && fields.Provider != item.Provider && fields.complete()) {
					// Repository-only entries are explicit and complete. A disappearing
					// installation ID with partial fields must never silently lose intent.
					if !hasFields || !fields.complete() {
						return failure.New(fmt.Sprintf("repository override for %s no longer matches an installation reviewer; reset its overrides or provide complete repository reviewer settings", id))
					}
					item = Instance{ID: id, Provider: fields.Provider}
				}
				items = append(items, item)
			}
		}
		matched := map[string]bool{}
		for i := range items {
			item := &items[i]
			fields, ok := o.ReviewerFields[item.ID]
			if !ok {
				continue
			}
			matched[item.ID] = true
			if fields.Provider != item.Provider {
				return failure.New(fmt.Sprintf("repository override for %s does not match its installation provider", item.ID))
			}
			if fields.Label != nil {
				item.Label = *fields.Label
			}
			if fields.Enabled != nil {
				item.Enabled = *fields.Enabled
			}
			fields.SelectionOverride.apply(&item.Selection)
			if item.Provider == "antigravity" {
				if fixed := AntigravityModelEffort(item.Model); fixed != "" {
					if fields.Reasoning != nil && *fields.Reasoning != fixed {
						return failure.New("Antigravity override reasoning conflicts with its model variant")
					}
					item.Reasoning = fixed
				}
			}
		}
		for id := range o.ReviewerFields {
			if !matched[id] {
				return failure.New(fmt.Sprintf("repository override for %s no longer matches an installation reviewer; reset its overrides or restore that reviewer ID", id))
			}
		}
		if err := ValidateInstances(items); err != nil {
			return err
		}
		s.Instances, s.Reviewers = items, nil
	}
	if o.SynthesisFields != nil {
		o.SynthesisFields.apply(&s.Synthesis)
	}
	return nil
}

// ExplicitFields converts historical rows for editing without comparing values
// to today's defaults. Complete-list fields remain explicit, including labels.
func (o Override) ExplicitFields(id string) InstanceOverride {
	if fields, ok := o.ReviewerFields[id]; ok {
		return fields
	}
	for _, item := range o.Instances {
		if item.ID == id {
			intensity := item.EffectiveReviewIntensity()
			fields := InstanceOverride{Provider: item.Provider, Label: &item.Label, Enabled: &item.Enabled, SelectionOverride: SelectionOverride{Model: &item.Model, Reasoning: &item.Reasoning}}
			if item.Provider == "claude" {
				fields.ReviewIntensity = &intensity
			}
			return fields
		}
	}
	if r, ok := o.Reviewers[id]; ok {
		intensity := r.EffectiveReviewIntensity()
		fields := InstanceOverride{Provider: id, Enabled: &r.Enabled, SelectionOverride: SelectionOverride{Model: &r.Model, Reasoning: &r.Reasoning}}
		if id == "claude" {
			fields.ReviewIntensity = &intensity
		}
		return fields
	}
	return InstanceOverride{}
}
func (o Override) ExplicitSynthesis() SelectionOverride {
	if o.SynthesisFields != nil {
		return *o.SynthesisFields
	}
	if o.Synthesis != nil {
		return SelectionOverride{Model: &o.Synthesis.Model, Reasoning: &o.Synthesis.Reasoning}
	}
	return SelectionOverride{}
}
