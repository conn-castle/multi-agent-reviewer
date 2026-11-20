package finalize

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
)

func TestCreateInlineOnlyKeepsSingleCall(t *testing.T) {
	t.Parallel()
	review := normalize.Review{OverallMarkdown: "Looks good.", Event: normalize.EventApprove, InlineComments: []normalize.InlineComment{{Path: "README", Line: 1, Side: normalize.SideRight, Body: "Rename this."}}}
	rendered, err := Render("abcdefghijklmnop", strings.Repeat("b", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	created, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered, nil)
	if err != nil {
		t.Fatal(err)
	}
	if created.ReviewID != 1 || gh.creates != 1 {
		t.Fatalf("created=%+v gh=%+v", created, gh.counts())
	}
	if !bytes.Contains(gh.lastCreate, []byte(`"event":"COMMENT"`)) || !bytes.Contains(gh.lastCreate, []byte(`"path":"README"`)) {
		t.Fatalf("payload=%s", gh.lastCreate)
	}
	if bytes.Contains(gh.lastCreate, []byte("file_comments")) {
		t.Fatalf("file comments leaked into REST payload: %s", gh.lastCreate)
	}
	found, err := gh.publisher().FindMarker(context.Background(), "acme", "widget", 3, MarkerLine("abcdefghijklmnop"))
	if err != nil || found == nil || found.ReviewID != created.ReviewID {
		t.Fatalf("direct review not recoverable: %v %v", found, err)
	}
}

func TestCreateReportsStringArrayDiagnostics(t *testing.T) {
	t.Parallel()
	review := normalize.Review{
		OverallMarkdown: "Looks good.",
		Event:           normalize.EventApprove,
		InlineComments:  []normalize.InlineComment{{Body: "x", Path: "file.go", Line: 1, Side: normalize.SideRight}},
	}
	rendered, err := Render("abcdefghijklmnop", strings.Repeat("b", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	gh.failKind = "string-422"
	_, err = gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered, nil)
	var fe *Error
	var request *githubcli.RequestError
	if err == nil || !errors.As(err, &fe) || fe.Phase != "github" || fe.Message != "GitHub review rejected" || !errors.As(err, &request) ||
		request.Diagnostic.Reason != "review_line_unresolved" || !strings.Contains(err.Error(), "github_reason=review_line_unresolved") {
		t.Fatalf("lost github phase, reason or HTTP cause: %v", err)
	}
	if strings.Contains(err.Error(), "Line could not be resolved") {
		t.Fatalf("GitHub's own message text survived: %v", err)
	}
	if strings.Contains(err.Error(), "ghp_") {
		t.Fatalf("leaked secret: %v", err)
	}
}

func TestPublicationIsAdvisoryForEveryNormalizedVerdict(t *testing.T) {
	for _, event := range []normalize.Event{normalize.EventApprove, normalize.EventRequestChanges, normalize.EventComment} {
		t.Run(string(event), func(t *testing.T) {
			review := normalize.Review{OverallMarkdown: "Please fix the defect.", Event: event, InlineComments: []normalize.InlineComment{{Path: "README", Line: 1, Side: normalize.SideRight, Body: "Original finding."}}}
			request, err := Render("abcdefghijklmnop", strings.Repeat("b", 40), review)
			if err != nil {
				t.Fatal(err)
			}
			gh := newPublicationGitHub(t)
			if _, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, request, nil); err != nil {
				t.Fatal(err)
			}
			var payload ReviewRequest
			if err := json.Unmarshal(gh.lastCreate, &payload); err != nil {
				t.Fatal(err)
			}
			if payload.Event != "COMMENT" || !strings.Contains(payload.Body, "Please fix the defect.") || len(payload.Comments) != 1 || payload.Comments[0].Body != "Original finding." {
				t.Fatalf("advisory publication lost findings or changed verdict: %s", gh.lastCreate)
			}
		})
	}
}

func TestFindMarkerIgnoresPendingDrafts(t *testing.T) {
	t.Parallel()
	gh := newPublicationGitHub(t)
	marker := MarkerLine("abcdefghijklmnop")
	gh.addReview(map[string]any{
		"id": int64(1), "body": "pending\n\n" + marker, "state": "PENDING",
		"html_url":  "https://github.com/acme/widget/pull/3#pullrequestreview-1",
		"commit_id": strings.Repeat("b", 40), "user": map[string]any{"login": "publisher"},
	})
	found, err := gh.publisher().FindMarker(context.Background(), "acme", "widget", 3, marker)
	if err != nil || found != nil {
		t.Fatalf("pending draft was treated as published: %v %+v", err, found)
	}
}

func TestFindMarkerStopsWhenSubmittedMarkerHasDifferentAuthor(t *testing.T) {
	gh := newPublicationGitHub(t)
	marker := MarkerLine("abcdefghijklmnop")
	other := submittedReview(1, "review\n\n"+marker)
	other["user"] = map[string]any{"login": "someone-else"}
	gh.addReview(other)
	found, err := gh.publisher().FindMarker(context.Background(), "acme", "widget", 3, marker)
	if found != nil || finalizeError(t, err).Message != "GitHub review marker belongs to another publisher" {
		t.Fatalf("found=%+v err=%v", found, err)
	}
}

func finalizeError(t *testing.T, err error) *Error {
	t.Helper()
	var fe *Error
	if !errors.As(err, &fe) || fe.Phase != "github" {
		t.Fatalf("want a github finalize error, got %v", err)
	}
	return fe
}

func submittedReview(id int64, body string) map[string]any {
	return map[string]any{
		"id": id, "body": body, "state": "COMMENTED", "submitted_at": "2026-09-05T00:00:00Z",
		"html_url":  fmt.Sprintf("https://github.com/acme/widget/pull/3#pullrequestreview-%d", id),
		"commit_id": strings.Repeat("b", 40), "user": map[string]any{"login": "publisher"},
	}
}

func TestFindMarkerRejectsDuplicateMarkedReviews(t *testing.T) {
	t.Parallel()
	gh := newPublicationGitHub(t)
	marker := MarkerLine("abcdefghijklmnop")
	gh.addReview(submittedReview(1, "first\n\n"+marker))
	gh.addReview(submittedReview(2, "second\n\n"+marker))
	found, err := gh.publisher().FindMarker(context.Background(), "acme", "widget", 3, marker)
	if found != nil || finalizeError(t, err).Message != "GitHub review marker matched more than one review" {
		t.Fatalf("found=%+v err=%v", found, err)
	}
}

func TestCreateRejectsReviewByAnotherLoginButReportsIt(t *testing.T) {
	t.Parallel()
	rendered, err := Render("abcdefghijklmnop", strings.Repeat("b", 40), normalize.Review{OverallMarkdown: "Looks good.", Event: normalize.EventComment})
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	gh.failKind = "create-other-login"
	created, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered, nil)
	if created == nil || created.ReviewID != 1 || created.Login != "someone-else" {
		t.Fatalf("accepted review not reported: %+v", created)
	}
	if finalizeError(t, err).Message != "GitHub review was not created by the configured publisher" {
		t.Fatalf("err=%v", err)
	}
}

