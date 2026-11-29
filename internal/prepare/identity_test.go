package prepare

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func TestResolveAdmissionIdentityHTTPBoundary(t *testing.T) {
	for _, tc := range []struct {
		name          string
		failureStatus int
		failures      int32
		wantRequests  int32
		wantError     bool
	}{
		{name: "success", wantRequests: 1},
		{name: "not found", failureStatus: 404, failures: 1, wantRequests: 1, wantError: true},
		{name: "unauthorized", failureStatus: 401, failures: 1, wantRequests: 1, wantError: true},
		{name: "forbidden with rate limit", failureStatus: 403, failures: 1, wantRequests: 1, wantError: true},
		{name: "too many requests", failureStatus: 429, failures: 1, wantRequests: 1, wantError: true},
		{name: "unprocessable", failureStatus: 422, failures: 1, wantRequests: 1, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/repos/acme/widget/pulls/3" || r.Header.Get("Authorization") != "Bearer synthetic" || r.UserAgent() == "" {
					t.Error("wrong request")
				}
				attempt := requests.Add(1)
				w.Header().Set("X-Github-Request-Id", fmt.Sprintf("github-request-%d", attempt))
				if attempt <= tc.failures {
					if tc.failureStatus == http.StatusForbidden || tc.failureStatus == http.StatusTooManyRequests {
						w.Header().Set("Retry-After", "60")
						w.Header().Set("X-RateLimit-Remaining", "0")
						w.Header().Set("X-RateLimit-Reset", "12345")
					}
					w.WriteHeader(tc.failureStatus)
					fmt.Fprint(w, "secret-server-response")
					return
				}
				fmt.Fprintf(w, `{"number":3,"base":{"sha":%q,"repo":{"id":42,"full_name":"acme/widget"}},"head":{"sha":%q}}`, strings.Repeat("a", 40), strings.Repeat("b", 40))
			}))
			defer server.Close()
			ctx := telemetry.Local(t.Context(), "admission", "abcdefghijklmnop")
			identity, err := ResolveIdentity(ctx, server.Client(), server.URL, "synthetic", "acme/widget", 3)
			if got := requests.Load(); got != tc.wantRequests {
				t.Fatalf("HTTP requests = %d, want %d (error: %v)", got, tc.wantRequests, err)
			}
			if !tc.wantError {
				if err != nil || identity.RepositoryID != 42 || identity.Head != strings.Repeat("b", 40) || identity.Base != strings.Repeat("a", 40) {
					t.Fatal(identity, err)
				}
			} else {
				rateLimit := "retry_after=unavailable rate_remaining=unavailable rate_reset=unavailable"
				if tc.failureStatus == http.StatusForbidden || tc.failureStatus == http.StatusTooManyRequests {
					rateLimit = "retry_after=60 rate_remaining=0 rate_reset=12345"
				}
				want := fmt.Sprintf("GitHub GET /repos/acme/widget/pulls/3: GitHub request failed (HTTP %d); http_status=%d transport=http request_id=github-request-%d %s response_bytes=0 response_sha256=unavailable",
					tc.failureStatus, tc.failureStatus, tc.wantRequests, rateLimit)
				if err == nil || err.Error() != want {
					t.Fatalf("error = %v, want %q", err, want)
				}
			}
			if logs.Len() != 0 {
				t.Fatalf("admission identity call emitted redundant logs: %s", &logs)
			}
		})
	}
}

