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
	owner, name, head := strings.Repeat("o", 39), strings.Repeat("r", 100), strings.Repeat("b", 40)
	m := prepare.Manifest{Repository: prepare.RepositoryIdentity{Owner: owner, Name: name}, HeadCommit: head, ChangedLFSOmitted: 7, Admission: &reviewprogress.Admission{}, SelectedReviewers: []string{"codex", "claude", "antigravity", "grok"}, ReviewRange: &prepare.ReviewRange{Scope: "incremental", BaseCommit: strings.Repeat("a", 40), Reason: "changes since successful review"}, ChangedLFSPaths: slices.Repeat([]string{"assets/sound.wav"}, 5000)}
	body := strings.Repeat("x", findings.MaxOverallMarkdownBytes)
	r, err := Render("abcdefghijklmnop", head, findings.Review{OverallMarkdown: body, Event: findings.EventComment}, m)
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
	listed := strings.Count(r.Body, "- `assets/sound.wav`\n")
	if listed == 0 || !strings.Contains(r.Body, fmt.Sprintf("- %d more not listed here", 5007-listed)) ||
		!strings.Contains(r.Body, "https://github.com/"+owner+"/"+name+"/compare/"+m.ReviewRange.BaseCommit+"..."+head+")") {
		t.Fatalf("%d LFS assets listed without locating the rest in the incremental range", listed)
	}
}

func TestCleanReviewDisclosesChangedLFSAssets(t *testing.T) {
	const clean = "1 of 1 reviewer completed. No findings were reported."
	hostile := "a`\n" + MarkerLine("ponmlkjihgfedcba")
	for _, paths := range [][]string{nil, {"assets/sound.wav", hostile}} {
		r, err := Render("abcdefghijklmnop", strings.Repeat("b", 40), findings.Review{OverallMarkdown: clean, Event: findings.EventComment}, prepare.Manifest{ChangedLFSPaths: paths})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(r.Body, clean) || strings.Contains(r.Body, "Git LFS") != (paths != nil) {
			t.Fatalf("LFS paths %q: %s", paths, r.Body)
		}
		for _, want := range []string{"contents were not reviewed", "only the Git pointer", "Changed Git LFS files: 2", "- `assets/sound.wav`\n", "- `` \"a`\\n<!-- mar-review"} {
			if paths != nil && !strings.Contains(r.Body, want) {
				t.Fatalf("disclosure lacks %q: %s", want, r.Body)
			}
		}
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
	r, err := Render("abcdefghijklmnop", head, findings.Review{OverallMarkdown: "Looks good.", Event: findings.EventComment}, m)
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
	r, err := Render("abcdefghijklmnop", head, findings.Review{OverallMarkdown: "Looks good.", Event: findings.EventComment}, m)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Body, "full review") || strings.Contains(r.Body, id) {
		t.Fatalf("published opaque id: %s", r.Body)
	}
}