// reviewListing builds a gh --paginate --slurp document of pages, each of
// perPage valid reviews, with last reviews on the final page.
func reviewListing(t *testing.T, pages, last int) []byte {
	t.Helper()
	var doc []any
	id := int64(1)
	for p := 0; p < pages; p++ {
		count := reviewPageSize
		if p == pages-1 {
			count = last
		}
		page := []any{}
		for i := 0; i < count; i++ {
			page = append(page, submittedReview(id, "other review"))
			id++
		}
		doc = append(doc, page)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestReviewListingBounds(t *testing.T) {
	t.Parallel()
	huge, err := json.Marshal([]any{[]any{submittedReview(1, strings.Repeat("x", maxReviewListBytes))}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		body    []byte
		message string
	}{
		{"last allowed page not full", reviewListing(t, maxReviewPages, reviewPageSize-1), ""},
		{"last allowed page full", reviewListing(t, maxReviewPages, reviewPageSize), "GitHub review listing exceeded the page bound"},
		{"one page too many", reviewListing(t, maxReviewPages+1, 1), "GitHub review listing exceeded the page bound"},
		{"capture limit", huge, "GitHub review listing exceeded the capture limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gh := newPublicationGitHub(t)
			gh.listBody = tc.body
			found, err := gh.publisher().FindMarker(context.Background(), "acme", "widget", 3, MarkerLine("abcdefghijklmnop"))
			if tc.message == "" {
				if err != nil || found != nil {
					t.Fatalf("bounded listing rejected: found=%+v err=%v", found, err)
				}
				return
			}
			if found != nil || finalizeError(t, err).Message != tc.message {
				t.Fatalf("found=%+v err=%v", found, err)
			}
		})
	}
}

func TestReviewListingAuthenticationFailures(t *testing.T) {
	t.Parallel()
	for _, status := range []int{401, 403} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			gh := newPublicationGitHub(t)
			gh.listStatus = status
			_, err := gh.publisher().FindMarker(context.Background(), "acme", "widget", 3, MarkerLine("abcdefghijklmnop"))
			var request *githubcli.RequestError
			if finalizeError(t, err).Message != "GitHub authentication is required" || !errors.As(err, &request) || request.Diagnostic.Status != status || request.RequestID != fmt.Sprintf("req-%d", status) {
				t.Fatalf("err=%v", err)
			}
		})
	}
}

