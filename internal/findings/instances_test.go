package findings

import (
	"context"
	"strings"
	"testing"
)

func TestIdenticalReviewerFindingsRemainDistinctAndAttributed(t *testing.T) {
	body := "The new path can lose persisted state."
	comment := "### Persisted state can be lost\n\nThe new path can lose persisted state."
	sources := []ProviderSource{
		{Provider: "claude", ReviewerID: "opus-low", Label: "Opus low", Model: "opus", Reasoning: "high", ReviewIntensity: "low", Body: []byte(body)},
		{Provider: "claude", ReviewerID: "opus-medium", Label: "Opus *medium*", Model: "opus", Reasoning: "high", ReviewIntensity: "medium", Body: []byte(body)},
	}
	n := &coreAgent{entries: func(src string) []coreEntry { return []coreEntry{coreFinding(src, body, comment)} }}
	all := normalizeAll(t, n, sources)
	if all[0].ID == all[1].ID {
		t.Fatal("identical native bodies collided")
	}
	n.group = func([]consolidationFinding) any {
		return Consolidation{Groups: []FindingGroup{{Members: []string{all[0].ID, all[1].ID}, Representative: all[1].ID, Rationale: "Same defect."}}, Warnings: []FidelityWarning{}}
	}
	result, err := RunConsolidate(context.Background(), n, coreWork(t), sources, all)
	if err != nil {
		t.Fatal(err)
	}
	review := result.Final.Review
	for _, want := range []string{"Opus \\*medium\\*", "Opus low", "high reasoning", "medium review", "low review", "Also found by", comment} {
		if !strings.Contains(review.OverallMarkdown, want) {
			t.Fatalf("lost provenance %q: %s", want, review.OverallMarkdown)
		}
	}
	if strings.Contains(review.OverallMarkdown, "opus-medium") || strings.Contains(review.OverallMarkdown, "Opus *medium*") {
		t.Fatalf("published opaque id or unescaped label: %s", review.OverallMarkdown)
	}
	if strings.Count(review.OverallMarkdown, comment) != 1 {
		t.Fatal("duplicate finding published twice")
	}
}
