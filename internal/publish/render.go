package publish

import (
	"fmt"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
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
// It knows no consolidation attempt, so it accepts no attribution line.
func Render(runID, headCommit string, review findings.Review, manifests ...prepare.Manifest) (ReviewRequest, error) {
	return RenderAttempt(runID, headCommit, findings.Attribution{}, review, manifests...)
}

// RenderAttempt is Render for the output of the attempt a names: an inline
// body may begin with one attribution line that a accepts, and is posted
// unchanged.
func RenderAttempt(runID, headCommit string, a findings.Attribution, review findings.Review, manifests ...prepare.Manifest) (ReviewRequest, error) {
	if findings.ContainsReservedText(review, a) {
		return ReviewRequest{}, fail("render", "consolidated output contains the publication marker sentinel")
	}
	if !validCommit(headCommit) {
		return ReviewRequest{}, fail("render", "review commit is invalid")
	}
	marker := MarkerLine(runID)
	heading := "# Multi-agent review"
	overall := strings.TrimRight(review.OverallMarkdown, "\n")
	var scope strings.Builder
	if len(manifests) > 0 && manifests[0].Admission != nil {
		m := manifests[0]
		if r := m.ReviewRange; r != nil {
			fmt.Fprintf(&scope, "%s review `%s...%s` (range selected before this run: %s).\n", r.Scope, r.BaseCommit, headCommit, r.Reason)
		}
		if m.ReviewRange != nil && m.ReviewRange.Scope == "incremental" {
			scope.WriteString("\nIncremental reviews cover only those changes. Earlier findings are not reassessed or resolved by a clean incremental review. " + prepare.SharedCheckpointNote + "\n\n")
		} else if scope.Len() > 0 {
			scope.WriteString("\n")
		}
	}
	before, after := heading+"\n\n"+scope.String(), overall+"\n\n"+marker
	if len(manifests) > 0 {
		before += manifests[0].LFSNote(findings.GitHubReviewBodyLimit - len(before) - len(after))
	}
	body := before + after
	if len(body) > findings.GitHubReviewBodyLimit {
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
		Event:    string(findings.EventComment),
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
	return len(heading)+len("\n\n")+len(worstMarker) <= findings.PublicationReserveBytes
}
