package reviewstatus

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// Exercise the reporter and GitHub HTTP boundary with separately committed
// Review and Normalize outcomes. Identical saved labels must not hide which failed.
func TestCheckBranchesDistinguishIdenticalReviewerLabels(t *testing.T) {
	for _, tc := range []struct {
		name, provider, label, secondReasoning, secondIntensity string
		suffix                                                  bool
	}{
		{"different model", "grok", "grok", "medium", "", false},
		{"different reasoning", "grok", "grok", "low", "", false},
		{"identical selections", "grok", "grok", "medium", "", true},
		{"markdown label", "grok", "grok [link](https://example.test) <tag>", "low", "", false},
		{"codex selections", "codex", "saved label", "high", "", false},
		{"claude default intensity", "claude", "saved label", "high", "high", false},
		{"claude intensity", "claude", "saved label", "high", "high", false},
		{"antigravity collision", "antigravity", "saved label", "low", "", true},
		{"muse selections", "muse", "saved label", "low", "", false},
		{"codex collision", "codex", "saved label", "low", "", true},
		{"claude collision", "claude", "saved label", "high", "medium", true},
		{"muse collision", "muse", "saved label", "high", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.input.Providers = []cloudstage.ProviderWork{
				{ReviewerID: tc.provider, Provider: tc.provider, ProviderAttemptID: "grokattempt00001"},
				{ReviewerID: "second-reviewer", Provider: tc.provider, ProviderAttemptID: "grokattempt00002"},
			}
			input, _ := json.Marshal(h.input)
			h.execution.description.Input = aws.String(string(input))
			h.prepared()
			run := h.preparedManifest().Manifest
			run.SelectedReviewers = []string{tc.provider, "second-reviewer"}
			settings := reviewsettings.Defaults()
			selection := settings.Instances[slices.Index(reviewsettings.Providers, tc.provider)].Reviewer.Selection
			if tc.provider == "grok" {
				selection.Model = "grok-4.7"
				selection.Reasoning = "medium"
			}
			if tc.name == "claude default intensity" {
				selection.ReviewIntensity = ""
			}
			secondSelection := selection
			if tc.name == "different model" {
				secondSelection.Model = "grok-4.6"
			}
			secondSelection.Reasoning = tc.secondReasoning
			secondSelection.ReviewIntensity = tc.secondIntensity
			settings.Instances = []reviewsettings.Instance{
				{ID: tc.provider, Provider: tc.provider, Label: tc.label, Reviewer: reviewsettings.Reviewer{Enabled: true, Selection: selection}},
				{ID: "second-reviewer", Provider: tc.provider, Label: tc.label, Reviewer: reviewsettings.Reviewer{Enabled: true, Selection: secondSelection}},
			}

			run.Settings = &reviewsettings.Snapshot{RepositoryID: 1, Revision: 13, Settings: settings}
			h.putPrepare(run)
			for i := range h.input.Providers {
				h.provider(i, "success")
				p := h.input.Providers[i]
				path := manifests.ReviewResultPath(p.Provider, p.ReviewerKey(), p.ProviderAttemptID)
				attempt, err := h.reviewResult(path)
				if err != nil {
					t.Fatal(err)
				}
				attempt.ReviewerLabel, attempt.Model, attempt.Reasoning = tc.label, settings.Instances[i].Model, settings.Instances[i].Reasoning
				attempt.ReviewIntensity = settings.Instances[i].ReviewIntensity
				var capture *reviewer.SealedEvidence
				if i == 1 {
					capture = &reviewer.SealedEvidence{
						Identity: agentoutput.Invocation{Local: "localcapture0001"},
						Metadata: reviewer.EvidenceIndex{
							Version: "execution-evidence.v1", Operation: "review", Provider: p.Provider,
							Model: attempt.Model, Reasoning: attempt.Reasoning, Gap: "test capture gap",
						},
					}
				}
				h.putReview(attempt, nativeBody(p.Provider), capture)
			}
			h.normalization(0, nil)
			h.normalization(1, &reviewer.Error{Classification: reviewer.UsageLimit, Phase: "extract", Message: "subscription usage limit was reached"})
			check := h.report(t)
			first := tc.label + " · " + selection.Model + " · " + selection.Reasoning + " reasoning"
			second := tc.label + " · " + secondSelection.Model + " · " + secondSelection.Reasoning + " reasoning"
			if tc.provider == "claude" {
				first += " · " + selection.EffectiveReviewIntensity() + " review"
			}
			if secondSelection.ReviewIntensity != "" {
				second += " · " + secondSelection.ReviewIntensity + " review"
			}
			if tc.suffix {
				first += " · " + tc.provider
				second += " · second-reviewer"
			}
			// Match rendered Markdown rather than an internal naming helper.
			escape := strings.NewReplacer("[", "\\[", "]", "\\]", "(", "\\(", ")", "\\)", "<", "\\<", ">", "\\>")
			first, second = escape.Replace(first), escape.Replace(second)
			for _, want := range []string{
				"**" + first + ":** finished successfully", "**" + second + ":** finished successfully",
				"**" + first + " Normalize:** finished successfully", "**" + second + " Normalize (Codex):** subscription usage limit",
				"**" + second + " logs:** some logs from this run were not saved",
			} {
				if !strings.Contains(check.Output.Summary, want) {
					t.Fatalf("missing %q in GitHub Check:\n%s", want, check.Output.Summary)
				}
			}
			if strings.Contains(check.Output.Summary, "invalid_manifest") || strings.Contains(check.Output.Summary, "invalid completion") {
				t.Fatal(check.Output.Summary)
			}
		})
	}
}
