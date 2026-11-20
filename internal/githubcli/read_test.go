package githubcli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestRESTReadRecoversTransientFailures(t *testing.T) {
	for _, status := range []int{500, 502, 503, 504} {
		for _, paginate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/%v", status, paginate), func(t *testing.T) {
				t.Parallel()
				calls := 0
				c := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
					calls++
					if calls < 3 {
						return []byte(fmt.Sprintf("HTTP/2.0 %d Error\r\nX-Github-Request-Id: retry-123\r\n\r\n{}", status)), &CommandError{Name: "gh", ExitCode: 1}
					}
					return []byte(`[[{"id":7}]]`), nil
				}}
				read := c.Get
				if paginate {
					read = c.SlurpPages
				}
				gotStatus, body, err := read(context.Background(), "repos/acme/widget/rulesets")
				if err != nil || gotStatus != 200 || calls != 3 || string(body) != `[[{"id":7}]]` {
					t.Fatalf("status=%d calls=%d body=%s err=%v", gotStatus, calls, body, err)
				}
			})
		}
	}
}

func TestRESTReadExhaustionPreservesSafeDiagnostic(t *testing.T) {
	calls := 0
	c := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
		calls++
		return []byte("HTTP/2.0 504 Gateway Timeout\r\nX-Github-Request-Id: last-request\r\nAuthorization: secret\r\n\r\n{}"), &CommandError{Name: "gh", ExitCode: 1, Stderr: []byte("private stderr")}
	}}
	_, _, err := c.Get(context.Background(), "repos/acme/widget/rulesets")
	var failure *RequestError
	if calls != 3 || !errors.As(err, &failure) || failure.RequestID != "last-request" || failure.Diagnostic.Status != 504 || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "private stderr") {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestRESTReadDoesNotRetryPermanentFailures(t *testing.T) {
	for _, status := range []int{400, 401, 403, 404, 422, 429} {
		calls := 0
		c := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
			calls++
			return []byte(fmt.Sprintf("HTTP/2.0 %d Error\r\n\r\n{}", status)), &CommandError{Name: "gh", ExitCode: 1}
		}}
		_, _, err := c.Get(context.Background(), "repos/acme/widget")
		if err == nil || calls != 1 {
			t.Fatalf("status=%d calls=%d err=%v", status, calls, err)
		}
	}
}

func TestRESTReadCancellationStopsRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	c := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
		calls++
		cancel()
		return nil, context.DeadlineExceeded
	}}
	_, _, err := c.Get(ctx, "repos/acme/widget")
	if err == nil || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestRESTReadCancellationInterruptsBackoff(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	calls := 0
	c := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
		calls++
		return nil, &CommandError{Name: "gh", ExitCode: 1, Stderr: []byte("connection reset by peer")}
	}}
	_, _, err := c.Get(ctx, "repos/acme/widget")
	if !errors.Is(err, context.DeadlineExceeded) || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestRESTReadRecoversTransportTimeout(t *testing.T) {
	calls := 0
	c := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
		calls++
		if calls == 1 {
			return nil, &CommandError{Name: "gh", ExitCode: 1, Stderr: []byte("Client.Timeout exceeded while awaiting headers")}
		}
		return []byte(`{}`), nil
	}}
	_, _, err := c.Get(context.Background(), "repos/acme/widget")
	if err != nil || calls != 2 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestRESTMutationIsNotReplayed(t *testing.T) {
	calls := 0
	c := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
		calls++
		return []byte("HTTP/2.0 503 Error\r\n\r\n{}"), &CommandError{Name: "gh", ExitCode: 1}
	}}
	_, err := c.Post(context.Background(), "repos/acme/widget/issues", []byte(`{"title":"test"}`), nil)
	if err == nil || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestRESTReadDoesNotRetryOutputLimit(t *testing.T) {
	calls := 0
	c := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
		calls++
		return []byte("HTTP/2.0 503 Error\r\n\r\n{}"), &CommandError{Name: "gh", ExitCode: 1, StdoutOverflow: true}
	}}
	_, _, err := c.Get(context.Background(), "repos/acme/widget")
	if err == nil || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}
