package reviewsettings

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

// Instance identifies one reviewer independently of its provider, settings,
// position, and per-run attempt. Identical selections are intentionally valid.
type Instance struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Provider string `json:"provider"`
	Reviewer
}

var instanceID = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

func ValidInstanceID(id string) bool { return id != "synthesis" && instanceID.MatchString(id) }

func ValidateInstances(instances []Instance) error {
	seen := map[string]bool{}
	for _, item := range instances {
		if !ValidInstanceID(item.ID) || seen[item.ID] {
			return failure.New("reviewer IDs must be unique lowercase identifiers (1–64 characters)")
		}
		seen[item.ID] = true
		if strings.TrimSpace(item.Label) == "" || utf8.RuneCountInString(item.Label) > 100 || strings.ContainsAny(item.Label, "\r\n") {
			return failure.New(fmt.Sprintf("reviewer %s needs a single-line label (1–100 characters)", item.ID))
		}
		if !Known(item.Provider) {
			return failure.New(fmt.Sprintf("reviewer %s has an unknown provider", item.ID))
		}
		if err := item.Selection.ValidateForProvider(item.Provider); err != nil {
			return failure.Wrap("reviewer "+item.ID+": "+err.Error(), err)
		}
	}
	return nil
}

// ReviewerInstances expands historical provider-map documents without changing
// their stable identities. New documents store the ordered list directly.
func (s Settings) ReviewerInstances() []Instance {
	if s.Instances != nil {
		return append([]Instance{}, s.Instances...)
	}
	items := make([]Instance, 0, len(s.Reviewers))
	for _, provider := range Providers {
		if value, ok := s.Reviewers[provider]; ok {
			items = append(items, Instance{ID: provider, Label: provider, Provider: provider, Reviewer: value})
		}
	}
	return items
}

// DisplayLabel is the operator-facing name for one instance. Legacy provider
// rows keep the provider identity; configured labels replace opaque IDs.
func (item Instance) DisplayLabel() string {
	label := strings.TrimSpace(item.Label)
	if label != "" {
		return label
	}
	if item.ID != "" && item.ID != item.Provider {
		return item.ID
	}
	if item.Provider != "" {
		return item.Provider
	}
	return item.ID
}

func (s Settings) FindInstance(id string) (Instance, bool) {
	for _, item := range s.ReviewerInstances() {
		if item.ID == id {
			return item, true
		}
	}
	return Instance{}, false
}

// SetReviewerInstances replaces installation membership/order. Historical
// provider overrides keep only their original explicit rows; omitted rows must
// continue inheriting. Reject identity removal before mutating the document.
func (d *Document) SetReviewerInstances(items []Instance) error {
	if err := ValidateInstances(items); err != nil {
		return err
	}
	defaults := d.Defaults
	defaults.Instances, defaults.Reviewers = append([]Instance{}, items...), nil
	for _, id := range slices.Sorted(maps.Keys(d.Repositories)) {
		override := d.Repositories[id]
		if override.ReviewerOrder != nil || len(override.ReviewerFields) > 0 {
			effective := defaults
			if err := override.applySparse(&effective, defaults); err != nil {
				return failure.Wrap(fmt.Sprintf("repository %s (ID %s): %s", override.Name, id, err.Error()), err)
			}
		}
		for _, provider := range slices.Sorted(maps.Keys(override.Reviewers)) {
			matched := false
			for _, item := range items {
				if item.ID == provider && item.Provider == provider {
					matched = true
					break
				}
			}
			if !matched {
				return failure.New(fmt.Sprintf("repository %s (ID %s): override for %s no longer matches an installation reviewer; reset that override or restore the reviewer ID and provider before editing installation defaults", override.Name, id, provider))
			}
		}
	}
	d.Defaults = defaults
	return nil
}
