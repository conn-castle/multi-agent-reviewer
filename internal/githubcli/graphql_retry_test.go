package githubcli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func fmtResponse(status int, body string) string {
	return fmt.Sprintf("HTTP/2.0 %d Error\r\nX-Github-Request-Id: test-request\r\n\r\n%s", status, body)
}

func TestGraphQLReadRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, body                  string
		status, failures, wantCalls int
		wantSuccess                 bool
	}{
		{"gateway", "{}", 503, 1, 2, true},
		{"exhausted", "{}", 504, 3, 3, false},
		{"permission", `{"errors":[{"type":"FORBIDDEN","message":"denied"}]}`, 403, 1, 1, false},
		{"invalid-query", `{"errors":[{"type":"BAD_USER_INPUT","message":"invalid"}]}`, 200, 1, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			payload := []byte(`{"query":"query { viewer { login } }"}`)
			c := Client{Run: func(_ context.Context, _ string, _ []string, opts RunOpts) ([]byte, error) {
				calls++
				if string(opts.Stdin) != string(payload) {
					t.Fatal("request changed during retry")
				}
				if calls <= tc.failures {
					return []byte(fmtResponse(tc.status, tc.body)), &CommandError{Name: "gh", ExitCode: 1, Stderr: []byte("PRIVATE_STDERR")}
				}
				return []byte(`{"data":{"viewer":{"login":"example"}}}`), nil
			}}
			body, err := c.GraphQLRead(context.Background(), payload)
			if calls != tc.wantCalls || (err == nil) != tc.wantSuccess {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
			if tc.wantSuccess && !strings.Contains(string(body), "example") {
				t.Fatal("lost successful response")
			}
			if err != nil {
				var failure *RequestError
				if !errors.As(err, &failure) || failure.RequestID != "test-request" || strings.Contains(err.Error(), "PRIVATE_STDERR") {
					t.Fatalf("lost/unsafe diagnostics: %v", err)
				}
			}
		})
	}
}

func TestGraphQLMutationIsNotRetried(t *testing.T) {
	calls := 0
	c := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
		calls++
		return []byte(fmtResponse(503, "{}")), &CommandError{Name: "gh", ExitCode: 1}
	}}
	_, err := c.GraphQL(context.Background(), []byte(`{"query":"mutation { example }"}`))
	if err == nil || calls != 1 {
		t.Fatalf("mutation replayed: calls=%d err=%v", calls, err)
	}
}
