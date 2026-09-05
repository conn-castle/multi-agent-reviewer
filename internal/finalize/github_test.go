package finalize

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
)

func TestRenderFileCommentsUseExactCommitLinks(t *testing.T) {
	t.Parallel()
	head := strings.Repeat("b", 40)
	merge := strings.Repeat("a", 40)
	review := normalize.Review{
		OverallMarkdown: "Looks good.",
		Event:           normalize.EventComment,
		FileComments: []normalize.FileComment{
			{Body: "Right finding.", Path: "src/a b.go", Line: 149, Side: normalize.SideRight},
			{Body: "Left finding.", Path: "old.go", Line: 7, Side: normalize.SideLeft},
		},
	}
	rendered, err := Render("abcdefghijklmnop", "acme", "widget", head, merge, review)
	if err != nil {
		t.Fatal(err)
	}
	if len(rendered.FileComments) != 2 || len(rendered.Comments) != 0 {
		t.Fatalf("rendered=%+v", rendered)
	}
	right := "https://github.com/acme/widget/blob/" + head + "/src/a%20b.go#L149"
	left := "https://github.com/acme/widget/blob/" + merge + "/old.go#L7"
	if rendered.FileComments[0].Path != "src/a b.go" || rendered.FileComments[0].Commit != head || rendered.FileComments[0].Line != 149 || !strings.HasSuffix(rendered.FileComments[0].Body, right) {
		t.Fatalf("right=%+v", rendered.FileComments[0])
	}
	if rendered.FileComments[1].Path != "old.go" || rendered.FileComments[1].Commit != merge || rendered.FileComments[1].Line != 7 || !strings.HasSuffix(rendered.FileComments[1].Body, left) {
		t.Fatalf("left=%+v", rendered.FileComments[1])
	}
	if _, err := json.Marshal(rendered); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(rendered)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(payload, []byte("file_comments")) || bytes.Contains(payload, []byte(right)) {
		t.Fatalf("file comments leaked into REST payload: %s", payload)
	}
}

func TestRenderRejectsOversizedFileCommentPermalink(t *testing.T) {
	t.Parallel()
	body := strings.Repeat("x", normalize.MaxInlineBodyBytes)
	_, err := Render("abcdefghijklmnop", "acme", "widget", strings.Repeat("b", 40), strings.Repeat("a", 40), normalize.Review{
		OverallMarkdown: "Looks good.",
		Event:           normalize.EventComment,
		FileComments:    []normalize.FileComment{{Body: body, Path: "file.go", Line: 1, Side: normalize.SideRight}},
	})
	if err == nil || !strings.Contains(err.Error(), "rendered file comment exceeds the GitHub body limit") {
		t.Fatalf("err=%v", err)
	}
}

