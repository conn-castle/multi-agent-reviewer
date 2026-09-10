package githubcli

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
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
	status, body, err := client.Post(context.Background(), "repos/acme/widget/pulls/3/reviews", payload)
	if err != nil || status == 0 {
		t.Fatalf("status=%d err=%v", status, err)
	}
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
	_, got, err := client.Slurp(context.Background(), "repos/acme/widget/pulls/3/reviews")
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
	if _, _, err := client.Slurp(context.Background(), "repos/acme/widget/pulls/3/reviews"); err == nil {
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

func TestParseDiagnosticAllowlistsFields(t *testing.T) {
	diag := ParseDiagnostic(422, []byte(`{"message":"Cannot approve your own pull request","errors":[{"resource":"PullRequestReview","field":"event","code":"invalid","message":"secret ghp_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}]}`))
	if !strings.Contains(diag.Error(), "Cannot approve your own pull request") {
		t.Fatalf("diag=%s", diag.Error())
	}
	if diag.Resource != "PullRequestReview" || diag.Field != "event" || diag.Code != "invalid" {
		t.Fatalf("diag=%+v", diag)
	}
	if strings.Contains(diag.Error(), "ghp_") {
		t.Fatal("diagnostic echoed arbitrary error text")
	}
}

func TestParseDiagnosticAcceptsStringErrors(t *testing.T) {
	diag := ParseDiagnostic(422, []byte(`{"message":"Validation Failed","errors":["Line could not be resolved","token ghp_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"]}`))
	if !strings.Contains(diag.Error(), "Line could not be resolved") || !strings.Contains(diag.Error(), "HTTP 422") {
		t.Fatalf("diag=%s", diag.Error())
	}
	if strings.Contains(diag.Error(), "ghp_") {
		t.Fatal("diagnostic echoed a secret-bearing string error")
	}
}

func TestGraphQLTreatsHTTP200ErrorsAsFailure(t *testing.T) {
	client := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
		return []byte(`{"data":null,"errors":[{"type":"UNPROCESSABLE","message":"Could not add pull request review thread","path":["addPullRequestReviewThread"]}]}`), nil
	}}
	_, err := client.GraphQL(context.Background(), []byte(`{"query":"mutation { addPullRequestReviewThread }"}`))
	var request *RequestError
	if err == nil || !errors.As(err, &request) || !strings.Contains(err.Error(), "Could not add pull request review thread") {
		t.Fatalf("err=%v", err)
	}
}

func TestGraphQLIncludeHeadersSurviveOnForbidden(t *testing.T) {
	var gotArgs []string
	raw := []byte("HTTP/2.0 403 Forbidden\r\nX-Github-Request-Id: gql-456\r\n\r\n{\"errors\":[{\"type\":\"FORBIDDEN\",\"message\":\"Resource not accessible by integration\"}]}")
	client := Client{Run: func(_ context.Context, _ string, args []string, _ RunOpts) ([]byte, error) {
		gotArgs = append([]string(nil), args...)
		return raw, &CommandError{Name: "gh", ExitCode: 1}
	}}
	_, err := client.GraphQL(context.Background(), []byte(`{"query":"query { viewer { login } }"}`))
	var request *RequestError
	if !containsArg(gotArgs, "--include") || !errors.As(err, &request) || request.RequestID != "gql-456" || request.Transport != "http" {
		t.Fatalf("lost GraphQL headers: %v args=%v", err, gotArgs)
	}
	if !strings.Contains(err.Error(), "Resource not accessible") {
		t.Fatalf("lost envelope: %v", err)
	}
}

func TestGraphQLHonorsContextBeforeEnvelope(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	envelope := []byte(`{"data":null,"errors":[{"type":"UNPROCESSABLE","message":"Could not add pull request review thread","path":["addPullRequestReviewThread"]}]}`)
	client := Client{Run: func(ctx context.Context, _ string, _ []string, _ RunOpts) ([]byte, error) {
		return envelope, ctx.Err()
	}}
	_, err := client.GraphQL(ctx, []byte(`{"query":"mutation { addPullRequestReviewThread }"}`))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v", err)
	}
	if err != nil && strings.Contains(err.Error(), "Could not add pull request review thread") {
		t.Fatalf("masked timeout as GraphQL error: %v", err)
	}
}

func TestDeleteUsesDeleteMethod(t *testing.T) {
	var gotArgs []string
	client := Client{Run: func(_ context.Context, _ string, args []string, _ RunOpts) ([]byte, error) {
		gotArgs = append([]string(nil), args...)
		return nil, nil
	}}
	status, _, err := client.Delete(context.Background(), "repos/acme/widget/pulls/3/reviews/9")
	if err != nil || status != 204 {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if methodOf(gotArgs) != "DELETE" {
		t.Fatalf("args=%v", gotArgs)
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
