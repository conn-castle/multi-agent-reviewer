package reviewpr

import (
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

// The preview shows an inline body as GitHub does: without its attribution
// line. The line is accepted only for the preview's own attempt and the
// verified findings of the run's Normalize results.
func TestPreviewShowsBodiesWithoutTheirAttributionLine(t *testing.T) {
	const attempt = "aggregatenorm000"
	head := strings.Repeat("b", 40)
	// Main's preview of the same review with the plain body "On the hunk.",
	// recorded from main.
	const want = "multi-agent review preview\nevent: COMMENT\noverall:\n# Multi-agent review\n\nSummary.\n\n" +
		"<!-- mar-review run=\"abcdefghijklmnop\" -->\ninline comments:\n1. \"README\" RIGHT:1\nOn the hunk."
	attempts := []ProviderAttempt{
		{Normalization: stage.NormalizationResult{Findings: []findings.SourceFinding{{ID: "codex-entry-1"}, {ID: "codex-entry-2"}}}},
		{Normalization: stage.NormalizationResult{Findings: []findings.SourceFinding{{ID: "claude-entry-1"}}}},
		{},
	}
	preview := func(line string) string {
		review := findings.Review{OverallMarkdown: "Summary.", Event: findings.EventComment, InlineComments: []findings.InlineComment{
			{Body: line + "\nOn the hunk.", Path: "README", Line: 1, Side: findings.SideRight},
		}}
		return previewOrReason("abcdefghijklmnop", previewAttribution(attempt, attempts), head, review)
	}
	for _, findings := range []string{"codex-entry-1", "claude-entry-1 codex-entry-2"} {
		if got := preview(`<!-- mar-review-comment n="` + attempt + `" f="` + findings + `" -->`); got != want {
			t.Fatalf("preview for %q:\n%s\nwant:\n%s", findings, got, want)
		}
	}
	// Main's reason for a body carrying the reserved prefix, recorded from main.
	const rejected = "preview unavailable: publish render: consolidated output contains the publication marker sentinel"
	for name, line := range map[string]string{
		"another attempt":     `<!-- mar-review-comment n="otherattempt0000" f="codex-entry-1" -->`,
		"unknown finding":     `<!-- mar-review-comment n="` + attempt + `" f="codex-entry-3" -->`,
		"one unknown finding": `<!-- mar-review-comment n="` + attempt + `" f="codex-entry-1 gemini-entry-1" -->`,
	} {
		if got := preview(line); got != rejected {
			t.Fatalf("%s: %s", name, got)
		}
	}
}
