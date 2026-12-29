package publish

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
)

func TestSubmittedReviewIsRecoveredByMarker(t *testing.T) {
	gh := newPublicationGitHub(t)
	rendered, err := RenderAttempt("abcdefghijklmnop", strings.Repeat("b", 40), findings.Attribution{}, findings.Review{
		OverallMarkdown: "Review", Event: findings.EventComment,
		InlineComments: []findings.InlineComment{{Path: "README", Line: 1, Side: findings.SideRight, Body: "Finding"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	created, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered, nil)
	if err != nil {
		t.Fatal(err)
	}
	found, err := gh.publisher().FindMarker(context.Background(), "acme", "widget", 3, MarkerLine("abcdefghijklmnop"))
	if err != nil || found == nil || found.ReviewID != created.ReviewID || found.Commit != rendered.CommitID {
		t.Fatalf("submitted review was not recovered: %v %+v", err, found)
	}
}

func TestPublishRecoversCreateWhoseResponseWasLost(t *testing.T) {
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

func TestPublishDoesNotPostAgainWhenAcceptedReviewHasDifferentAuthor(t *testing.T) {
	fx := newFixture(t)
	gh := newPublicationGitHub(t)
	gh.failKind = "create-other-login"
	deps := Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: gh.publisher()}
	if _, err := Run(context.Background(), fx.request(true), deps); err == nil {
		t.Fatal("a review returned under another author was accepted")
	}
	if gh.creates != 1 {
		t.Fatalf("first attempt posted %d reviews", gh.creates)
	}
	if _, err := Run(context.Background(), fx.request(true), deps); err == nil || !strings.Contains(err.Error(), "marker belongs to another publisher") {
		t.Fatalf("retry did not stop on conflicting submitted review: %v", err)
	}
	if gh.creates != 1 {
		t.Fatalf("retry posted a duplicate review: %d", gh.creates)
	}
}

// GitHub accepted the review POST, but the publisher could not verify the
// response. The summary must still report the review as created (it exists on
// GitHub), the error must keep the GitHub request identity, and a retry must
// recover the review by marker instead of posting a duplicate.
func TestAcceptedReviewWithUnverifiableResponseIsReportedCreated(t *testing.T) {
	for _, tc := range []struct {
		kind     string
		reviewID int64
	}{
		{"create-invalid-json", 0},
		{"create-other-commit", 1},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			fx := newFixture(t)
			db := NewMemoryDB()
			gh := newPublicationGitHub(t)
			gh.failKind = tc.kind
			var logs bytes.Buffer
			prior := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			defer slog.SetDefault(prior)
			deps := Deps{Store: fx.store, DB: db, Publisher: gh.publisher()}

			result, err := Run(context.Background(), fx.request(true), deps)
			if err == nil {
				t.Fatal("unverifiable publication reported success")
			}
			if !result.Created || result.Publication == nil || result.Publication.ReviewID != tc.reviewID || gh.creates != 1 || len(db.Runs) != 0 {
				t.Fatalf("created fact lost: result=%+v creates=%d runs=%d", result, gh.creates, len(db.Runs))
			}
			var request *githubcli.RequestError
			if tc.kind == "create-invalid-json" && (!errors.As(err, &request) || request.RequestID != "post-accepted" || request.Diagnostic.Status != 200 || request.Transport != "response_validation" || request.ResponseSHA256 == "") {
				t.Fatalf("accepted POST lost request identity: %v", err)
			}
			var summary struct {
				Level    string `json:"level"`
				Created  bool   `json:"publication_created"`
				ReviewID int64  `json:"review_id"`
				Phase    string `json:"phase"`
				Failure  string `json:"failure"`
				History  bool   `json:"history_recorded"`
			}
			decodeCompletion(t, &logs, &summary)
			if summary.Level != "ERROR" || !summary.Created || summary.ReviewID != tc.reviewID || summary.Phase != "github" || summary.History || summary.Failure == "" {
				t.Fatalf("finalization_completed=%+v", summary)
			}
			if tc.kind == "create-invalid-json" && !strings.Contains(summary.Failure, "request_id=post-accepted") {
				t.Fatalf("failure omits the GitHub request ID: %q", summary.Failure)
			}
			if strings.Contains(logs.String(), "PRIVATE_") {
				t.Fatal("response body leaked into logs")
			}

			gh.failKind = ""
			result, err = Run(context.Background(), fx.request(true), deps)
			if err != nil || !result.Reused || result.Created || gh.creates != 1 || len(db.Runs) != 1 {
				t.Fatalf("retry did not recover by marker: result=%+v err=%v creates=%d", result, err, gh.creates)
			}
		})
	}
}

// Both Publish tasks may have verified publishable evidence before either writes.
// Publication remains serialized across marker lookup and the database record.
func TestConcurrentPublishWorkersPublishOneRootReview(t *testing.T) {
	fx := newFixture(t)
	db := NewMemoryDB()
	gh := newPublicationGitHub(t)
	deps := Deps{Store: fx.store, DB: db, Publisher: gh.publisher()}
	start := make(chan struct{})
	done := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { <-start; _, err := Run(context.Background(), fx.request(true), deps); done <- err }()
	}
	close(start)
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if gh.creates != 1 {
		t.Fatalf("concurrent Publish tasks created %d reviews", gh.creates)
	}
}
