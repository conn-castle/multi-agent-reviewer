package githubcli

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

func TestRequestFailureCarriesSafeHeadersAndPrimaryCause(t *testing.T) {
	raw := []byte("HTTP/2.0 429 Too Many Requests\r\nX-Github-Request-Id: ABCD:1234\r\nRetry-After: 60\r\nX-Ratelimit-Remaining: 0\r\nX-Ratelimit-Reset: 12345\r\nAuthorization: Bearer never-print-this\r\n\r\n{\"message\":\"API rate limit exceeded\"}")
	c := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
		return raw, &CommandError{Name: "gh", ExitCode: 1}
	}}
	status, body, err := c.Get(context.Background(), "repos/acme/repo/pulls/1?private=do-not-log")
	var request *RequestError
	if status != 429 || !errors.As(err, &request) || request.RequestID != "ABCD:1234" || request.RetryAfter != "60" || request.RateLimitRemaining != "0" {
		t.Fatalf("lost HTTP cause: %d %v", status, err)
	}
	if strings.Contains(string(body), "Authorization") || strings.Contains(err.Error(), "never-print") || strings.Contains(err.Error(), "do-not-log") {
		t.Fatal("unsafe diagnostic")
	}
}

func TestRetryDelaySaturatesOnlyValidNumbers(t *testing.T) {
	for _, tc := range []struct {
		header string
		want   time.Duration
	}{
		{"184467440737095516160x", 0},
		{"184467440737095516160", time.Duration(math.MaxInt64)},
	} {
		err := HTTPFailure("POST", "/reviews", 502, map[string][]string{"Retry-After": {tc.header}}, nil, nil)
		var request *RequestError
		if !errors.As(err, &request) {
			t.Fatalf("expected GitHub request error, got %v", err)
		}
		if got := request.RetryDelay(); got != tc.want {
			t.Fatalf("Retry-After %q: got %v, want %v", tc.header, got, tc.want)
		}
	}
}

func TestCancelledRequestRetainsTransportCause(t *testing.T) {
	cause := &CommandError{Name: "gh", Cause: context.Canceled, Stderr: []byte("connection reset by peer")}
	c := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) { return nil, cause }}
	_, err := c.Post(context.Background(), "repos/acme/repo/pulls/1/reviews", []byte(`{}`), nil)
	var request *RequestError
	if !errors.Is(err, context.Canceled) || !errors.As(err, &request) || request.Transport != "cancelled" {
		t.Fatalf("lost cancellation: %v", err)
	}
}

func TestIncludedPaginatedHeadersDoNotChangeJSON(t *testing.T) {
	raw := []byte("[HTTP/2.0 200 OK\nX-Github-Request-Id: first\r\n\r\n[{\"message\":\"not a header,HTTP/2.0 403 Forbidden\\n\\n\"}]\n,HTTP/2.0 429 Too Many Requests\nX-Github-Request-Id: last\r\nRetry-After: 30\r\n\r\n{\"message\":\"rate limited\"}]")
	body, headers := responseBody(raw)
	if !json.Valid(body) || headers.Get("X-Github-Request-Id") != "last" || parseResponse(raw).failureStatus(errors.New("failed")) != 429 || !strings.Contains(string(body), "not a header,HTTP/") {
		t.Fatalf("lost pagination/error identity: %s %+v", body, headers)
	}
}

func TestOverflowKeepsOutputLimitWhenHTTPStatusIsPresent(t *testing.T) {
	raw := []byte("HTTP/2.0 200 OK\r\nX-Github-Request-Id: ABCD:1234\r\n\r\n{\"ok\":true}")
	c := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
		return raw, &CommandError{Name: "gh", StdoutOverflow: true, Stdout: raw}
	}}
	_, _, err := c.Get(context.Background(), "repos/acme/repo/pulls/1")
	var request *RequestError
	if !errors.As(err, &request) || request.Transport != "output_limit" {
		t.Fatalf("lost truncation: %v", err)
	}
}

func TestOverflowKeepsOutputLimitWhenDeadlineIsJoined(t *testing.T) {
	raw := []byte("HTTP/2.0 200 OK\r\nX-Github-Request-Id: ABCD:1234\r\n\r\n{\"ok\":true}")
	c := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
		return raw, &CommandError{Name: "gh", StdoutOverflow: true, Stdout: raw, Cause: context.DeadlineExceeded}
	}}
	_, _, err := c.Get(context.Background(), "repos/acme/repo/pulls/1")
	var request *RequestError
	if !errors.As(err, &request) || request.Transport != "output_limit" || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lost truncation under deadline: %v", err)
	}
}
