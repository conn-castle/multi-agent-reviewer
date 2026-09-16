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
		d.Defaults.Instances = append(d.Defaults.Instances, Instance{ID: fmt.Sprintf("claude-%d", i), Label: "Opus high", Provider: "claude", Reviewer: Reviewer{Enabled: true, Selection: Selection{Model: "opus", Reasoning: "high", ReviewIntensity: "medium"}}})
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
	before := snap.Settings.CoverageFingerprint("claude-1")
	loaded.Defaults.Instances[0], loaded.Defaults.Instances[1] = loaded.Defaults.Instances[1], loaded.Defaults.Instances[0]
	if loaded.Defaults.CoverageFingerprint("claude-1") != before {
		t.Fatal("reordering changed coverage")
	}
	loaded.Defaults.Instances[0].ReviewIntensity = "low"
	if loaded.Defaults.CoverageFingerprint("claude-1") == before {
		t.Fatal("changed intensity inherited coverage")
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
