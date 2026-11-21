package githubcli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

func TestPostSendsJSONOnStdin(t *testing.T) {
	var gotArgs []string
	var gotStdin []byte
	client := Client{Run: func(_ context.Context, name string, args []string, opts RunOpts) ([]byte, error) {
		if name != "gh" {
			t.Fatalf("name=%s", name)
		}
		gotArgs = append([]string(nil), args...)
		gotStdin = append([]byte(nil), opts.Stdin...)
		if !containsEnv(opts.Env, "GH_PROMPT_DISABLED=1") {
			t.Fatal("gh environment was not closed")
		}
		return []byte(`{"id":1}`), nil
	}}
	payload := []byte(`{"event":"COMMENT"}`)
	resp, err := client.Post(context.Background(), "repos/acme/widget/pulls/3/reviews", payload, nil)
	if err != nil || resp.Status != 201 {
		t.Fatalf("status=%d err=%v", resp.Status, err)
	}
	body := resp.Body
	if !containsArg(gotArgs, "--input") || !containsArg(gotArgs, "-") || !containsArg(gotArgs, "--method") || !containsArg(gotArgs, "POST") {
		t.Fatalf("args=%v", gotArgs)
	}
	if !bytes.Equal(gotStdin, payload) {
		t.Fatalf("stdin=%s", gotStdin)
	}
	if string(body) != `{"id":1}` {
		t.Fatalf("body=%s", body)
	}
}

func TestSlurpAcceptsBracketPairsInsideJSONStrings(t *testing.T) {
	body := []byte(`[[{"body":"see [text][ref]"}]]`)
	client := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
		return body, nil
	}}
	_, got, err := client.SlurpPages(context.Background(), "repos/acme/widget/pulls/3/reviews")
	if err != nil {
		t.Fatal(err)
	}
	items, err := FlattenSlurp(got)
	if err != nil || len(items) != 1 {
		t.Fatalf("items=%v err=%v", items, err)
	}
}

func TestSlurpRejectsConcatenatedDocuments(t *testing.T) {
	client := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
		return []byte(`[[{"id":1}]][[{"id":2}]]`), nil
	}}
	if _, _, err := client.SlurpPages(context.Background(), "repos/acme/widget/pulls/3/reviews"); err == nil {
		t.Fatal("concatenated slurp was accepted")
	}
}

func TestFlattenSlurpRejectsConcatenatedDocuments(t *testing.T) {
	if _, err := FlattenSlurp([]byte(`[[{"id":1}]][[{"id":2}]]`)); err == nil {
		t.Fatal("concatenated slurp was flattened")
	}
}

func TestSlurpPagesUsesPagination(t *testing.T) {
	var gotArgs []string
	client := Client{Run: func(_ context.Context, _ string, args []string, _ RunOpts) ([]byte, error) {
		gotArgs = append([]string(nil), args...)
		if !containsArg(args, "--paginate") || !containsArg(args, "--slurp") || !containsArg(args, "per_page=100") {
			t.Fatalf("args=%v", args)
		}
		return []byte(`[[{"id":1}]]`), nil
	}}
	_, body, err := client.SlurpPages(context.Background(), "repos/acme/widget/pulls/3/reviews")
	if err != nil {
		t.Fatal(err)
	}
	items, err := FlattenSlurp(body)
	if err != nil || len(items) != 1 {
		t.Fatalf("items=%v err=%v", items, err)
	}
	if methodOf(gotArgs) != "GET" {
		t.Fatalf("slurp pages method=%q args=%v", methodOf(gotArgs), gotArgs)
	}
}

func TestViewerLoginUsesAuthenticatedGraphQLActor(t *testing.T) {
	var gotArgs []string
	client := Client{Run: func(_ context.Context, name string, args []string, opts RunOpts) ([]byte, error) {
		if name != "gh" {
			t.Fatalf("name=%s", name)
		}
		gotArgs = append([]string(nil), args...)
		if !containsEnv(opts.Env, "GH_PROMPT_DISABLED=1") {
			t.Fatal("gh environment was not closed")
		}
		return []byte(`{"data":{"viewer":{"login":"review-app[bot]"}}}`), nil
	}}
	login, err := client.ViewerLogin(context.Background())
	if err != nil || login != "review-app[bot]" {
		t.Fatalf("login=%q err=%v", login, err)
	}
	if !containsArg(gotArgs, "--include") || !containsArg(gotArgs, "graphql") || !containsArg(gotArgs, "query=query { viewer { login } }") {
		t.Fatalf("args=%v", gotArgs)
	}
}

