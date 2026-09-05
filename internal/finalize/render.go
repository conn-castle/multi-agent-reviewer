package finalize

import (
	"net/url"
	"strconv"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
)

// ReviewRequest is the GitHub create-review payload and the preview body source.
type ReviewRequest struct {
	CommitID     string          `json:"commit_id"`
	Body         string          `json:"body"`
	Event        string          `json:"event"`
	Comments     []ReviewComment `json:"comments"`
	FileComments []FileComment   `json:"-"`
}

// ReviewComment is one GitHub inline review comment.
type ReviewComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side"`
	Body string `json:"body"`
}

// FileComment is one rendered file-level review thread.
type FileComment struct {
	Path   string
	Body   string
	Commit string
	Line   int
}

// MarkerLine is the exact final body line used for publication recovery.
func MarkerLine(runID string) string {
	return `<!-- mar-review run="` + runID + `" -->`
}

// Render builds the GitHub review request. Preview must use this same struct.
func Render(runID, owner, repo, headCommit, mergeBase string, review normalize.Review) (ReviewRequest, error) {
	if normalize.ContainsMarkerSentinel(review) {
		return ReviewRequest{}, fail("render", "normalized output contains the publication marker sentinel")
	}
	if !validRepoSegment(owner) || !validRepoSegment(repo) {
		return ReviewRequest{}, fail("render", "repository identity is invalid")
	}
	if !validCommit(headCommit) || !validCommit(mergeBase) {
		return ReviewRequest{}, fail("render", "review commits are invalid")
	}
	marker := MarkerLine(runID)
	heading := "# Multi-agent review"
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
	fileComments := make([]FileComment, 0, len(review.FileComments))
	for _, comment := range review.FileComments {
		rendered, err := renderFileComment(owner, repo, headCommit, mergeBase, comment)
		if err != nil {
			return ReviewRequest{}, err
		}
		fileComments = append(fileComments, rendered)
	}
	return ReviewRequest{
		CommitID:     headCommit,
		Body:         body,
		Event:        string(review.Event),
		Comments:     comments,
		FileComments: fileComments,
	}, nil
}

func renderFileComment(owner, repo, head, mergeBase string, comment normalize.FileComment) (FileComment, error) {
	commit := head
	if comment.Side == normalize.SideLeft {
		commit = mergeBase
	}
	link, err := LinePermalink(owner, repo, commit, comment.Path, comment.Line)
	if err != nil {
		return FileComment{}, err
	}
	body := strings.TrimRight(comment.Body, "\n") + "\n\n" + link
	if len(body) > normalize.MaxInlineBodyBytes {
		return FileComment{}, fail("render", "rendered file comment exceeds the GitHub body limit")
	}
	return FileComment{Path: comment.Path, Body: body, Commit: commit, Line: comment.Line}, nil
}

// LinePermalink is the exact-commit blob URL for one preserved file line.
func LinePermalink(owner, repo, commit, path string, line int) (string, error) {
	if !validRepoSegment(owner) || !validRepoSegment(repo) {
		return "", fail("render", "repository identity is invalid")
	}
	if !validCommit(commit) {
		return "", fail("render", "review commits are invalid")
	}
	if path == "" || line < 1 {
		return "", fail("render", "file comment location is invalid")
	}
	return "https://github.com/" + owner + "/" + repo + "/blob/" + commit + "/" + escapeBlobPath(path) + "#L" + strconv.Itoa(line), nil
}

func escapeBlobPath(path string) string {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

func validRepoSegment(value string) bool {
	return value != "" && !strings.Contains(value, "/") && !strings.ContainsAny(value, " \t\r\n")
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
