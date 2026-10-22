package reviewsettings

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func ptr[T any](value T) *T { return &value }

func TestCustomizedBlocksPersistAllValuesAcrossDefaultsChanges(t *testing.T) {
	d := Empty()
	rows := d.Defaults.ReviewerInstances()
	rows[0].Enabled = false
	rows[1].ReviewIntensity = "low"
	stage := d.Defaults.NormalizationSelection()
	d.Repositories["42"] = Override{Name: "acme/widget", Instances: rows, NormalizationFields: &AgentSelectionOverride{Agent: &stage.Agent, Model: &stage.Model, Reasoning: &stage.Reasoning}, CombinationFields: &AgentSelectionOverride{Agent: &stage.Agent, Model: &stage.Model, Reasoning: &stage.Reasoning}, AutomaticFollowups: ptr(0)}
	store := DynamoStore{API: &database{}, Table: "settings"}
	if err := store.Save(context.Background(), d, 0); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	before, err := loaded.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	rows = loaded.Defaults.ReviewerInstances()
	for i := range rows {
		rows[i].Label = "Changed " + rows[i].ID
		rows[i].Reasoning = "medium"
		if rows[i].Provider == "antigravity" {
			rows[i].Model = "gemini-3.8-flash-medium"
		}
		if rows[i].Provider == "codex" {
			rows[i].Model = "future-codex"
		}
	}
	rows = append(rows, Instance{ID: "extra", Provider: "grok", Label: "Extra", Reviewer: Reviewer{Enabled: true, Selection: Selection{Model: "grok-future", Reasoning: "high"}}})
	if err := loaded.SetReviewerInstances(rows); err != nil {
		t.Fatal(err)
	}
	loaded.Defaults.Normalization = &AgentSelection{Agent: "claude", Selection: Selection{Model: "new-normalization", Reasoning: "high"}}
	loaded.Defaults.AutomaticFollowups = ptr(4)
	if err := store.Save(context.Background(), loaded, loaded.Revision); err != nil {
		t.Fatal(err)
	}
	loaded, err = store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	after, err := loaded.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	codex, _ := after.Settings.FindInstance("codex")
	claude, _ := after.Settings.FindInstance("claude")
	if codex.Enabled || codex.Model != before.Settings.ReviewerInstances()[0].Model || codex.Reasoning != "low" || codex.Label != "codex" || claude.ReviewIntensity != "low" || claude.Reasoning != "high" || len(after.Settings.ReviewerInstances()) != 5 || after.Settings.FollowupLimit() != 0 || after.Settings.NormalizationSelection() != before.Settings.NormalizationSelection() || after.Settings.CombinationSelection() != before.Settings.CombinationSelection() {
		t.Fatalf("intent or inheritance lost: %+v", after)
	}
	if before.Settings.ReviewerInstances()[0].Reasoning != "low" || len(before.Settings.ReviewerInstances()) != 5 {
		t.Fatal("earlier snapshot mutated")
	}
	// Snapshots contain resolved settings only and strict historical decoders
	// still accept the Settings shape (no sparse override fields escape).
	raw, _ := json.Marshal(after)
	var snap Snapshot
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		t.Fatal(err)
	}
	if err := snap.Validate(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "reviewer_fields") || strings.Contains(string(raw), "synthesis_fields") || strings.Contains(string(raw), "reviewer_order") {
		t.Fatal("sparse state leaked into snapshot")
	}
	delete(loaded.Repositories, "42")
	reset, err := loaded.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	if !reset.Settings.Instances[0].Enabled || reset.Settings.Instances[0].Model != "future-codex" || reset.Settings.FollowupLimit() != 4 {
		t.Fatal("reset failed")
	}
}