func TestResolveIdentityRepeatsTheReadAfterAServerError(t *testing.T) {
	for _, tc := range []struct {
		name         string
		failures     int
		wantRequests int
		wantStatus   int
	}{
		{name: "recovers", failures: 1, wantRequests: 2},
		{name: "recovers on the last attempt", failures: 2, wantRequests: 3},
		{name: "persistent", failures: 3, wantRequests: 3, wantStatus: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The bubble's clock skips the waits between attempts.
			synctest.Test(t, func(t *testing.T) {
				requests := 0
				client := &http.Client{Transport: identityTransport(func(*http.Request) (*http.Response, error) {
					requests++
					response := httptest.NewRecorder()
					response.Header().Set("X-Github-Request-Id", fmt.Sprintf("github-request-%d", requests))
					if requests <= tc.failures {
						response.WriteHeader(http.StatusInternalServerError)
						return response.Result(), nil
					}
					fmt.Fprintf(response, `{"number":3,"base":{"sha":%q,"repo":{"id":42,"full_name":"acme/widget"}},"head":{"sha":%q}}`, strings.Repeat("a", 40), strings.Repeat("b", 40))
					return response.Result(), nil
				})}
				identity, err := ResolveIdentity(t.Context(), client, "https://github.test", "synthetic", "acme/widget", 3)
				if requests != tc.wantRequests {
					t.Fatalf("requests = %d, want %d (error: %v)", requests, tc.wantRequests, err)
				}
				if tc.wantStatus == 0 {
					if err != nil || identity.RepositoryID != 42 {
						t.Fatal(identity, err)
					}
					return
				}
				var requestErr *githubcli.RequestError
				if !errors.As(err, &requestErr) || requestErr.Diagnostic.Status != tc.wantStatus || requestErr.RequestID != fmt.Sprintf("github-request-%d", requests) {
					t.Fatalf("error = %v, want HTTP %d from the last request", err, tc.wantStatus)
				}
			})
		})
	}
}

func TestResolveIdentityReportsGitHubsAnswerWhenTimeRunsOut(t *testing.T) {
	for _, tc := range []struct {
		name         string
		firstAnswer  time.Duration
		wantRequests int
	}{
		{name: "during the wait", firstAnswer: 9500 * time.Millisecond, wantRequests: 1},
		{name: "during the next request", firstAnswer: time.Second, wantRequests: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				requests := 0
				client := &http.Client{Transport: identityTransport(func(req *http.Request) (*http.Response, error) {
					requests++
					if requests > 1 {
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					time.Sleep(tc.firstAnswer)
					response := httptest.NewRecorder()
					response.Header().Set("X-Github-Request-Id", "github-request-1")
					response.WriteHeader(http.StatusBadGateway)
					return response.Result(), nil
				})}
				started := time.Now()
				_, err := ResolveIdentity(t.Context(), client, "https://github.test", "synthetic", "acme/widget", 3)
				var requestErr *githubcli.RequestError
				if requests != tc.wantRequests || time.Since(started) != 10*time.Second || !errors.Is(err, context.DeadlineExceeded) ||
					!errors.As(err, &requestErr) || requestErr.Diagnostic.Status != http.StatusBadGateway || requestErr.RequestID != "github-request-1" {
					t.Fatalf("requests = %d after %s, error = %v; want %d requests, 10s, the deadline and HTTP 502 from github-request-1", requests, time.Since(started), err, tc.wantRequests)
				}
			})
		})
	}
}

func TestResolveIdentityReportsAnAnswerWhoseBodyStalls(t *testing.T) {
	for _, status := range []int{http.StatusBadGateway, http.StatusOK} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := &http.Client{Transport: identityTransport(func(req *http.Request) (*http.Response, error) {
					header := http.Header{}
					header.Set("X-Github-Request-Id", "github-request-1")
					return &http.Response{StatusCode: status, Header: header, Body: stalledBody{req.Context()}}, nil
				})}
				_, err := ResolveIdentity(t.Context(), client, "https://github.test", "synthetic", "acme/widget", 3)
				var requestErr *githubcli.RequestError
				if !errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &requestErr) || requestErr.Diagnostic.Status != status || requestErr.RequestID != "github-request-1" {
					t.Fatalf("error = %v, want the deadline and HTTP %d from github-request-1", err, status)
				}
			})
		})
	}
}

