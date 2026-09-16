package normalize

import (
	"strings"
	"testing"
)

func TestIdenticalReviewerFindingsRemainDistinctAndAttributed(t *testing.T) {
	body := "The new path can lose persisted state."
	sources := []ProviderSource{
		{Provider: "claude", ReviewerID: "opus-low", Label: "Opus low", Model: "opus", Reasoning: "high", ReviewIntensity: "low", Body: []byte(body)},
		{Provider: "claude", ReviewerID: "opus-medium", Label: "Opus *medium*", Model: "opus", Reasoning: "high", ReviewIntensity: "medium", Body: []byte(body)},
	}
	if _, err := ComposeModelInput(sources, nil); err != nil {
		t.Fatal(err)
	}
	var all []SourceFinding
	for _, source := range sources {
		items, err := sourceFindings(source, []SourceSegment{{Text: body, Kind: "finding"}})
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, items...)
	}
	if all[0].ID == all[1].ID {
		t.Fatal("identical native bodies collided")
	}
	group := Grouping{Event: EventComment, OverallMarkdown: "Review complete.", Groups: []FindingGroup{{Members: []string{all[0].ID, all[1].ID}, Representative: all[1].ID, Rationale: "Same defect."}}}
	if err := validateGroups(all, group); err != nil {
		t.Fatal(err)
	}
	review, err := renderGroups(all, group, sources)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Opus \\*medium\\*", "Opus low", "high reasoning", "medium review", "low review", "Also found by", body} {
		if !strings.Contains(review.OverallMarkdown, want) {
			t.Fatalf("lost provenance %q: %s", want, review.OverallMarkdown)
		}
	}
	if strings.Contains(review.OverallMarkdown, "opus-medium") || strings.Contains(review.OverallMarkdown, "Opus *medium*") {
		t.Fatalf("published opaque id or unescaped label: %s", review.OverallMarkdown)
	}
	if strings.Count(review.OverallMarkdown, body) != 1 {
		t.Fatal("duplicate finding published twice")
	}
}
