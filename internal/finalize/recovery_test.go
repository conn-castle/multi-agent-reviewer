package finalize

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
)

func TestLostDraftOrThreadResponseRebuildsOnlyUnpublishedReview(t *testing.T) {
	for _, failure := range []string{"create-lost", "thread-lost"} {
		t.Run(failure, func(t *testing.T) {
			gh := newPublicationGitHub(t)
			rendered, err := Render("abcdefghijklmnop", "acme", "widget", strings.Repeat("b", 40), strings.Repeat("a", 40), normalize.Review{
				OverallMarkdown: "Review", Event: normalize.EventComment,
				FileComments: []normalize.FileComment{{Path: "file.go", Line: 149, Side: normalize.SideRight, Body: "Finding"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			gh.allow(rendered.FileComments)
			gh.failKind = failure
			if _, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered); err == nil {
				t.Fatal("lost response reported success")
			}
			if len(gh.pending()) != 1 || gh.submits != 0 {
				t.Fatal("partial review was not retained unpublished")
			}
			gh.failKind = ""
			pub, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered)
			if err != nil {
				t.Fatal(err)
			}
			if pub.ReviewID != 2 || gh.deletes != 1 || len(gh.pending()) != 0 || len(gh.submitted()) != 1 || len(gh.comments) != 1 {
				t.Fatalf("unexpected recovered state: %+v", gh.counts())
			}
		})
	}
}

func TestPublicationDeadlineInterruptsPacingWithoutSubmitting(t *testing.T) {
	gh := newPublicationGitHub(t)
	head := strings.Repeat("b", 40)
	gh.setBlob(head, "file.go", []byte("x\n"))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := gh.publisher().Create(ctx, "acme", "widget", 3, ReviewRequest{
		CommitID: head, Body: "Review\n\n" + MarkerLine("abcdefghijklmnop"), Event: "COMMENT",
		FileComments: []FileComment{{Path: "file.go", Body: "Finding", Commit: head, Line: 1}},
	})
	if !errors.Is(err, context.DeadlineExceeded) || gh.creates != 1 || gh.threads != 0 || gh.submits != 0 || len(gh.pending()) != 1 {
		t.Fatalf("deadline did not preserve an unpublished draft: err=%v counts=%v", err, gh.counts())
	}
}

func TestArbitraryLastLineCannotAuthorizeDraftDeletion(t *testing.T) {
	gh := newPublicationGitHub(t)
	_, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, ReviewRequest{
		CommitID: strings.Repeat("b", 40), Body: "Human draft", Event: "COMMENT",
		FileComments: []FileComment{{Path: "file.go", Body: "Finding"}},
	})
	if err == nil || gh.creates != 0 || gh.deletes != 0 {
		t.Fatalf("invalid marker accepted: err=%v counts=%v", err, gh.counts())
	}
}