func TestViewerLoginKeepsIncludedRequestIDOnForbidden(t *testing.T) {
	raw := []byte("HTTP/2.0 403 Forbidden\r\nX-Github-Request-Id: gql-123\r\n\r\n{\"message\":\"Resource not accessible by integration\"}")
	client := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
		return raw, &CommandError{Name: "gh", ExitCode: 1}
	}}
	_, err := client.ViewerLogin(context.Background())
	var request *RequestError
	if !errors.As(err, &request) || request.RequestID != "gql-123" || request.Transport != "http" {
		t.Fatalf("lost GraphQL identity headers: %v", err)
	}
}

func TestViewerLoginRejectsMissingIdentity(t *testing.T) {
	client := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
		return []byte(`{"data":{"viewer":null}}`), nil
	}}
	if _, err := client.ViewerLogin(context.Background()); err == nil || !strings.Contains(err.Error(), "identity is missing") {
		t.Fatalf("err=%v", err)
	}
}

func TestParseDiagnosticKeepsTokensButNeverGitHubText(t *testing.T) {
	diag := ParseDiagnostic(422, []byte(`{"message":"Cannot approve your own pull request","errors":[{"resource":"PullRequestReview","field":"event","code":"invalid","message":"secret ghp_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}]}`))
	if diag.Resource != "PullRequestReview" || diag.Field != "event" || diag.Code != "invalid" || diag.Reason != "" || diag.Message != "GitHub request failed" {
		t.Fatalf("diag=%+v", diag)
	}
	if got := diag.Error(); got != "GitHub request failed (PullRequestReview event invalid)" {
		t.Fatalf("diag=%s", got)
	}
}

// GitHub's own message text never survives; a known actionable message is
// reported as a stable github_reason with a MAR-authored message.
func TestParseDiagnosticMapsKnownGitHubMessagesToReason(t *testing.T) {
	for _, tc := range []struct {
		status        int
		body          string
		reason, text  string
		forbiddenText string
	}{
		{422, `{"message":"Validation Failed","errors":["Line could not be resolved","token ghp_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"]}`, "review_line_unresolved", "GitHub could not resolve a review comment line in the pull request diff (HTTP 422; github_reason=review_line_unresolved)", "Line could not be resolved"},
		{422, `{"message":"Unprocessable Entity","errors":[{"resource":"PullRequestReviewComment","field":"line","code":"invalid","message":"pull_request_review_thread.line must be part of the diff"}]}`, "review_line_unresolved", "GitHub could not resolve a review comment line in the pull request diff (PullRequestReviewComment line invalid; github_reason=review_line_unresolved)", "must be part"},
		{403, `{"message":"Resource not accessible by integration"}`, "integration_permission_missing", "GitHub App installation lacks permission for this resource (HTTP 403; github_reason=integration_permission_missing)", "Resource not accessible"},
		{401, `{"message":"Bad credentials"}`, "bad_credentials", "GitHub rejected the credentials (HTTP 401; github_reason=bad_credentials)", "Bad credentials"},
		{403, `{"message":"API rate limit exceeded for installation ID 1."}`, "rate_limited", "GitHub API rate limit exceeded (HTTP 403; github_reason=rate_limited)", "installation ID"},
		{403, `{"message":"You have exceeded a secondary rate limit."}`, "secondary_rate_limited", "GitHub secondary rate limit exceeded (HTTP 403; github_reason=secondary_rate_limited)", "You have"},
		{404, `{"message":"Not Found"}`, "not_found", "GitHub resource was not found (HTTP 404; github_reason=not_found)", "Not Found"},
		{422, `{"message":"Some new GitHub wording"}`, "", "GitHub request failed (HTTP 422)", "wording"},
	} {
		diag := ParseDiagnostic(tc.status, []byte(tc.body))
		if diag.Reason != tc.reason || diag.Error() != tc.text || strings.Contains(diag.Error(), tc.forbiddenText) || strings.Contains(diag.Error(), "ghp_") {
			t.Errorf("%s: reason=%q error=%q", tc.body, diag.Reason, diag.Error())
		}
	}
}

