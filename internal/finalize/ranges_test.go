package finalize

import (
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"strings"
	"testing"
)

func TestScopePreservesNativeTextAndFitsMaximumBody(t *testing.T) {
	m := prepare.Manifest{Admission: &reviewprogress.Admission{}, SelectedProviders: []string{"codex", "claude", "antigravity", "grok"}, ReviewRanges: map[string]prepare.ReviewRange{}}
	for _, p := range m.SelectedProviders {
		m.ReviewRanges[p] = prepare.ReviewRange{Scope: "incremental", BaseCommit: strings.Repeat("a", 40), Reason: "changes since successful provider review"}
	}
	body := strings.Repeat("x", normalize.MaxOverallMarkdownBytes)
	r, err := Render("abcdefghijklmnop", strings.Repeat("b", 40), normalize.Review{OverallMarkdown: body, Event: normalize.EventApprove}, m)
	if err != nil {
		t.Fatal(err)
	}
	if r.Event != "COMMENT" || !strings.Contains(r.Body, body) || !strings.Contains(r.Body, "Earlier findings are not reassessed or resolved") || !strings.Contains(r.Body, "antigravity: incremental") {
		t.Fatal("publication changed native text or omitted advisory scope")
	}
	if len(r.Body) > normalize.GitHubReviewBodyLimit || !HasExactMarker(r.Body, MarkerLine("abcdefghijklmnop")) {
		t.Fatal("scope violated publication envelope")
	}
}
