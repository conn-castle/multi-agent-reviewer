package reviewsettings

import (
	"encoding/json"
	"testing"
)

func TestIndependentStageSelectionsAndRepositoryInheritance(t *testing.T) {
	d := Empty()
	d.Defaults.Normalization = &AgentSelection{Agent: "claude", Selection: Selection{Model: "claude-haiku-5-5", Reasoning: "medium"}}
	d.Defaults.Combination = &AgentSelection{Agent: "codex", Selection: Selection{Model: "gpt-6-luna", Reasoning: "high"}}
	high := "high"
	d.Repositories["42"] = Override{Name: "acme/widget", NormalizationFields: &AgentSelectionOverride{Reasoning: &high}}
	snapshot, err := d.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	n, c := snapshot.Settings.NormalizationSelection(), snapshot.Settings.CombinationSelection()
	if n.Agent != "claude" || n.Model != "claude-haiku-5-5" || n.Reasoning != "high" || c.Agent != "codex" || c.Model != "gpt-6-luna" || c.Reasoning != "high" {
		t.Fatalf("independent selections lost: normalization=%+v combination=%+v", n, c)
	}
	// An admitted run retains its values when installation defaults change.
	d.Defaults.Normalization.Model = "later-model"
	d.Defaults.Combination.Reasoning = "low"
	if snapshot.Settings.NormalizationSelection() != n || snapshot.Settings.CombinationSelection() != c {
		t.Fatal("frozen snapshot shares mutable installation selections")
	}
	raw, err := json.Marshal(snapshot)
	var restored Snapshot
	if err != nil || json.Unmarshal(raw, &restored) != nil || restored.Settings.NormalizationSelection() != n || restored.Settings.CombinationSelection() != c {
		t.Fatal("saved snapshot did not retain both independent selections")
	}
}

func TestLegacySharedOverridesRetainTheirCodexSelection(t *testing.T) {
	legacy := Selection{Model: "historical-model", Reasoning: "xhigh"}
	d := Empty()
	d.Defaults.Synthesis = legacy
	initial, err := d.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	for _, selection := range []AgentSelection{initial.Settings.NormalizationSelection(), initial.Settings.CombinationSelection()} {
		if selection.Agent != "codex" || selection.Selection != legacy {
			t.Fatalf("old shared selection changed: %+v", selection)
		}
	}
	d.Defaults.Normalization = &AgentSelection{Agent: "claude", Selection: Selection{Model: "haiku", Reasoning: "medium"}}
	local := Selection{Model: "repository-codex", Reasoning: "high"}
	d.Repositories["42"] = Override{Name: "acme/widget", Synthesis: &local}
	resolved, err := d.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	for _, selection := range []AgentSelection{resolved.Settings.NormalizationSelection(), resolved.Settings.CombinationSelection()} {
		if selection.Agent != "codex" || selection.Selection != local {
			t.Fatalf("legacy repository intent lost under new defaults: %+v", selection)
		}
	}
}

func TestStageSelectionsRejectUnknownAgentsAndReviewIntensity(t *testing.T) {
	for _, selection := range []AgentSelection{
		{Agent: "unknown", Selection: Selection{Model: "m", Reasoning: "low"}},
		{Agent: "claude", Selection: Selection{Model: "haiku", Reasoning: "medium", ReviewIntensity: "high"}},
	} {
		d := Empty()
		d.Defaults.Normalization = &selection
		if _, err := d.Resolve(42); err == nil {
			t.Fatalf("invalid stage selection accepted: %+v", selection)
		}
	}
}
