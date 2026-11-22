package normalize

import (
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// An inline body may begin with one hidden attribution line naming the
// normalization attempt the body belongs to and every finding the comment
// stands for:
//
//	<!-- mar-review-comment n="<attempt id>" f="<finding id>[ <finding id>...]" -->
//
// followed by a newline. Finding IDs are distinct and separated by one space.
// This release only accepts the line; nothing writes it yet. It counts toward
// the body's existing size limit like any other content.
const (
	commentLinePrefix   = MarkerSentinel + `-comment n="`
	commentLineFindings = `" f="`
	commentLineSuffix   = `" -->`
	// MaxCommentLineBytes bounds the line, its newline included: 89 finding
	// IDs of the maximum 90 bytes, or several hundred of a typical 20.
	MaxCommentLineBytes = 8192
)

// Attribution is what a reader already holds about the normalization attempt
// whose output it validates. The zero value knows no attempt and accepts no
// attribution line, as before this grammar existed.
type Attribution struct {
	AttemptID string
	// IsFinding reports whether an ID is a finding of that attempt. It is nil
	// when the reader does not already hold the attempt's findings; the line's
	// finding IDs are then checked only for form.
	IsFinding func(id string) bool
}

// CommentLine is one parsed attribution line.
type CommentLine struct {
	AttemptID string
	Findings  []string
}

// SplitCommentLine parses the attribution line at the start of an inline
// body. It returns the line and the content after its newline; ok is false,
// and content is the body unchanged, when the body does not begin with one
// well-formed line.
func SplitCommentLine(body string) (line CommentLine, content string, ok bool) {
	first, rest, found := strings.Cut(body, "\n")
	if !found || len(first)+1 > MaxCommentLineBytes {
		return CommentLine{}, body, false
	}
	inner, prefixed := strings.CutPrefix(first, commentLinePrefix)
	inner, suffixed := strings.CutSuffix(inner, commentLineSuffix)
	attempt, ids, separated := strings.Cut(inner, commentLineFindings)
	if !prefixed || !suffixed || !separated || !artifacts.ValidID(attempt) {
		return CommentLine{}, body, false
	}
	findings := strings.Split(ids, " ")
	seen := make(map[string]bool, len(findings))
	for _, id := range findings {
		if !validFindingID(id) || seen[id] {
			return CommentLine{}, body, false
		}
		seen[id] = true
	}
	return CommentLine{AttemptID: attempt, Findings: findings}, rest, true
}

// validFindingID accepts the identity extraction mints: a reviewer key,
// "-entry-" and a positive entry number (at most 90 bytes).
func validFindingID(id string) bool {
	i := strings.LastIndex(id, "-"+entryIDPrefix)
	if i < 1 || !reviewsettings.ValidInstanceID(id[:i]) {
		return false
	}
	_, ok := entryNumber(id[i+1:])
	return ok
}

// ContainsReservedText reports whether a review carries the reserved marker
// prefix anywhere other than one accepted attribution line: the first line of
// an inline body, naming a's attempt and, where a holds them, findings of that
// attempt, followed by content that is not blank. The overall Markdown never
// carries it.
func ContainsReservedText(review Review, a Attribution) bool {
	if strings.Contains(review.OverallMarkdown, MarkerSentinel) {
		return true
	}
	for _, comment := range review.InlineComments {
		if !acceptedBody(comment.Body, a) {
			return true
		}
	}
	return false
}

// CommentContent returns an inline body without its attribution line, as
// GitHub displays it. A body without the line is returned unchanged.
func CommentContent(body string) string {
	_, content, _ := SplitCommentLine(body)
	return content
}

// acceptedBody reports whether an inline body carries the reserved prefix
// only in one attribution line that a accepts.
func acceptedBody(body string, a Attribution) bool {
	if !strings.HasPrefix(body, commentLinePrefix) {
		return !strings.Contains(body, MarkerSentinel)
	}
	line, content, ok := SplitCommentLine(body)
	if !ok || line.AttemptID != a.AttemptID || strings.TrimSpace(content) == "" || strings.Contains(content, MarkerSentinel) {
		return false
	}
	for _, id := range line.Findings {
		if a.IsFinding != nil && !a.IsFinding(id) {
			return false
		}
	}
	return true
}