// A reason reaches RequestError text, so stage outcomes and logs that report
// the request error name the actionable cause without GitHub's wording.
func TestRequestErrorCarriesGitHubReason(t *testing.T) {
	raw := []byte("HTTP/2.0 403 Forbidden\r\nX-Github-Request-Id: gql-9\r\n\r\n{\"message\":\"Resource not accessible by integration\"}")
	c := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
		return raw, &CommandError{Name: "gh", ExitCode: 1, Stdout: raw}
	}}
	_, err := c.Post(context.Background(), "repos/acme/widget/pulls/3/reviews", []byte(`{}`), nil)
	var request *RequestError
	if !errors.As(err, &request) || request.Diagnostic.Reason != "integration_permission_missing" || request.RequestID != "gql-9" {
		t.Fatalf("request=%+v err=%v", request, err)
	}
	if !strings.Contains(err.Error(), "github_reason=integration_permission_missing") || strings.Contains(err.Error(), "Resource not accessible") {
		t.Fatalf("err=%v", err)
	}
}

func TestSafeAPIPathRejectsTraversal(t *testing.T) {
	if _, err := SafeAPIPath("../user"); err == nil {
		t.Fatal("traversal path was accepted")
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

func containsArg(args []string, want string) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}

func containsEnv(env []string, want string) bool {
	for _, item := range env {
		if item == want {
			return true
		}
	}
	return false
}

func TestSuccessStatusComesFromIncludedFrame(t *testing.T) {
	respond := func(raw string) Client {
		return Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) { return []byte(raw), nil }}
	}
	status, body, err := respond("HTTP/2.0 203 Non-Authoritative Information\r\nX-Github-Request-Id: get-1\r\n\r\n{\"id\":1}").Get(context.Background(), "repos/acme/widget")
	if err != nil || status != 203 || string(body) != `{"id":1}` {
		t.Fatalf("GET status=%d body=%s err=%v", status, body, err)
	}
	status, _, err = respond("[HTTP/2.0 200 OK\r\nX-Github-Request-Id: page-1\r\n\r\n[{\"id\":1}],HTTP/2.0 203 Non-Authoritative Information\r\nX-Github-Request-Id: page-2\r\n\r\n[{\"id\":2}]]").SlurpPages(context.Background(), "repos/acme/widget/pulls/3/reviews")
	if err != nil || status != 203 {
		t.Fatalf("paginated status=%d err=%v", status, err)
	}
	// GitHub answers review creation with 200; the hardcoded 201 is only the
	// fallback for runners that return no --include frame.
	resp, err := respond("HTTP/2.0 200 OK\r\nX-Github-Request-Id: post-1\r\n\r\n{\"id\":1}").Post(context.Background(), "repos/acme/widget/pulls/3/reviews", []byte(`{}`), nil)
	if err != nil || resp.Status != 200 || string(resp.Body) != `{"id":1}` {
		t.Fatalf("POST status=%d body=%s err=%v", resp.Status, resp.Body, err)
	}
	status, _, err = respond(`{"id":1}`).Get(context.Background(), "repos/acme/widget")
	if err != nil || status != 200 {
		t.Fatalf("frameless GET status=%d err=%v", status, err)
	}
}

