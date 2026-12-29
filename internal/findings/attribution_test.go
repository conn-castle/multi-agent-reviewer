package findings

import (
	"fmt"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

const (
	testAttempt = "aggregatenorm000"
	testContent = "**Codex · gpt (primary)**\n\nOn the hunk."
)

func testLine(attempt string, findings ...string) string {
	return `<!-- mar-review-comment n="` + attempt + `" f="` + strings.Join(findings, " ") + `" -->`
}

// idsForLine returns distinct well-formed finding IDs whose line, newline
// included, is exactly total bytes.
func idsForLine(total int) []string {
	ids := []string{}
	for {
		separator := 0
		if len(ids) > 0 {
			separator = 1
		}
		if remaining := total - len(testLine(testAttempt, ids...)) - 1 - separator; remaining <= 72 {
			// A reviewer key of remaining-8 bytes and "-entry-1".
			return append(ids, "p"+strings.Repeat("x", remaining-9)+"-entry-1")
		}
		ids = append(ids, fmt.Sprintf("codex-entry-%d", len(ids)+1))
	}
}

func testAttribution() Attribution {
	known := map[string]bool{"codex-entry-1": true, "claude-entry-2": true}
	return Attribution{AttemptID: testAttempt, IsFinding: func(id string) bool { return known[id] }}
}

// storedOutput is canonical consolidated output with one inline comment.
func storedOutput(t *testing.T, overall, body string) []byte {
	t.Helper()
	raw, err := encodeReview(Review{OverallMarkdown: overall, Event: EventComment,
		InlineComments: []InlineComment{{Body: body, Path: "README", Line: 1, Side: SideRight}}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// sentinelMessage is main's failure for stored output carrying the reserved
// prefix (classified invalid_output), recorded from main.
const sentinelMessage = "normalizer output: invalid_output: consolidated output contains the publication marker sentinel"

func TestRevalidateAcceptsOneAttributionLine(t *testing.T) {
	// The limit is written out so a changed production limit fails here.
	long := idsForLine(8192)
	if len(testLine(testAttempt, long...))+1 != 8192 {
		t.Fatalf("fixture line is %d bytes", len(testLine(testAttempt, long...))+1)
	}
	for name, tc := range map[string]struct {
		line string
		a    Attribution
	}{
		"one finding":                 {testLine(testAttempt, "codex-entry-1"), testAttribution()},
		"every finding it stands for": {testLine(testAttempt, "claude-entry-2", "codex-entry-1"), testAttribution()},
		"findings not held":           {testLine(testAttempt, "gemini-entry-77"), Attribution{AttemptID: testAttempt}},
		"at the length limit":         {testLine(testAttempt, long...), Attribution{AttemptID: testAttempt}},
	} {
		t.Run(name, func(t *testing.T) {
			body := tc.line + "\n" + testContent
			review, err := RevalidateAttempt(storedOutput(t, "Summary.", body), tc.a)
			if err != nil {
				t.Fatal(err)
			}
			if review.InlineComments[0].Body != body {
				t.Fatalf("body changed: %q", review.InlineComments[0].Body)
			}
			if CommentContent(body) != testContent {
				t.Fatalf("content: %q", CommentContent(body))
			}
		})
	}
}

// Every other use of the reserved prefix is rejected exactly as the prefix is
// rejected without the grammar.
func TestRevalidateRejectsEveryOtherReservedText(t *testing.T) {
	line := testLine(testAttempt, "codex-entry-1")
	overLimit := idsForLine(8193)
	known := testAttribution()
	for name, tc := range map[string]struct {
		overall, body string
		a             *Attribution
	}{
		"no newline":               {body: line},
		"CRLF":                     {body: line + "\r\n" + testContent},
		"no finding":               {body: testLine(testAttempt) + "\n" + testContent},
		"double space":             {body: testLine(testAttempt, "codex-entry-1", "", "claude-entry-2") + "\n" + testContent},
		"trailing space in f":      {body: testLine(testAttempt, "codex-entry-1", "") + "\n" + testContent},
		"repeated finding":         {body: testLine(testAttempt, "codex-entry-1", "codex-entry-1") + "\n" + testContent},
		"malformed finding":        {body: testLine(testAttempt, "codex-entry-01") + "\n" + testContent},
		"finding without entry":    {body: testLine(testAttempt, "codex-1") + "\n" + testContent},
		"reserved reviewer key":    {body: testLine(testAttempt, "synthesis-entry-1") + "\n" + testContent, a: &Attribution{AttemptID: testAttempt}},
		"malformed attempt":        {body: testLine("Aggregatenorm000", "codex-entry-1") + "\n" + testContent},
		"short attempt":            {body: testLine("aggregatenorm00", "codex-entry-1") + "\n" + testContent},
		"extra attribute":          {body: strings.Replace(line, `" -->`, `" x="y" -->`, 1) + "\n" + testContent},
		"no space before close":    {body: strings.Replace(line, `" -->`, `"-->`, 1) + "\n" + testContent},
		"indented":                 {body: " " + line + "\n" + testContent},
		"nothing after the line":   {body: line + "\n"},
		"blank after the line":     {body: line + "\n\n  \n"},
		"after content":            {body: testContent + "\n" + line + "\n"},
		"after a blank first line": {body: "\n" + line + "\n" + testContent},
		"repeated line":            {body: line + "\n" + line + "\n" + testContent},
		"reserved text later":      {body: line + "\n" + testContent + "\n" + MarkerSentinel + " -->"},
		"over the length limit":    {body: testLine(testAttempt, overLimit...) + "\n" + testContent, a: &Attribution{AttemptID: testAttempt}},
		"another attempt":          {body: testLine("otherattempt0000", "codex-entry-1") + "\n" + testContent},
		"unknown finding":          {body: testLine(testAttempt, "codex-entry-2") + "\n" + testContent, a: &known},
		"one unknown finding":      {body: testLine(testAttempt, "codex-entry-1", "codex-entry-2") + "\n" + testContent, a: &known},
		"no attempt known":         {body: line + "\n" + testContent, a: &Attribution{}},
		"line in the summary":      {overall: line + "\nSummary.", body: testContent},
		"line in summary and body": {overall: "Summary.\n\n" + line, body: line + "\n" + testContent},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.overall == "" {
				tc.overall = "Summary."
			}
			// Every finding is known unless the case is about findings, so
			// each case fails only for its own reason.
			a := Attribution{AttemptID: testAttempt, IsFinding: func(string) bool { return true }}
			if tc.a != nil {
				a = *tc.a
			}
			_, err := RevalidateAttempt(storedOutput(t, tc.overall, tc.body), a)
			if err == nil || reviewer.Classify(err) != reviewer.InvalidOutput || reviewer.FailureMessage(err) != sentinelMessage {
				t.Fatalf("err=%v, want %s %q", err, reviewer.InvalidOutput, sentinelMessage)
			}
		})
	}
	// Without an attempt, RevalidateAttempt keeps main's rule: no reserved text.
	if _, err := RevalidateAttempt(storedOutput(t, "Summary.", line+"\n"+testContent), Attribution{}); err == nil || reviewer.FailureMessage(err) != sentinelMessage {
		t.Fatalf("RevalidateAttempt accepted an attribution line: %v", err)
	}
}

// Output without the line is accepted or rejected exactly as main accepts or
// rejects it (recorded from main), whatever attempt the reader holds.
func TestRevalidateWithoutTheLineIsUnchanged(t *testing.T) {
	for body, want := range map[string]string{
		testContent:                          "",
		"plain":                              "",
		"<!-- an ordinary comment -->\nbody": "",
		"<!-- mar-revie\nw -->":              "",
		"x " + MarkerSentinel + "-comment n=\"aggregatenorm000\" f=\"codex-entry-1\" -->": sentinelMessage,
		MarkerSentinel + " run=\"abcdefghijklmnop\" -->\nbody":                            sentinelMessage,
		"Body " + MarkerSentinel + " -->":                                                 sentinelMessage,
		"   ":                                                                             "normalizer output: invalid_output: inline comment body is required",
	} {
		raw := storedOutput(t, "Summary.", body)
		_, plain := RevalidateAttempt(raw, Attribution{})
		_, held := RevalidateAttempt(raw, testAttribution())
		for _, err := range []error{plain, held} {
			if err == nil && want != "" {
				t.Fatalf("%q accepted, want %q", body, want)
			}
			if err != nil && (reviewer.FailureMessage(err) != want || reviewer.Classify(err) != reviewer.InvalidOutput) {
				t.Fatalf("%q: %v, want %q", body, err, want)
			}
		}
	}
}

// Wherever the line is accepted, GitHub's Markdown shows only the content: the
// line is an HTML block of its own and no following content joins it.
func TestAcceptedLineNeverRenders(t *testing.T) {
	line := testLine(testAttempt, "codex-entry-1")
	for _, content := range []string{testContent, "```go\nfunc open() {", "<!-- never closed", "===", "    indented", "> quote", "<pre>\nx", "- item"} {
		body := line + "\n" + content
		if _, err := RevalidateAttempt(storedOutput(t, "Summary.", body), testAttribution()); err != nil {
			t.Fatal(err)
		}
		source := []byte(body)
		doc := goldmark.DefaultParser().Parse(text.NewReader(source))
		first, ok := doc.FirstChild().(*ast.HTMLBlock)
		if !ok || first.HTMLBlockType != ast.HTMLBlockType2 || first.Lines().Len() != 1 {
			t.Fatalf("line is not a hidden block of its own before %q", content)
		}
		if segment := first.Lines().At(0); strings.TrimSpace(string(segment.Value(source))) != line {
			t.Fatalf("line is not a hidden block of its own before %q", content)
		}
	}
}
