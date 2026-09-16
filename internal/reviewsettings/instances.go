package reviewsettings

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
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
			return fmt.Errorf("reviewer IDs must be unique lowercase identifiers (1–64 characters)")
		}
		seen[item.ID] = true
		if strings.TrimSpace(item.Label) == "" || utf8.RuneCountInString(item.Label) > 100 || strings.ContainsAny(item.Label, "\r\n") {
			return fmt.Errorf("reviewer %s needs a single-line label (1–100 characters)", item.ID)
		}
		if !Known(item.Provider) {
			return fmt.Errorf("reviewer %s has an unknown provider", item.ID)
		}
		if err := item.Selection.ValidateForProvider(item.Provider); err != nil {
			return fmt.Errorf("reviewer %s: %w", item.ID, err)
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
	if label != "" && label != item.Provider {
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

// SetReviewerInstances preserves historical repository customizations as whole
// lists before replacing installation defaults. Fully inherited repositories
// continue inheriting; an override cannot silently lose a removed default row.
func (d *Document) SetReviewerInstances(items []Instance) error {
	if err := ValidateInstances(items); err != nil {
		return err
	}
	converted := map[string]Override{}
	for id, override := range d.Repositories {
		if len(override.Reviewers) == 0 {
			continue
		}
		repositoryID, err := strconv.ParseInt(id, 10, 64)
		if err != nil {
			return err
		}
		snapshot, err := d.Resolve(repositoryID)
		if err != nil {
			return err
		}
		override.Instances = snapshot.Settings.ReviewerInstances()
		override.Reviewers = nil
		converted[id] = override
	}
	for id, override := range converted {
		d.Repositories[id] = override
	}
	d.Defaults.Instances, d.Defaults.Reviewers = append([]Instance{}, items...), nil
	return nil
}

// CoverageFingerprint binds incremental coverage to provider and effective
// configuration. Coverage is separately keyed by the stable reviewer ID.
func (s Settings) CoverageFingerprint(id string) string {
	item, ok := s.FindInstance(id)
	if !ok {
		return ""
	}
	selection := item.Selection
	if item.ID == item.Provider {
		return LegacyCoverageFingerprint(item.Provider, selection)
	}
	if item.Provider == "claude" {
		selection.ReviewIntensity = selection.EffectiveReviewIntensity()
	}
	raw, _ := json.Marshal(struct {
		Provider  string
		Selection Selection
	}{item.Provider, selection})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// LegacyCoverageFingerprint preserves released provider-named checkpoints when
// their settings document changes representation without changing selection.
func LegacyCoverageFingerprint(provider string, selection Selection) string {
	if provider == "claude" && selection.EffectiveReviewIntensity() == "medium" {
		selection.ReviewIntensity = ""
	}
	raw, _ := json.Marshal(selection)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