func TestCreateMapsRejectedPostStatus(t *testing.T) {
	t.Parallel()
	rendered, err := Render("abcdefghijklmnop", strings.Repeat("b", 40), normalize.Review{OverallMarkdown: "Looks good.", Event: normalize.EventComment})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		status  int
		message string
	}{
		{401, "GitHub authentication is required"},
		{403, "GitHub review rejected"},
		{422, "GitHub review rejected"},
		{500, "GitHub review creation failed"},
	} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			gh := newPublicationGitHub(t)
			gh.postStatus = tc.status
			created, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered, nil)
			var request *githubcli.RequestError
			if created != nil || finalizeError(t, err).Message != tc.message || !errors.As(err, &request) || request.Diagnostic.Status != tc.status || request.RequestID != fmt.Sprintf("req-%d", tc.status) {
				t.Fatalf("created=%+v err=%v", created, err)
			}
		})
	}
}

type publicationGitHub struct {
	t          *testing.T
	mu         sync.Mutex
	reviews    []map[string]any
	nextID     int64
	failKind   string
	creates    int
	lastCreate []byte
	// listBody replaces the paginated listing; listStatus and postStatus make
	// that request fail with the HTTP status.
	listBody   []byte
	listStatus int
	postStatus int
}

// httpFailure is a gh --include failure frame with a GitHub request ID.
func httpFailure(status int, body string) ([]byte, error) {
	raw := []byte(fmt.Sprintf("HTTP/2.0 %d Error\r\nX-Github-Request-Id: req-%d\r\n\r\n%s", status, status, body))
	return raw, &githubcli.CommandError{Name: "gh", ExitCode: 1, Stdout: raw}
}

func newPublicationGitHub(t *testing.T) *publicationGitHub {
	t.Helper()
	return &publicationGitHub{t: t, nextID: 1, reviews: []map[string]any{}}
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
	return map[string]int{"creates": g.creates}
}

func (g *publicationGitHub) run(ctx context.Context, _ string, args []string, opts githubcli.RunOpts) ([]byte, error) {
	// A Runner calls Before last, right before it would start gh.
	if opts.Before != nil {
		if err := opts.Before(ctx); err != nil {
			return nil, err
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if contains(args, "graphql") {
		return []byte(`{"data":{"viewer":{"login":"publisher"}}}`), nil
	}
	path := args[len(args)-1]
	method := methodOf(args)
	switch {
	case contains(args, "--paginate"):
		if g.listStatus != 0 {
			return httpFailure(g.listStatus, `{"message":"Bad credentials"}`)
		}
		if g.listBody != nil {
			return g.listBody, nil
		}
		raw, err := json.Marshal([]any{g.reviews})
		if err != nil {
			g.t.Fatal(err)
		}
		return raw, nil
	case method == "POST":
		g.creates++
		g.lastCreate = append([]byte(nil), opts.Stdin...)
		if g.postStatus != 0 {
			return httpFailure(g.postStatus, `{"message":"Validation Failed"}`)
		}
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
			"id": id, "node_id": "PRR_kwDOTEST", "body": parsed.Body,
			"html_url":  fmt.Sprintf("https://github.com/acme/widget/pull/3#pullrequestreview-%d", id),
			"commit_id": parsed.CommitID, "user": map[string]any{"login": "publisher"},
		}
		if g.failKind == "create-other-login" {
			review["user"] = map[string]any{"login": "someone-else"}
		}
		if parsed.Event != "" {
			review["state"] = reviewStateForEvent(parsed.Event)
			review["submitted_at"] = "2026-09-05T00:00:00Z"
		}
		g.reviews = append(g.reviews, review)
		switch g.failKind {
		case "create-lost":
			return nil, fmt.Errorf("connection closed before response")
		case "create-invalid-json":
			return []byte("HTTP/2.0 200 OK\r\nX-Github-Request-Id: post-accepted\r\n\r\n<html>PRIVATE_PROXY_PAGE</html>"), nil
		case "create-other-login":
			raw, err := json.Marshal(review)
			if err != nil {
				g.t.Fatal(err)
			}
			return raw, nil
		case "create-other-commit":
			other := maps.Clone(review)
			other["commit_id"] = strings.Repeat("c", 40)
			raw, err := json.Marshal(other)
			if err != nil {
				g.t.Fatal(err)
			}
			return raw, nil
		}
		raw, err := json.Marshal(review)
		if err != nil {
			g.t.Fatal(err)
		}
		return raw, nil
	}
	g.t.Fatalf("unexpected args=%v path=%s", args, path)
	return nil, nil
}

func reviewStateForEvent(event string) string {
	return map[string]string{"COMMENT": "COMMENTED", "APPROVE": "APPROVED", "REQUEST_CHANGES": "CHANGES_REQUESTED"}[event]
}

func methodOf(args []string) string {
	for i, arg := range args {
		if (arg == "-X" || arg == "--method") && i+1 < len(args) {
			return args[i+1]
		}
	}
	return "GET"
}
