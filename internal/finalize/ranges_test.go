package finalize

import (
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func TestScopePreservesNativeTextAndFitsMaximumBody(t *testing.T) {
	m := prepare.Manifest{Admission: &reviewprogress.Admission{}, SelectedReviewers: []string{"codex", "claude", "antigravity", "grok"}, ReviewRange: &prepare.ReviewRange{Scope: "incremental", BaseCommit: strings.Repeat("a", 40), Reason: "changes since successful review"}}
	body := strings.Repeat("x", normalize.MaxOverallMarkdownBytes)
	r, err := Render("abcdefghijklmnop", strings.Repeat("b", 40), normalize.Review{OverallMarkdown: body, Event: normalize.EventApprove}, m)
	if err != nil {
		t.Fatal(err)
	}
	if r.Event != "COMMENT" || !strings.Contains(r.Body, body) || !strings.Contains(r.Body, "Earlier findings are not reassessed or resolved") || !strings.Contains(r.Body, "incremental review") ||
		!strings.Contains(r.Body, "advances when any one reviewer succeeds, so a reviewer that failed or was added since then does not separately review the earlier changes") {
		t.Fatal("publication changed native text or omitted advisory scope")
	}
	if len(r.Body) > normalize.GitHubReviewBodyLimit || !HasExactMarker(r.Body, MarkerLine("abcdefghijklmnop")) {
		t.Fatal("scope violated publication envelope")
	}
}

func TestFullAdmittedReviewDoesNotClaimIncrementalScope(t *testing.T) {
	head := strings.Repeat("b", 40)
	base := strings.Repeat("a", 40)
	m := prepare.Manifest{
		Admission:         &reviewprogress.Admission{},
		SelectedReviewers: []string{"codex", "claude"},
		ReviewRange:       &prepare.ReviewRange{Scope: "full", BaseCommit: base, Reason: "no successful review"},
	}
	r, err := Render("abcdefghijklmnop", head, normalize.Review{OverallMarkdown: "Looks good.", Event: normalize.EventApprove}, m)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Body, "full review") || strings.Contains(r.Body, "Earlier findings are not reassessed") {
		t.Fatalf("full review mislabeled as incremental: %s", r.Body)
	}
	if !strings.Contains(r.Body, "range selected before this run: no successful review") || !strings.Contains(r.Body, "Looks good.") {
		t.Fatalf("historical range reason confused with current review outcome: %s", r.Body)
	}
}

func TestScopeIsCommonAcrossConfiguredReviewers(t *testing.T) {
	head := strings.Repeat("b", 40)
	base := strings.Repeat("a", 40)
	id := "reviewer-00000000-0000-4000-8000-000000000001"
	snapshot := reviewsettings.Snapshot{Revision: 1, RepositoryID: 1, Settings: reviewsettings.Settings{Instances: []reviewsettings.Instance{{ID: id, Label: "Opus comparison", Provider: "claude", Reviewer: reviewsettings.Reviewer{Enabled: true, Selection: reviewsettings.Selection{Model: "opus", Reasoning: "high", ReviewIntensity: "medium"}}}}}}
	m := prepare.Manifest{
		Admission:         &reviewprogress.Admission{},
		SelectedReviewers: []string{id},
		Settings:          &snapshot,
		ReviewRange:       &prepare.ReviewRange{Scope: "full", BaseCommit: base, Reason: "no successful review"},
	}
	r, err := Render("abcdefghijklmnop", head, normalize.Review{OverallMarkdown: "Looks good.", Event: normalize.EventApprove}, m)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Body, "full review") || strings.Contains(r.Body, id) {
		t.Fatalf("published opaque id: %s", r.Body)
	}
}
