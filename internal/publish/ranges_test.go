package publish

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func TestScopePreservesNativeTextAndFitsMaximumBody(t *testing.T) {
	m := prepare.Manifest{Admission: &reviewprogress.Admission{}, SelectedReviewers: []string{"codex", "claude", "antigravity", "grok"}, ReviewRange: &prepare.ReviewRange{Scope: "incremental", BaseCommit: strings.Repeat("a", 40), Reason: "changes since successful review"}}
	m.Repository = prepare.RepositoryIdentity{Owner: strings.Repeat("o", 39), Name: strings.Repeat("r", 100)}
	m.HeadCommit = strings.Repeat("b", 40)
	m.ChangedLFSPaths, m.ChangedLFSOmitted = slices.Repeat([]string{`"assets/sound.wav"`}, 100), 7
	body := strings.Repeat("x", findings.MaxOverallMarkdownBytes)
	r, err := RenderAttempt("abcdefghijklmnop", m.HeadCommit, findings.Attribution{}, findings.Review{OverallMarkdown: body, Event: findings.EventComment}, m)
	if err != nil {
		t.Fatal(err)
	}
	if r.Event != "COMMENT" || !strings.Contains(r.Body, body) || !strings.Contains(r.Body, "Earlier findings are not reassessed or resolved") || !strings.Contains(r.Body, "incremental review") ||
		!strings.Contains(r.Body, "advances when any one reviewer succeeds, so a reviewer that failed or was added since then does not separately review the earlier changes") {
		t.Fatal("publication changed native text or omitted advisory scope")
	}
	if len(r.Body) > findings.GitHubReviewBodyLimit || !HasExactMarker(r.Body, MarkerLine("abcdefghijklmnop")) {
		t.Fatal("scope violated publication envelope")
	}
	listed := strings.Count(r.Body, "    \"assets/sound.wav\"\n")
	if listed == 0 || !strings.Contains(r.Body, fmt.Sprintf("\n%d omitted", 107-listed)) ||
		!strings.Contains(r.Body, "https://github.com/"+m.Repository.Owner+"/"+m.Repository.Name+"/compare/"+m.ReviewRange.BaseCommit+"..."+m.HeadCommit+")") {
		t.Fatalf("%d LFS assets listed without locating the rest in the incremental range", listed)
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
	r, err := RenderAttempt("abcdefghijklmnop", head, findings.Attribution{}, findings.Review{OverallMarkdown: "Looks good.", Event: findings.EventComment}, m)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Body, "full review") || strings.Contains(r.Body, "Earlier findings are not reassessed") || strings.Contains(r.Body, "Git LFS") {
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
	r, err := RenderAttempt("abcdefghijklmnop", head, findings.Attribution{}, findings.Review{OverallMarkdown: "Looks good.", Event: findings.EventComment}, m)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Body, "full review") || strings.Contains(r.Body, id) {
		t.Fatalf("published opaque id: %s", r.Body)
	}
}