func TestResolveIdentitySucceedsWhenTheCallerCancelsAsTheAnswerArrives(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		requests := 0
		client := &http.Client{Transport: identityTransport(func(*http.Request) (*http.Response, error) {
			requests++
			response := httptest.NewRecorder()
			if requests == 1 {
				response.WriteHeader(http.StatusBadGateway)
				return response.Result(), nil
			}
			fmt.Fprintf(response, `{"number":3,"base":{"sha":%q,"repo":{"id":42,"full_name":"acme/widget"}},"head":{"sha":%q}}`, strings.Repeat("a", 40), strings.Repeat("b", 40))
			cancel()
			return response.Result(), nil
		})}
		identity, err := ResolveIdentity(ctx, client, "https://github.test", "synthetic", "acme/widget", 3)
		if err != nil || identity.RepositoryID != 42 {
			t.Fatal(identity, err)
		}
	})
}

// stalledBody sends nothing until the request's context ends.
type stalledBody struct{ ctx context.Context }

func (body stalledBody) Read([]byte) (int, error) {
	<-body.ctx.Done()
	return 0, body.ctx.Err()
}

func (stalledBody) Close() error { return nil }

type identityTransport func(*http.Request) (*http.Response, error)

func (transport identityTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestResolveIdentityExtractsAndValidatesAuthor(t *testing.T) {
	head := strings.Repeat("b", 40)
	base := strings.Repeat("a", 40)

	t.Run("extracts valid author and max safe int", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			user string
			want PullAuthor
		}{
			{"dependabot", `{"id":49699333,"login":"dependabot[bot]","type":"Bot"}`, PullAuthor{ID: 49699333, Login: "dependabot[bot]", Type: "Bot"}},
			{"max_safe_int", `{"id":9007199254740991,"login":"alice","type":"User"}`, PullAuthor{ID: 9007199254740991, Login: "alice", Type: "User"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				client := &http.Client{Transport: identityTransport(func(*http.Request) (*http.Response, error) {
					rec := httptest.NewRecorder()
					fmt.Fprintf(rec, `{"number":3,"base":{"sha":%q,"repo":{"id":42,"full_name":"acme/widget"}},"head":{"sha":%q},"user":%s}`, base, head, tc.user)
					return rec.Result(), nil
				})}
				id, err := ResolveIdentity(t.Context(), client, "https://github.test", "synthetic", "acme/widget", 3)
				if err != nil || id.Author == nil || *id.Author != tc.want {
					t.Fatalf("got author=%+v, err=%v, want %+v", id.Author, err, tc.want)
				}
			})
		}
	})

	t.Run("rejects invalid author id", func(t *testing.T) {
		for _, user := range []string{
			`{"id":0,"login":"alice","type":"User"}`,
			`{"id":-1,"login":"alice","type":"User"}`,
			`{"id":9007199254740992,"login":"alice","type":"User"}`,
			`{"id":1.5,"login":"alice","type":"User"}`,
			`{"login":"alice","type":"User"}`,
		} {
			client := &http.Client{Transport: identityTransport(func(*http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				fmt.Fprintf(rec, `{"number":3,"base":{"sha":%q,"repo":{"id":42,"full_name":"acme/widget"}},"head":{"sha":%q},"user":%s}`, base, head, user)
				return rec.Result(), nil
			})}
			if _, err := ResolveIdentity(t.Context(), client, "https://github.test", "synthetic", "acme/widget", 3); err == nil {
				t.Fatalf("accepted invalid user payload %s", user)
			}
		}
	})
}

func TestIsGenuineDependabot(t *testing.T) {
	if !IsGenuineDependabot(49699333, "Bot", "dependabot[bot]") || !IsGenuineDependabot(49699333, "Bot", "Dependabot[bot]") {
		t.Fatal("genuine dependabot rejected")
	}
	for _, tc := range []struct {
		id         int64
		typ, login string
	}{
		{123, "Bot", "dependabot[bot]"},
		{49699333, "User", "dependabot[bot]"},
		{49699333, "Bot", "dependabot"},
	} {
		if IsGenuineDependabot(tc.id, tc.typ, tc.login) {
			t.Fatalf("spoofed dependabot accepted: %+v", tc)
		}
	}
}
