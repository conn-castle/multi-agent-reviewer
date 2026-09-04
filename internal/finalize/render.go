package finalize

import (
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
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
func MarkerLine(runID, provider string) string {
	return `<!-- mar-review run="` + runID + `" provider="` + provider + `" -->`
}

// ProviderTitle is the human provider label used at the start of the body.
func ProviderTitle(provider string) string {
	switch provider {
	case "codex":
		return "Codex"
	case "claude":
		return "Claude"
	case "antigravity":
		return "Antigravity"
	case "grok":
		return "Grok"
	default:
		return provider
	}
}

// Render builds the GitHub review request. Preview must use this same struct.
func Render(runID, provider, headCommit string, review normalize.Review) (ReviewRequest, error) {
	if normalize.ContainsMarkerSentinel(review) {
		return ReviewRequest{}, fail("render", "normalized output contains the publication marker sentinel")
	}
	marker := MarkerLine(runID, provider)
	heading := "# " + ProviderTitle(provider) + " review"
	overall := strings.TrimRight(review.OverallMarkdown, "\n")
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
		Event:    string(review.Event),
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
	worstHeading := "# Antigravity review\n\n"
	worstMarker := MarkerLine("zzzzzzzzzzzzzzzz", "antigravity")
	return len(worstHeading)+len("\n\n")+len(worstMarker) <= normalize.PublicationReserveBytes
}
