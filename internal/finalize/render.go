package finalize

import (
	"fmt"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
)

// ReviewRequest is the GitHub create-review payload and the preview body source.
type ReviewRequest struct {
	CommitID string          `json:"commit_id"`
	Body     string          `json:"body"`
	Event    string          `json:"event"`
	Comments []ReviewComment `json:"comments"`
}

// ReviewComment is one GitHub inline review comment.
type ReviewComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side"`
	Body string `json:"body"`
}

// MarkerLine is the exact final body line used for publication recovery.
func MarkerLine(runID string) string {
	return `<!-- mar-review run="` + runID + `" -->`
}

// Render builds the GitHub review request. Preview must use this same struct.
func Render(runID, headCommit string, review normalize.Review, manifests ...prepare.Manifest) (ReviewRequest, error) {
	if normalize.ContainsMarkerSentinel(review) {
		return ReviewRequest{}, fail("render", "normalized output contains the publication marker sentinel")
	}
	if !validCommit(headCommit) {
		return ReviewRequest{}, fail("render", "review commit is invalid")
	}
	marker := MarkerLine(runID)
	heading := "# Multi-agent review"
	overall := strings.TrimRight(review.OverallMarkdown, "\n")
	if len(manifests) > 0 && manifests[0].Admission != nil {
		m := manifests[0]
		var scope strings.Builder
		for _, p := range m.ReviewerIDs() {
			r := m.ReviewRanges[p]
			fmt.Fprintf(&scope, "- %s: %s review `%s...%s` (%s).\n", normalize.EscapeMarkdown(m.ReviewerDisplay(p)), r.Scope, r.BaseCommit, headCommit, r.Reason)
		}
		if prepare.HasIncrementalRange(m.ReviewerIDs(), m.ReviewRanges) {
			scope.WriteString("\nIncremental reviews cover only those changes. Earlier findings are not reassessed or resolved by a clean incremental review.\n\n")
		} else if scope.Len() > 0 {
			scope.WriteString("\n")
		}
		overall = scope.String() + overall
	}
	body := heading + "\n\n" + overall + "\n\n" + marker
	if len(body) > normalize.GitHubReviewBodyLimit {
		return ReviewRequest{}, fail("render", "rendered review exceeds the GitHub body limit")
	}
	if !HasExactMarker(body, marker) {
		return ReviewRequest{}, fail("render", "rendered review marker is invalid")
	}
	comments := make([]ReviewComment, 0, len(review.InlineComments))
	for _, comment := range review.InlineComments {
		comments = append(comments, ReviewComment{
			Path: comment.Path,
			Line: comment.Line,
			Side: string(comment.Side),
			Body: comment.Body,
		})
	}
	return ReviewRequest{
		CommitID: headCommit,
		Body:     body,
		// Publication is advisory even when replaying older normalized verdicts.
		Event:    string(normalize.EventComment),
		Comments: comments,
	}, nil
}

// HasExactMarker reports whether marker is the exact final body line.
func HasExactMarker(body, marker string) bool {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	body = strings.TrimRight(body, "\n")
	if body == "" {
		return false
	}
	lines := strings.Split(body, "\n")
	return lines[len(lines)-1] == marker
}

func publicationReserveOK() bool {
	heading := "# Multi-agent review\n\n"
	worstMarker := MarkerLine("zzzzzzzzzzzzzzzz")
	return len(heading)+len("\n\n")+len(worstMarker) <= normalize.PublicationReserveBytes
}