func TestCreateInlineOnlyKeepsSingleCall(t *testing.T) {
	t.Parallel()
	review := normalize.Review{OverallMarkdown: "Looks good.", Event: normalize.EventApprove, InlineComments: []normalize.InlineComment{{Path: "README", Line: 1, Side: normalize.SideRight, Body: "Rename this."}}}
	rendered, err := Render("abcdefghijklmnop", "acme", "widget", strings.Repeat("b", 40), strings.Repeat("a", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	created, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered)
	if err != nil {
		t.Fatal(err)
	}
	if created.ReviewID != 1 || gh.creates != 1 || gh.threads != 0 || gh.submits != 0 || gh.deletes != 0 {
		t.Fatalf("created=%+v gh=%+v", created, gh.counts())
	}
	if !bytes.Contains(gh.lastCreate, []byte(`"event":"APPROVE"`)) || !bytes.Contains(gh.lastCreate, []byte(`"path":"README"`)) {
		t.Fatalf("payload=%s", gh.lastCreate)
	}
	found, err := gh.publisher().FindMarker(context.Background(), "acme", "widget", 3, MarkerLine("abcdefghijklmnop"))
	if err != nil || found == nil || found.ReviewID != created.ReviewID {
		t.Fatalf("direct review not recoverable: %v %v", found, err)
	}
}

func TestCreateFileOnlyUsesPendingGraphQLAndSubmit(t *testing.T) {
	t.Parallel()
	review := normalize.Review{
		OverallMarkdown: "Check navigation.",
		Event:           normalize.EventRequestChanges,
		FileComments:    []normalize.FileComment{{Body: "Off diff.", Path: "src/components/human/ReviewDetail.tsx", Line: 149, Side: normalize.SideRight}},
	}
	rendered, err := Render("abcdefghijklmnop", "acme", "widget", strings.Repeat("b", 40), strings.Repeat("a", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	gh.allow(rendered.FileComments)
	created, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered)
	if err != nil {
		t.Fatal(err)
	}
	if created.ReviewID != 1 || gh.creates != 1 || gh.threads != 1 || gh.submits != 1 {
		t.Fatalf("created=%+v gh=%+v", created, gh.counts())
	}
	if bytes.Contains(gh.lastCreate, []byte(`"event"`)) {
		t.Fatalf("pending payload included event: %s", gh.lastCreate)
	}
	if !bytes.Contains(gh.lastThread, []byte(`"subjectType":"FILE"`)) || bytes.Contains(gh.lastThread, []byte(`"line":`)) {
		t.Fatalf("thread=%s", gh.lastThread)
	}
	if !bytes.Contains(gh.lastThread, []byte("Off diff.")) || !bytes.Contains(gh.lastThread, []byte("#L149")) || !bytes.Contains(gh.lastThread, []byte(rendered.FileComments[0].Path)) {
		t.Fatalf("thread missing rendered body: %s", gh.lastThread)
	}
	if !bytes.Contains(gh.lastSubmit, []byte(`"event":"REQUEST_CHANGES"`)) {
		t.Fatalf("submit=%s", gh.lastSubmit)
	}
}

func TestCreateMixedReviewPostsInlineThenFileThreads(t *testing.T) {
	t.Parallel()
	review := normalize.Review{
		OverallMarkdown: "Mixed.",
		Event:           normalize.EventComment,
		InlineComments:  []normalize.InlineComment{{Body: "On diff.", Path: "README", Line: 1, Side: normalize.SideRight}},
		FileComments:    []normalize.FileComment{{Body: "Off diff.", Path: "src/foo.go", Line: 9, Side: normalize.SideRight}},
	}
	rendered, err := Render("abcdefghijklmnop", "acme", "widget", strings.Repeat("b", 40), strings.Repeat("a", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	gh.allow(rendered.FileComments)
	if _, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered); err != nil {
		t.Fatal(err)
	}
	if gh.creates != 1 || gh.threads != 1 || gh.submits != 1 {
		t.Fatalf("gh=%+v", gh.counts())
	}
	if !bytes.Contains(gh.lastCreate, []byte(`"path":"README"`)) || bytes.Contains(gh.lastCreate, []byte("Off diff.")) {
		t.Fatalf("pending payload=%s", gh.lastCreate)
	}
}

func TestCreateRecoversMatchingPendingDraftThenPublishesOnce(t *testing.T) {
	t.Parallel()
	review := normalize.Review{
		OverallMarkdown: "Check navigation.",
		Event:           normalize.EventComment,
		FileComments:    []normalize.FileComment{{Body: "Off diff.", Path: "file.go", Line: 2, Side: normalize.SideRight}},
	}
	rendered, err := Render("abcdefghijklmnop", "acme", "widget", strings.Repeat("b", 40), strings.Repeat("a", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	gh.allow(rendered.FileComments)
	gh.failKind = "thread"
	if _, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered); err == nil {
		t.Fatal("interrupted thread creation succeeded")
	}
	if gh.creates != 1 || gh.submits != 0 || len(gh.pending()) != 1 {
		t.Fatalf("after interrupt gh=%+v pending=%d", gh.counts(), len(gh.pending()))
	}
	gh.failKind = ""
	created, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered)
	if err != nil {
		t.Fatal(err)
	}
	if gh.deletes != 1 || gh.creates != 2 || gh.threads != 1 || gh.submits != 1 || created.ReviewID != 2 {
		t.Fatalf("replay gh=%+v created=%+v", gh.counts(), created)
	}
	if len(gh.pending()) != 0 || len(gh.submitted()) != 1 {
		t.Fatalf("pending=%d submitted=%d", len(gh.pending()), len(gh.submitted()))
	}
}

func TestCreateInterruptionAfterThreadDoesNotSubmitTwice(t *testing.T) {
	t.Parallel()
	review := normalize.Review{
		OverallMarkdown: "Check navigation.",
		Event:           normalize.EventComment,
		FileComments:    []normalize.FileComment{{Body: "Off diff.", Path: "file.go", Line: 2, Side: normalize.SideRight}},
	}
	rendered, err := Render("abcdefghijklmnop", "acme", "widget", strings.Repeat("b", 40), strings.Repeat("a", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	gh.allow(rendered.FileComments)
	gh.failKind = "submit"
	if _, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered); err == nil {
		t.Fatal("interrupted submit succeeded")
	}
	gh.failKind = ""
	if _, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered); err != nil {
		t.Fatal(err)
	}
	if gh.deletes != 1 || gh.creates != 2 || gh.submits != 1 {
		t.Fatalf("gh=%+v", gh.counts())
	}
}

func TestCreateReplayAfterSubmitDoesNotDuplicate(t *testing.T) {
	t.Parallel()
	review := normalize.Review{
		OverallMarkdown: "Check navigation.",
		Event:           normalize.EventComment,
		FileComments:    []normalize.FileComment{{Body: "Off diff.", Path: "file.go", Line: 2, Side: normalize.SideRight}},
	}
	rendered, err := Render("abcdefghijklmnop", "acme", "widget", strings.Repeat("b", 40), strings.Repeat("a", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	gh.allow(rendered.FileComments)
	first, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered)
	if err != nil {
		t.Fatal(err)
	}
	second, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered)
	if err != nil {
		t.Fatal(err)
	}
	if first.ReviewID != second.ReviewID || gh.creates != 1 || gh.submits != 1 || gh.deletes != 0 {
		t.Fatalf("first=%+v second=%+v gh=%+v", first, second, gh.counts())
	}
}

func TestCreateLostSubmitResponseIsRecoveredByMarker(t *testing.T) {
	t.Parallel()
	review := normalize.Review{
		OverallMarkdown: "Check navigation.",
		Event:           normalize.EventComment,
		FileComments:    []normalize.FileComment{{Body: "Off diff.", Path: "file.go", Line: 2, Side: normalize.SideRight}},
	}
	rendered, err := Render("abcdefghijklmnop", "acme", "widget", strings.Repeat("b", 40), strings.Repeat("a", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	gh.allow(rendered.FileComments)
	gh.failKind = "submit-lost"
	if _, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered); err == nil {
		t.Fatal("lost submit response succeeded")
	}
	pub := gh.publisher()
	found, err := pub.FindMarker(context.Background(), "acme", "widget", 3, MarkerLine("abcdefghijklmnop"))
	if err != nil || found == nil || found.ReviewID != 1 {
		t.Fatalf("found=%+v err=%v", found, err)
	}
	if _, err := pub.Create(context.Background(), "acme", "widget", 3, rendered); err != nil {
		t.Fatal(err)
	}
	if gh.creates != 1 || gh.submits != 1 || gh.deletes != 0 {
		t.Fatalf("gh=%+v", gh.counts())
	}
}

func TestCreateRejectsUnrelatedPendingDraftWithoutDeleting(t *testing.T) {
	t.Parallel()
	review := normalize.Review{
		OverallMarkdown: "Check navigation.",
		Event:           normalize.EventComment,
		FileComments:    []normalize.FileComment{{Body: "Off diff.", Path: "file.go", Line: 2, Side: normalize.SideRight}},
	}
	rendered, err := Render("abcdefghijklmnop", "acme", "widget", strings.Repeat("b", 40), strings.Repeat("a", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	gh.addReview(map[string]any{
		"id": 9, "body": "human draft", "state": "PENDING", "html_url": "https://github.com/acme/widget/pull/3#pullrequestreview-9",
		"commit_id": strings.Repeat("b", 40), "user": map[string]any{"login": "publisher"},
	})
	if _, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered); err == nil || !strings.Contains(err.Error(), "unrelated unpublished review") {
		t.Fatalf("err=%v", err)
	}
	if gh.deletes != 0 || gh.creates != 0 {
		t.Fatalf("gh=%+v", gh.counts())
	}
}

func TestCreateRejectsMatchingPendingOnWrongCommitWithoutDeleting(t *testing.T) {
	t.Parallel()
	review := normalize.Review{
		OverallMarkdown: "Check navigation.",
		Event:           normalize.EventComment,
		FileComments:    []normalize.FileComment{{Body: "Off diff.", Path: "file.go", Line: 2, Side: normalize.SideRight}},
	}
	rendered, err := Render("abcdefghijklmnop", "acme", "widget", strings.Repeat("b", 40), strings.Repeat("a", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	gh.addReview(map[string]any{
		"id": 9, "body": rendered.Body, "state": "PENDING", "html_url": "https://github.com/acme/widget/pull/3#pullrequestreview-9",
		"commit_id": strings.Repeat("c", 40), "user": map[string]any{"login": "publisher"},
	})
	if _, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered); err == nil || !strings.Contains(err.Error(), "pending review commit") {
		t.Fatalf("err=%v", err)
	}
	if gh.deletes != 0 || gh.creates != 0 {
		t.Fatalf("gh=%+v", gh.counts())
	}
}

func TestCreateIgnoresOtherAuthorPendingDraft(t *testing.T) {
	t.Parallel()
	review := normalize.Review{
		OverallMarkdown: "Check navigation.",
		Event:           normalize.EventComment,
		FileComments:    []normalize.FileComment{{Body: "Off diff.", Path: "file.go", Line: 2, Side: normalize.SideRight}},
	}
	rendered, err := Render("abcdefghijklmnop", "acme", "widget", strings.Repeat("b", 40), strings.Repeat("a", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	gh.allow(rendered.FileComments)
	gh.addReview(map[string]any{
		"id": 9, "body": rendered.Body, "state": "PENDING", "html_url": "https://github.com/acme/widget/pull/3#pullrequestreview-9",
		"commit_id": strings.Repeat("b", 40), "user": map[string]any{"login": "someone-else"},
	})
	if _, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered); err != nil {
		t.Fatal(err)
	}
	if gh.deletes != 0 || gh.creates != 1 || gh.submits != 1 {
		t.Fatalf("gh=%+v", gh.counts())
	}
}

func TestCreateDoesNotDeleteSubmittedReview(t *testing.T) {
	t.Parallel()
	review := normalize.Review{
		OverallMarkdown: "Check navigation.",
		Event:           normalize.EventComment,
		FileComments:    []normalize.FileComment{{Body: "Off diff.", Path: "file.go", Line: 2, Side: normalize.SideRight}},
	}
	rendered, err := Render("abcdefghijklmnop", "acme", "widget", strings.Repeat("b", 40), strings.Repeat("a", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	gh.addReview(map[string]any{
		"id": 11, "body": rendered.Body, "state": "COMMENTED", "html_url": "https://github.com/acme/widget/pull/3#pullrequestreview-11",
		"commit_id": strings.Repeat("b", 40), "submitted_at": "2026-09-05T00:00:00Z", "user": map[string]any{"login": "publisher"},
	})
	created, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered)
	if err != nil {
		t.Fatal(err)
	}
	if created.ReviewID != 11 || gh.deletes != 0 || gh.creates != 0 {
		t.Fatalf("created=%+v gh=%+v", created, gh.counts())
	}
}

func TestCreateReportsGraphQLEnvelopeErrors(t *testing.T) {
	t.Parallel()
	review := normalize.Review{
		OverallMarkdown: "Check navigation.",
		Event:           normalize.EventComment,
		FileComments:    []normalize.FileComment{{Body: "Off diff.", Path: "file.go", Line: 2, Side: normalize.SideRight}},
	}
	rendered, err := Render("abcdefghijklmnop", "acme", "widget", strings.Repeat("b", 40), strings.Repeat("a", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	gh.allow(rendered.FileComments)
	gh.failKind = "graphql-errors"
	if _, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered); err == nil || !strings.Contains(err.Error(), "Could not add pull request review thread") {
		t.Fatalf("err=%v", err)
	}
	if gh.submits != 0 {
		t.Fatalf("submitted after graphql error: %+v", gh.counts())
	}
}

func TestCreateReportsStringArrayDiagnostics(t *testing.T) {
	t.Parallel()
	review := normalize.Review{
		OverallMarkdown: "Looks good.",
		Event:           normalize.EventApprove,
		InlineComments:  []normalize.InlineComment{{Body: "x", Path: "file.go", Line: 1, Side: normalize.SideRight}},
	}
	rendered, err := Render("abcdefghijklmnop", "acme", "widget", strings.Repeat("b", 40), strings.Repeat("a", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	gh.failKind = "string-422"
	_, err = gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered)
	if err == nil || !strings.Contains(err.Error(), "Line could not be resolved") {
		t.Fatalf("err=%v", err)
	}
	if strings.Contains(err.Error(), "ghp_") {
		t.Fatalf("leaked secret: %v", err)
	}
}

func TestCreateFileCommentsAcceptsLeftAndRightBlobs(t *testing.T) {
	t.Parallel()
	head := strings.Repeat("b", 40)
	merge := strings.Repeat("a", 40)
	review := normalize.Review{
		OverallMarkdown: "Mixed sides.",
		Event:           normalize.EventComment,
		FileComments: []normalize.FileComment{
			{Body: "Right finding.", Path: "src/new.go", Line: 2, Side: normalize.SideRight},
			{Body: "Left finding.", Path: "old.go", Line: 1, Side: normalize.SideLeft},
		},
	}
	rendered, err := Render("abcdefghijklmnop", "acme", "widget", head, merge, review)
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	gh.setBlob(head, "src/new.go", []byte("one\ntwo\n"))
	gh.setBlob(merge, "old.go", []byte("base"))
	created, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered)
	if err != nil {
		t.Fatal(err)
	}
	if created.ReviewID != 1 || gh.creates != 1 || gh.threads != 2 || gh.submits != 1 || gh.deletes != 0 {
		t.Fatalf("created=%+v gh=%+v", created, gh.counts())
	}
}

func TestCreateFileCommentRejectsMissingFileWithoutMutations(t *testing.T) {
	t.Parallel()
	review := normalize.Review{
		OverallMarkdown: "Check navigation.",
		Event:           normalize.EventComment,
		FileComments:    []normalize.FileComment{{Body: "Off diff.", Path: "missing.go", Line: 1, Side: normalize.SideRight}},
	}
	rendered, err := Render("abcdefghijklmnop", "acme", "widget", strings.Repeat("b", 40), strings.Repeat("a", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	gh.addReview(map[string]any{
		"id": 4, "body": rendered.Body, "state": "PENDING", "html_url": "https://github.com/acme/widget/pull/3#pullrequestreview-4",
		"commit_id": strings.Repeat("b", 40), "user": map[string]any{"login": "publisher"},
	})
	if _, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered); err == nil || !strings.Contains(err.Error(), "file comment location is invalid") {
		t.Fatalf("err=%v", err)
	}
	if gh.deletes != 0 || gh.creates != 0 || gh.threads != 0 || gh.submits != 0 || len(gh.pending()) != 1 {
		t.Fatalf("mutated on missing file: %+v pending=%d", gh.counts(), len(gh.pending()))
	}
}

func TestCreateFileCommentRejectsLinePastEOFWithoutMutations(t *testing.T) {
	t.Parallel()
	head := strings.Repeat("b", 40)
	review := normalize.Review{
		OverallMarkdown: "Check navigation.",
		Event:           normalize.EventComment,
		FileComments:    []normalize.FileComment{{Body: "Off diff.", Path: "file.go", Line: 3, Side: normalize.SideRight}},
	}
	rendered, err := Render("abcdefghijklmnop", "acme", "widget", head, strings.Repeat("a", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	gh.setBlob(head, "file.go", []byte("one\ntwo\n"))
	if _, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered); err == nil || !strings.Contains(err.Error(), "file comment location is invalid") {
		t.Fatalf("err=%v", err)
	}
	if gh.deletes != 0 || gh.creates != 0 || gh.threads != 0 || gh.submits != 0 {
		t.Fatalf("mutated on EOF: %+v", gh.counts())
	}
}

func TestCreateFileCommentRejectsEmptyBlobWithoutMutations(t *testing.T) {
	t.Parallel()
	head := strings.Repeat("b", 40)
	review := normalize.Review{
		OverallMarkdown: "Check navigation.",
		Event:           normalize.EventComment,
		FileComments:    []normalize.FileComment{{Body: "Off diff.", Path: "empty.go", Line: 1, Side: normalize.SideRight}},
	}
	rendered, err := Render("abcdefghijklmnop", "acme", "widget", head, strings.Repeat("a", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	gh.setBlob(head, "empty.go", []byte{})
	if _, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered); err == nil || !strings.Contains(err.Error(), "file comment location is invalid") {
		t.Fatalf("err=%v", err)
	}
	if gh.deletes != 0 || gh.creates != 0 || gh.threads != 0 || gh.submits != 0 {
		t.Fatalf("mutated on empty blob: %+v", gh.counts())
	}
}

func TestCreateFileCommentRejectsUnreadableBlobWithoutMutations(t *testing.T) {
	t.Parallel()
	for _, body := range []string{
		`[]`,
		`{"type":"dir"}`,
		`{"type":"file","encoding":"base64","content":"YQ=="}`,
		`{"type":"file","size":1,"content":"YQ=="}`,
		`{"type":"file","encoding":"base64","size":2,"content":"YQ=="}`,
		`{"type":"file","encoding":"base64","size":1,"content":"invalid"}`,
	} {
		gh := newPublicationGitHub(t)
		rendered, err := Render("abcdefghijklmnop", "acme", "widget", strings.Repeat("b", 40), strings.Repeat("a", 40), normalize.Review{
			OverallMarkdown: "Check file.", Event: normalize.EventComment,
			FileComments: []normalize.FileComment{{Body: "Finding.", Path: "file.go", Line: 1, Side: normalize.SideRight}},
		})
		if err != nil {
			t.Fatal(err)
		}
		publisher := NewGitHubPublisher(func(ctx context.Context, name string, args []string, opts githubcli.RunOpts) ([]byte, error) {
			if strings.Contains(args[len(args)-1], "/contents/") {
				return []byte(body), nil
			}
			return gh.run(ctx, name, args, opts)
		})
		if _, err := publisher.Create(context.Background(), "acme", "widget", 3, rendered); err == nil {
			t.Fatalf("accepted malformed file response %s", body)
		}
		if gh.deletes != 0 || gh.creates != 0 || gh.threads != 0 || gh.submits != 0 {
			t.Fatalf("mutated on malformed response: %+v", gh.counts())
		}
	}
}

func TestCreateFileCommentAcceptsLastLineWithoutTrailingNewline(t *testing.T) {
	t.Parallel()
	head := strings.Repeat("b", 40)
	review := normalize.Review{
		OverallMarkdown: "Check navigation.",
		Event:           normalize.EventComment,
		FileComments:    []normalize.FileComment{{Body: "Last line.", Path: "file..go", Line: 3, Side: normalize.SideRight}},
	}
	rendered, err := Render("abcdefghijklmnop", "acme", "widget", head, strings.Repeat("a", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	// A legitimate dotted name and an expanded base64 response larger than 1 MiB.
	gh.setBlob(head, "file..go", []byte(strings.Repeat("x", 800000)+"\ntwo\nthree"))
	created, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered)
	if err != nil {
		t.Fatal(err)
	}
	if created.ReviewID != 1 || gh.creates != 1 || gh.threads != 1 || gh.submits != 1 {
		t.Fatalf("created=%+v gh=%+v", created, gh.counts())
	}
}

type publicationGitHub struct {
	t          *testing.T
	mu         sync.Mutex
	reviews    []map[string]any
	comments   []map[string]string
	blobs      map[string][]byte
	nextID     int64
	failKind   string
	creates    int
	threads    int
	submits    int
	deletes    int
	lastCreate []byte
	lastThread []byte
	lastSubmit []byte
}

func newPublicationGitHub(t *testing.T) *publicationGitHub {
	t.Helper()
	return &publicationGitHub{
		t:        t,
		nextID:   1,
		reviews:  []map[string]any{},
		comments: []map[string]string{},
		blobs:    map[string][]byte{},
	}
}

func blobKey(commit, path string) string {
	return commit + "\x00" + path
}

func (g *publicationGitHub) setBlob(commit, path string, content []byte) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.blobs[blobKey(commit, path)] = append([]byte(nil), content...)
}

func (g *publicationGitHub) allow(comments []FileComment) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, comment := range comments {
		if comment.Commit == "" || comment.Path == "" || comment.Line < 1 {
			continue
		}
		g.blobs[blobKey(comment.Commit, comment.Path)] = bytes.Repeat([]byte("x\n"), comment.Line)
	}
}

func (g *publicationGitHub) publisher() *GitHubPublisher {
	return &GitHubPublisher{Client: githubcli.Client{Run: g.run}}
}

func (g *publicationGitHub) addReview(review map[string]any) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reviews = append(g.reviews, review)
}

func (g *publicationGitHub) counts() map[string]int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return map[string]int{"creates": g.creates, "threads": g.threads, "submits": g.submits, "deletes": g.deletes}
}

func (g *publicationGitHub) pending() []map[string]any {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []map[string]any
	for _, review := range g.reviews {
		if review["state"] == "PENDING" {
			out = append(out, review)
		}
	}
	return out
}

func (g *publicationGitHub) submitted() []map[string]any {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []map[string]any
	for _, review := range g.reviews {
		if review["state"] != "PENDING" {
			out = append(out, review)
		}
	}
	return out
}

func (g *publicationGitHub) run(_ context.Context, _ string, args []string, opts githubcli.RunOpts) ([]byte, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if contains(args, "graphql") {
		for _, arg := range args {
			if strings.Contains(arg, "viewer { login }") {
				return []byte(`{"data":{"viewer":{"login":"publisher"}}}`), nil
			}
		}
		return g.graphql(opts.Stdin)
	}
	path := args[len(args)-1]
	method := methodOf(args)
	switch {
	case strings.Contains(path, "/contents/"):
		return g.contents(path)
	case contains(args, "--paginate"):
		raw, err := json.Marshal([]any{g.reviews})
		if err != nil {
			g.t.Fatal(err)
		}
		return raw, nil
	case method == "DELETE":
		g.deletes++
		id := trailingID(path)
		kept := g.reviews[:0]
		for _, review := range g.reviews {
			if int64Of(review["id"]) == id {
				if review["state"] != "PENDING" {
					return nil, &githubcli.CommandError{Name: "gh", ExitCode: 1, Stderr: []byte(`{"message":"Unprocessable Entity"} (HTTP 422)`)}
				}
				continue
			}
			kept = append(kept, review)
		}
		g.reviews = kept
		return nil, nil
	case method == "POST" && strings.HasSuffix(path, "/events"):
		g.lastSubmit = append([]byte(nil), opts.Stdin...)
		id := trailingID(strings.TrimSuffix(path, "/events"))
		for i, review := range g.reviews {
			if int64Of(review["id"]) == id {
				if g.failKind == "submit" {
					return nil, &githubcli.CommandError{Name: "gh", ExitCode: 1, Stderr: []byte("(HTTP 500)")}
				}
				g.submits++
				var submitted struct {
					Event string `json:"event"`
				}
				if err := json.Unmarshal(opts.Stdin, &submitted); err != nil {
					g.t.Fatal(err)
				}
				g.reviews[i]["state"] = reviewStateForEvent(submitted.Event)
				g.reviews[i]["submitted_at"] = "2026-09-05T00:00:00Z"
				raw, err := json.Marshal(g.reviews[i])
				if err != nil {
					g.t.Fatal(err)
				}
				if g.failKind == "submit-lost" {
					return raw, &githubcli.CommandError{Name: "gh", ExitCode: 1, Stderr: []byte("lost")}
				}
				return raw, nil
			}
		}
		return nil, &githubcli.CommandError{Name: "gh", ExitCode: 1, Stderr: []byte("(HTTP 404)")}
	case method == "POST":
		g.creates++
		g.lastCreate = append([]byte(nil), opts.Stdin...)
		if g.failKind == "string-422" {
			body := []byte(`{"message":"Validation Failed","errors":["Line could not be resolved","token ghp_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"]}`)
			return body, &githubcli.CommandError{Name: "gh", ExitCode: 1, Stdout: body, Stderr: []byte("(HTTP 422)")}
		}
		id := g.nextID
		g.nextID++
		var parsed struct {
			CommitID string          `json:"commit_id"`
			Body     string          `json:"body"`
			Comments []ReviewComment `json:"comments"`
			Event    string          `json:"event"`
		}
		if err := json.Unmarshal(opts.Stdin, &parsed); err != nil {
			g.t.Fatal(err)
		}
		review := map[string]any{
			"id": id, "node_id": "PRR_kwDOTEST", "body": parsed.Body, "state": "PENDING",
			"html_url":  fmt.Sprintf("https://github.com/acme/widget/pull/3#pullrequestreview-%d", id),
			"commit_id": parsed.CommitID, "user": map[string]any{"login": "publisher"},
		}
		if parsed.Event != "" {
			review["state"] = reviewStateForEvent(parsed.Event)
			review["submitted_at"] = "2026-09-05T00:00:00Z"
		}
		g.reviews = append(g.reviews, review)
		g.comments = g.comments[:0]
		for _, comment := range parsed.Comments {
			g.comments = append(g.comments, map[string]string{"path": comment.Path, "body": comment.Body})
		}
		if g.failKind == "create-lost" {
			return nil, fmt.Errorf("lost draft response")
		}
		raw, err := json.Marshal(review)
		if err != nil {
			g.t.Fatal(err)
		}
		return raw, nil
	}
	g.t.Fatalf("unexpected args=%v", args)
	return nil, nil
}

func (g *publicationGitHub) contents(path string) ([]byte, error) {
	ref := ""
	file := path
	if i := strings.Index(path, "?ref="); i >= 0 {
		file = path[:i]
		ref = path[i+len("?ref="):]
	}
	rel := ""
	if i := strings.Index(file, "/contents/"); i >= 0 {
		rel = file[i+len("/contents/"):]
	}
	decoded, err := url.PathUnescape(rel)
	if err != nil {
		decoded = rel
	}
	content, ok := g.blobs[blobKey(ref, decoded)]
	if !ok {
		return []byte(`{"message":"Not Found"}`), &githubcli.CommandError{Name: "gh", ExitCode: 1, Stdout: []byte(`{"message":"Not Found"}`), Stderr: []byte("(HTTP 404)")}
	}
	encoded := base64.StdEncoding.EncodeToString(content)
	raw, err := json.Marshal(map[string]any{
		"type":     "file",
		"encoding": "base64",
		"size":     len(content),
		"path":     decoded,
		"content":  encoded,
	})
	if err != nil {
		g.t.Fatal(err)
	}
	return raw, nil
}

func reviewStateForEvent(event string) string {
	return map[string]string{"COMMENT": "COMMENTED", "APPROVE": "APPROVED", "REQUEST_CHANGES": "CHANGES_REQUESTED"}[event]
}

func (g *publicationGitHub) graphql(stdin []byte) ([]byte, error) {
	if bytes.Contains(stdin, []byte("viewer { login }")) || bytes.Contains(stdin, []byte("query { viewer { login } }")) {
		return []byte(`{"data":{"viewer":{"login":"publisher"}}}`), nil
	}
	if bytes.Contains(stdin, []byte("addPullRequestReviewThread")) {
		g.lastThread = append([]byte(nil), stdin...)
		if g.failKind == "thread" {
			return nil, &githubcli.CommandError{Name: "gh", ExitCode: 1, Stderr: []byte("(HTTP 500)")}
		}
		if g.failKind == "graphql-errors" {
			return []byte(`{"data":null,"errors":[{"type":"UNPROCESSABLE","message":"Could not add pull request review thread"}]}`), nil
		}
		g.threads++
		var parsed struct {
			Variables struct {
				Input struct {
					Path string `json:"path"`
					Body string `json:"body"`
				} `json:"input"`
			} `json:"variables"`
		}
		if err := json.Unmarshal(stdin, &parsed); err != nil {
			g.t.Fatal(err)
		}
		g.comments = append(g.comments, map[string]string{"path": parsed.Variables.Input.Path, "body": parsed.Variables.Input.Body})
		if g.failKind == "thread-lost" {
			return nil, fmt.Errorf("lost thread response")
		}
		return []byte(`{"data":{"addPullRequestReviewThread":{"thread":{"id":"PRRT_kwDOTEST"}}}}`), nil
	}
	g.t.Fatalf("unexpected graphql=%s", stdin)
	return nil, nil
}

func trailingID(path string) int64 {
	i := strings.LastIndex(path, "/")
	if i < 0 {
		return 0
	}
	var id int64
	for _, c := range path[i+1:] {
		if c < '0' || c > '9' {
			return 0
		}
		id = id*10 + int64(c-'0')
	}
	return id
}

func int64Of(v any) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int64:
		return n
	case float64:
		return int64(n)
	case json.Number:
		got, _ := n.Int64()
		return got
	default:
		return 0
	}
}

func methodOf(args []string) string {
	for i, arg := range args {
		if arg == "--method" && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}