func TestPostInvalidKeepsRequestIdentity(t *testing.T) {
	body := `{"id":"PRIVATE_NOT_A_NUMBER"}`
	c := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
		return []byte("HTTP/2.0 200 OK\r\nX-Github-Request-Id: post-accepted\r\n\r\n" + body), nil
	}}
	resp, err := c.Post(context.Background(), "repos/acme/widget/pulls/3/reviews?private=1", []byte(`{}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "finalize"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	err = resp.Invalid(logctx.With(context.Background(), "run_id", "abcdefghijklmnop"), "GitHub review identity is invalid")
	var record struct {
		Level      string `json:"level"`
		Msg        string `json:"msg"`
		Operation  string `json:"operation"`
		Endpoint   string `json:"endpoint"`
		RequestID  string `json:"github_request_id"`
		HTTPStatus int    `json:"github_status"`
		Detail     string `json:"detail"`
		RunID      string `json:"run_id"`
		Stage      string `json:"component"`
	}
	if json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &record) != nil || record.Level != "WARN" || record.Msg != "github_invalid_response" ||
		record.RunID != "abcdefghijklmnop" || record.Stage != "finalize" ||
		record.Operation != "POST" || record.Endpoint != "repos/acme/widget/pulls/3/reviews" || record.RequestID != "post-accepted" || record.HTTPStatus != 200 ||
		!strings.Contains(record.Detail, "GitHub review identity is invalid") || strings.Contains(logs.String(), "PRIVATE_") {
		t.Fatalf("invalid-response record: %s", logs.String())
	}
	var request *RequestError
	if !errors.As(err, &request) || request.RequestID != "post-accepted" || request.Diagnostic.Status != 200 ||
		request.Operation != "POST" || request.Endpoint != "repos/acme/widget/pulls/3/reviews" || request.Transport != "response_validation" ||
		request.ResponseSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(body))) || request.ResponseBytes != len(body) {
		t.Fatalf("invalid POST response lost request identity: %+v", request)
	}
	if !strings.Contains(err.Error(), "GitHub review identity is invalid") || strings.Contains(err.Error(), "PRIVATE_") || strings.Contains(err.Error(), "private=1") {
		t.Fatalf("unsafe or unspecific diagnostic: %v", err)
	}
}

func TestViewerLoginInvalidBodyKeepsRequestIdentity(t *testing.T) {
	c := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
		return []byte("HTTP/2.0 200 OK\r\nX-Github-Request-Id: gql-invalid\r\n\r\n{\"data\":{\"viewer\":{\"login\":\"has space\"}}}"), nil
	}}
	_, err := c.ViewerLogin(context.Background())
	var request *RequestError
	if !errors.As(err, &request) || request.RequestID != "gql-invalid" || request.Diagnostic.Status != 200 || !strings.Contains(err.Error(), "identity is invalid") {
		t.Fatalf("invalid GraphQL identity lost request identity: %v", err)
	}
}

// The write check is the last thing before gh starts: it runs after the
// executable is found, and when it refuses, no process is started and its
// error is returned unchanged.
func TestPostChecksImmediatelyBeforeStartingGh(t *testing.T) {
	// A space in the directory must not break the fake gh's marker.
	dir := filepath.Join(t.TempDir(), "with space")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	started := filepath.Join(dir, "started")
	gh := filepath.Join(dir, "gh")
	if err := os.WriteFile(gh, []byte("#!/bin/sh\n: > \"${0%/*}/started\"\nprintf 'HTTP/2.0 201 Created\\r\\n\\r\\n{}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	refused := errors.New("lifecycle registration refused this write")
	for _, c := range []struct {
		name    string
		path    string
		check   error
		checked bool
		start   bool
	}{
		{name: "allowed", path: dir, checked: true, start: true},
		{name: "refused", path: dir, check: refused, checked: true},
		{name: "gh not installed", path: t.TempDir()},
	} {
		t.Run(c.name, func(t *testing.T) {
			_ = os.Remove(started)
			t.Setenv("PATH", c.path)
			checked := false
			_, err := Client{}.Post(context.Background(), "repos/acme/widget/pulls/3/reviews", []byte(`{}`), func(context.Context) error {
				checked = true
				return c.check
			})
			_, statErr := os.Stat(started)
			if checked != c.checked || (statErr == nil) != c.start {
				t.Fatalf("checked=%v started=%v err=%v", checked, statErr == nil, err)
			}
			if c.check != nil && err != c.check {
				t.Fatalf("refusal returned %v, want it unchanged", err)
			}
		})
	}
}

// PR #180 review: GitHub's response headers are remote values, so one that is
// not an identifier reaches neither the record's fields nor its detail.
func TestInvalidResponseScreensGitHubHeaders(t *testing.T) {
	c := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
		return []byte("HTTP/2.0 200 OK\r\nX-Github-Request-Id: PRIVATE<id>\r\nRetry-After: PRIVATE\"later\"\r\nX-Ratelimit-Remaining: 7\r\n\r\n{}"), nil
	}}
	resp, err := c.Post(context.Background(), "repos/acme/widget/pulls/3/reviews", []byte(`{}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "finalize"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	err = resp.Invalid(context.Background(), "GitHub review identity is invalid")
	// The returned error keeps main's projection of the headers; only the log
	// line applies the identifier screen.
	var request *RequestError
	if !errors.As(err, &request) || request.RequestID != "PRIVATE<id>" || request.RetryAfter != `PRIVATE"later"` || request.RateLimitRemaining != "7" {
		t.Fatalf("stored projection changed: %+v", request)
	}
	var record map[string]any
	if e := json.Unmarshal(logs.Bytes(), &record); e != nil || record["msg"] != "github_invalid_response" {
		t.Fatalf("record = %s", logs.String())
	}
	if strings.Contains(logs.String(), "PRIVATE") || record["github_request_id"] != nil ||
		!strings.Contains(fmt.Sprint(record["detail"]), "request_id=unavailable") || !strings.Contains(fmt.Sprint(record["detail"]), "rate_remaining=7") {
		t.Fatalf("record = %s", logs.String())
	}
}
