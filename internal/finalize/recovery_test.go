package finalize

import (
	"context"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
)

func TestSubmittedReviewIsRecoveredByMarker(t *testing.T) {
	gh := newPublicationGitHub(t)
	rendered, err := Render("abcdefghijklmnop", strings.Repeat("b", 40), normalize.Review{
		OverallMarkdown: "Review", Event: normalize.EventComment,
		InlineComments: []normalize.InlineComment{{Path: "README", Line: 1, Side: normalize.SideRight, Body: "Finding"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	created, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered)
	if err != nil {
		t.Fatal(err)
	}
	found, err := gh.publisher().FindMarker(context.Background(), "acme", "widget", 3, MarkerLine("abcdefghijklmnop"))
	if err != nil || found == nil || found.ReviewID != created.ReviewID || found.Commit != rendered.CommitID {
		t.Fatalf("submitted review was not recovered: %v %+v", err, found)
	}
}
