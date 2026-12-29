package publish

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
)

// mainPayload is the review main posts for the fixture's stored output with
// the one inline body "On the hunk.", recorded from main.
const mainPayload = `{"commit_id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",` +
	`"body":"# Multi-agent review\n\n1 of 1 reviewer completed.\n\n\u003c!-- mar-review run=\"abcdefghijklmnop\" --\u003e",` +
	`"event":"COMMENT","comments":[{"path":"README","line":1,"side":"RIGHT","body":%s}]}`

// reservedRejection is main's publication error for stored output carrying
// the reserved prefix, recorded from main.
const reservedRejection = "publish verify: consolidated output failed canonical revalidation"

func attributionLine(attempt string, findings ...string) string {
	return `<!-- mar-review-comment n="` + attempt + `" f="` + strings.Join(findings, " ") + `" -->`
}

// storeInlineBody stores canonical consolidated output whose one inline
// comment has body, as consolidation encodes it.
func (fx *fixture) storeInlineBody(body string) {
	fx.t.Helper()
	review := findings.Review{OverallMarkdown: "1 of 1 reviewer completed.", Event: findings.EventComment,
		InlineComments: []findings.InlineComment{{Body: body, Path: "README", Line: 1, Side: findings.SideRight}}}
	raw, err := json.MarshalIndent(review, "", "  ")
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.replaceConsolidated(append(raw, '\n'))
}

// requirePosted asserts that publication posted exactly main's payload with
// the inline body body.
func requirePosted(t *testing.T, fx *fixture, body string) {
	t.Helper()
	_, pub, _, err := runFixture(fx)
	if err != nil {
		t.Fatal(err)
	}
	quoted, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(pub.LastCreate)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Replace(mainPayload, "%s", string(quoted), 1); pub.Creates != 1 || string(got) != want {
		t.Fatalf("posted %d reviews:\n%s\nwant:\n%s", pub.Creates, got, want)
	}
}

// A body that begins with an attribution line naming this attempt and its
// verified findings is posted byte for byte, in main's payload.
func TestPublishPostsAttributedBodyUnchanged(t *testing.T) {
	fx := newFixture(t)
	body := attributionLine(fx.normID, fixtureFindingID) + "\n**Codex · gpt (primary)**\n\nOn the hunk."
	fx.storeInlineBody(body)
	requirePosted(t, fx, body)
}

// Without the line, publication posts exactly what main posts.
func TestPublishWithoutAttributionLineIsMain(t *testing.T) {
	fx := newFixture(t)
	fx.storeInlineBody("On the hunk.")
	requirePosted(t, fx, "On the hunk.")
}

// Any other reserved text stops publication at verification, before GitHub,
// with main's error for the reserved prefix.
func TestPublishRejectsReservedTextOtherThanOneAttributionLine(t *testing.T) {
	line := attributionLine("aggregatenorm000", fixtureFindingID)
	for name, body := range map[string]string{
		"bare prefix":         "On the hunk. " + findings.MarkerSentinel + " -->",
		"another attempt":     attributionLine("otherattempt0000", fixtureFindingID) + "\nOn the hunk.",
		"unknown finding":     attributionLine("aggregatenorm000", "codex-entry-2") + "\nOn the hunk.",
		"one unknown finding": attributionLine("aggregatenorm000", fixtureFindingID, "codex-entry-2") + "\nOn the hunk.",
		"malformed":           strings.Replace(line, `" -->`, `"-->`, 1) + "\nOn the hunk.",
		"misplaced":           "On the hunk.\n" + line + "\n",
		"repeated":            line + "\n" + line + "\nOn the hunk.",
		"nothing after it":    line + "\n",
		"reserved text too":   line + "\nOn the hunk. " + findings.MarkerSentinel,
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t)
			fx.storeInlineBody(body)
			requireRejected(t, fx, reservedRejection)
			_, _, _, err := runFixture(fx)
			if err.Error() != reservedRejection {
				t.Fatalf("err=%v, want %s", err, reservedRejection)
			}
		})
	}
}

// Render keeps main's rule when it knows no attempt; with the attempt it
// accepts the line and leaves the body unchanged.
func TestRenderAcceptsTheLineOnlyForItsAttempt(t *testing.T) {
	body := attributionLine("aggregatenorm000", fixtureFindingID) + "\nOn the hunk."
	review := findings.Review{OverallMarkdown: "Summary.", Event: findings.EventComment,
		InlineComments: []findings.InlineComment{{Body: body, Path: "README", Line: 1, Side: findings.SideRight}}}
	head := strings.Repeat("b", 40)
	if _, err := RenderAttempt("abcdefghijklmnop", head, findings.Attribution{}, review); err == nil {
		t.Fatal("Render without an attempt accepted the line")
	}
	if _, err := RenderAttempt("abcdefghijklmnop", head, findings.Attribution{AttemptID: "otherattempt0000"}, review); err == nil {
		t.Fatal("another attempt's line was accepted")
	}
	rendered, err := RenderAttempt("abcdefghijklmnop", head, findings.Attribution{AttemptID: "aggregatenorm000"}, review)
	if err != nil || rendered.Comments[0].Body != body {
		t.Fatalf("rendered=%+v err=%v", rendered.Comments, err)
	}
}
