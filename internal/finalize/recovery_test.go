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

func TestFinalizeRecoversCreateWhoseResponseWasLost(t *testing.T) {
	fx := newFixture(t)
	db := NewMemoryDB()
	gh := newPublicationGitHub(t)
	gh.failKind = "create-lost"
	deps := Deps{Store: fx.store, DB: db, Publisher: gh.publisher()}
	if _, err := Run(context.Background(), fx.request(true), deps); err == nil {
		t.Fatal("lost create response must report failure")
	}
	if gh.creates != 1 || len(db.Runs) != 0 {
		t.Fatalf("creates=%d recorded runs=%d", gh.creates, len(db.Runs))
	}
	result, err := Run(context.Background(), fx.request(true), deps)
	if err != nil || !result.Reused || result.Created || gh.creates != 1 || len(db.Runs) != 1 {
		t.Fatalf("result=%+v err=%v creates=%d recorded runs=%d", result, err, gh.creates, len(db.Runs))
	}
}
