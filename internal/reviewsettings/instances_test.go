package reviewsettings

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestRepeatedReviewerInstancesRoundTripAndOverride(t *testing.T) {
	d := Empty()
	d.Defaults.Reviewers = nil
	d.Defaults.Instances = []Instance{}
	for i := 0; i < 20; i++ {
		d.Defaults.Instances = append(d.Defaults.Instances, Instance{ID: fmt.Sprintf("claude-%d", i), Label: "Opus high", Provider: "claude", Reviewer: Reviewer{Enabled: i < MaxEnabledReviewers, Selection: Selection{Model: "opus", Reasoning: "high", ReviewIntensity: "medium"}}})
	}
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var loaded Document
	if err = json.Unmarshal(raw, &loaded); err != nil {
		t.Fatal(err)
	}
	snap, err := loaded.Resolve(42)
	if err != nil || len(snap.Settings.ReviewerInstances()) != 20 {
		t.Fatalf("list lost: %v %+v", err, snap)
	}
	loaded.Repositories["42"] = Override{Name: "acme/widget", Instances: []Instance{loaded.Defaults.Instances[0]}}
	override, err := loaded.Resolve(42)
	if err != nil || len(override.Settings.Instances) != 1 {
		t.Fatal("repository list was merged rather than replaced", err)
	}
	loaded.Repositories["42"] = Override{Name: "acme/widget", Instances: []Instance{}}
	override, err = loaded.Resolve(42)
	if err != nil || len(override.Settings.Enabled()) != 0 {
		t.Fatal("empty list did not disable reviews", err)
	}
}

func TestValidateInstancesCountsUnicodeCharacters(t *testing.T) {
	label := strings.Repeat("é", 100)
	item := Instance{ID: "opus-a", Label: label, Provider: "claude", Reviewer: Reviewer{Enabled: true, Selection: Selection{Model: "opus", Reasoning: "high", ReviewIntensity: "medium"}}}
	if err := ValidateInstances([]Instance{item}); err != nil {
		t.Fatal(err)
	}
	item.Label = label + "é"
	if err := ValidateInstances([]Instance{item}); err == nil {
		t.Fatal("101-character label accepted")
	}
}

func TestDisplayLabelPrefersConfiguredNameOverProviderID(t *testing.T) {
	if (Instance{ID: "reviewer-00000000-0000-4000-8000-000000000001", Label: "claude", Provider: "claude"}).DisplayLabel() != "claude" {
		t.Fatal("default UI label became an opaque instance ID")
	}
	if (Instance{ID: "claude", Label: "claude", Provider: "claude"}).DisplayLabel() != "claude" {
		t.Fatal("legacy provider row changed identity")
	}
	if (Instance{ID: "reviewer-00000000-0000-4000-8000-000000000001", Label: "Opus comparison", Provider: "claude"}).DisplayLabel() != "Opus comparison" {
		t.Fatal("configured label ignored")
	}
}

func TestDocumentValidateRejectsOverrideWithBothFormats(t *testing.T) {
	d := Empty()
	d.Repositories["42"] = Override{
		Name:      "acme/widget",
		Instances: []Instance{{ID: "opus-a", Label: "Opus", Provider: "claude", Reviewer: Reviewer{Enabled: true, Selection: Selection{Model: "opus", Reasoning: "high", ReviewIntensity: "medium"}}}},
		Reviewers: map[string]Reviewer{},
	}
	if err := d.Validate(); err == nil {
		t.Fatal("override with instances and an empty reviewers map was accepted")
	}
}

func TestReviewerInstancesRejectAmbiguityAndUnsupportedSettings(t *testing.T) {
	base := Instance{ID: "opus-a", Label: "Opus", Provider: "claude", Reviewer: Reviewer{Enabled: true, Selection: Selection{Model: "opus", Reasoning: "high", ReviewIntensity: "medium"}}}
	if err := ValidateInstances([]Instance{base, base}); err == nil {
		t.Fatal("duplicate stable identity accepted")
	}
	base.Provider = "grok"
	if err := ValidateInstances([]Instance{base}); err == nil {
		t.Fatal("Claude-only intensity silently accepted for Grok")
	}
}

func TestSetReviewerInstancesValidatesSparseReferencesBeforeMutation(t *testing.T) {
	for _, kind := range []string{"inherited", "custom-partial", "custom-complete", "provider-change"} {
		t.Run(kind, func(t *testing.T) {
			d := Empty()
			items := d.Defaults.ReviewerInstances()
			codex := items[0]
			enabled := false
			fields := InstanceOverride{Provider: "codex", Enabled: &enabled}
			o := Override{Name: "acme/widget", ReviewerFields: map[string]InstanceOverride{"codex": fields}}
			if kind == "custom-partial" || kind == "custom-complete" {
				order := []string{"codex"}
				o.ReviewerOrder = &order
			}
			if kind == "custom-complete" {
				fields.Label = &codex.Label
				fields.Model = &codex.Model
				fields.Reasoning = &codex.Reasoning
				o.ReviewerFields["codex"] = fields
			}
			d.Repositories["42"] = o
			if err := d.Validate(); err != nil {
				t.Fatal(err)
			}
			before, err := json.Marshal(d)
			if err != nil {
				t.Fatal(err)
			}
			updated := items[1:]
			if kind == "provider-change" {
				updated = append([]Instance{}, items...)
				updated[0].Provider = "grok"
			}
			err = d.SetReviewerInstances(updated)
			if kind == "custom-complete" {
				if err != nil {
					t.Fatal("complete local reviewer should survive removal from defaults", err)
				}
				s, err := d.Resolve(42)
				if err != nil || len(s.Settings.Instances) != 1 || s.Settings.Instances[0].Model != codex.Model {
					t.Fatal("complete local reviewer lost", s, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "acme/widget") || !strings.Contains(err.Error(), "codex") {
				t.Fatal("invalid identity change accepted", err)
			}
			after, err := json.Marshal(d)
			if err != nil || string(before) != string(after) {
				t.Fatal("rejected update mutated the settings document", err)
			}
		})
	}
}
