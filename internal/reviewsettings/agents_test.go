package reviewsettings

import (
	"encoding/json"
	"testing"
)

func TestIndependentStageSelectionsAndRepositoryInheritance(t *testing.T) {
	d := Empty()
	d.Defaults.Normalize = &AgentSelection{Agent: "claude", Selection: Selection{Model: "claude-haiku-5-5", Reasoning: "medium"}}
	d.Defaults.Consolidate = &AgentSelection{Agent: "codex", Selection: Selection{Model: "gpt-6-luna", Reasoning: "high"}}
	high := "high"
	d.Repositories["42"] = Override{Name: "acme/widget", NormalizeFields: &AgentSelectionOverride{Agent: ptr("claude"), Model: ptr("claude-haiku-5-5"), Reasoning: &high}}
	snapshot, err := d.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	n, c := snapshot.Settings.NormalizeSelection(), snapshot.Settings.ConsolidateSelection()
	if n.Agent != "claude" || n.Model != "claude-haiku-5-5" || n.Reasoning != "high" || c.Agent != "codex" || c.Model != "gpt-6-luna" || c.Reasoning != "high" {
		t.Fatalf("independent selections lost: normalization=%+v Consolidate=%+v", n, c)
	}
	// An admitted run retains its values when installation defaults change.
	d.Defaults.Normalize.Model = "later-model"
	d.Defaults.Consolidate.Reasoning = "low"
	if snapshot.Settings.NormalizeSelection() != n || snapshot.Settings.ConsolidateSelection() != c {
		t.Fatal("frozen snapshot shares mutable installation selections")
	}
	raw, err := json.Marshal(snapshot)
	var restored Snapshot
	if err != nil || json.Unmarshal(raw, &restored) != nil || restored.Settings.NormalizeSelection() != n || restored.Settings.ConsolidateSelection() != c {
		t.Fatal("saved snapshot did not retain both independent selections")
	}
}

func TestStageSelectionsRejectUnknownAgentsAndReviewIntensity(t *testing.T) {
	for _, selection := range []AgentSelection{
		{Agent: "unknown", Selection: Selection{Model: "m", Reasoning: "low"}},
		{Agent: "claude", Selection: Selection{Model: "haiku", Reasoning: "medium", ReviewIntensity: "high"}},
	} {
		d := Empty()
		d.Defaults.Normalize = &selection
		if _, err := d.Resolve(42); err == nil {
			t.Fatalf("invalid stage selection accepted: %+v", selection)
		}
	}
}
