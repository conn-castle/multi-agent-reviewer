package prepare

import (
	"slices"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func TestAttemptSelectionReportsFrozenSelectionForUnresolvedAttempts(t *testing.T) {
	d := reviewsettings.Empty()
	d.Defaults.Instances[slices.Index(reviewsettings.Providers, "claude")].Reviewer = reviewsettings.Reviewer{Enabled: true, Selection: reviewsettings.Selection{Model: "configured-model", Reasoning: "high", ReviewIntensity: "low"}}
	snapshot, err := d.Resolve(1)
	if err != nil {
		t.Fatal(err)
	}
	configured := Manifest{SelectedReviewers: []string{"claude"}, Settings: &snapshot}
	// A failure before the snapshot was consumed records no verified input
	// and no resolved selection.
	unresolved := manifests.ProviderAttempt{
		CheckoutIntegrity: "unknown",
		SchemaVersion:     manifests.ProviderAttemptSchema, Provider: "claude", Outcome: "failed",
		Input: manifests.InputIdentity{RunManifestPath: "run-manifest.json"},
		Model: manifests.UnresolvedSelection, Reasoning: manifests.UnresolvedSelection,
	}
	resolved := unresolved
	resolved.Input.RunManifestSHA256, resolved.Input.RunManifestSizeBytes = strings.Repeat("a", 64), 10
	resolved.Model, resolved.Reasoning, resolved.ReviewIntensity = "recorded-model", "low", "medium"
	for _, tc := range []struct {
		name                        string
		run                         Manifest
		attempt                     manifests.ProviderAttempt
		model, reasoning, intensity string
	}{
		{"resolved attempt keeps its record", configured, resolved, "recorded-model", "low", "medium"},
		{"unresolved attempt uses the run's frozen selection", configured, unresolved, "configured-model", "high", "low"},
		{"reviewer not selected by the run", Manifest{SelectedReviewers: []string{"codex"}, Settings: &snapshot}, unresolved, "unresolved", "unresolved", ""},
		{"run without frozen settings", Manifest{SelectedReviewers: []string{"claude"}}, unresolved, "unresolved", "unresolved", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model, reasoning, intensity := tc.run.AttemptSelection(tc.attempt)
			if model != tc.model || reasoning != tc.reasoning || intensity != tc.intensity {
				t.Fatalf("selection=%q/%q/%q want %q/%q/%q", model, reasoning, intensity, tc.model, tc.reasoning, tc.intensity)
			}
		})
	}
}

func TestAttemptLabelReportsFrozenLabelForUnresolvedAttempts(t *testing.T) {
	settings := reviewsettings.Defaults()
	settings.Instances = []reviewsettings.Instance{{ID: "claude-fast", Label: "Fast", Provider: "claude", Reviewer: settings.Instances[slices.Index(reviewsettings.Providers, "claude")].Reviewer}}
	snapshot := reviewsettings.Snapshot{RepositoryID: 1, Revision: 1, Settings: settings}
	configured := Manifest{SelectedReviewers: []string{"claude-fast"}, Settings: &snapshot}
	unresolved := manifests.ProviderAttempt{
		CheckoutIntegrity: "unknown",
		SchemaVersion:     manifests.ProviderAttemptSchema, Provider: "claude", ReviewerID: "claude-fast", Outcome: "failed",
		Input: manifests.InputIdentity{RunManifestPath: "run-manifest.json"},
		Model: manifests.UnresolvedSelection, Reasoning: manifests.UnresolvedSelection,
	}
	resolved := unresolved
	resolved.Input.RunManifestSHA256, resolved.Input.RunManifestSizeBytes = strings.Repeat("a", 64), 10
	resolved.ReviewerLabel = "Recorded"
	otherProvider := unresolved
	otherProvider.Provider = "codex"
	for _, tc := range []struct {
		name    string
		run     Manifest
		attempt manifests.ProviderAttempt
		want    string
	}{
		{"resolved attempt keeps its record", configured, resolved, "Recorded"},
		{"unresolved attempt uses the run's frozen label", configured, unresolved, "Fast"},
		{"reviewer not selected by the run", Manifest{SelectedReviewers: []string{"codex"}, Settings: &snapshot}, unresolved, ""},
		{"instance of another provider", configured, otherProvider, ""},
		{"run without frozen settings", Manifest{SelectedReviewers: []string{"claude-fast"}}, unresolved, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.run.AttemptLabel(tc.attempt); got != tc.want {
				t.Fatalf("label=%q want %q", got, tc.want)
			}
		})
	}
}
