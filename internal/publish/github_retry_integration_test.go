package publish

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
)

// Use the production gh boundary so a real server response exercises both
// GitHub's HTTP behavior and gh's exit status and response framing.
func TestPublishReconcilesAmbiguousReviewPOST(t *testing.T) {
	if os.Getenv("MAR_SERVICE_QUALIFICATION") != "1" {
		t.Skip("service qualification test")
	}
	if _, err := exec.LookPath("gh"); err != nil {
		t.Fatal("qualification requires gh:", err)
	}
	for _, tc := range []struct {
		name                         string
		failedPOSTs                  int
		postStatus                   int
		listStatus                   int
		acceptedPOST, hiddenListings int
		disconnect                   bool
		retryAfter                   string
		wantRequests                 string
		wantCreated                  bool
		wantReused                   bool
		wantStatus                   int
	}{
		{name: "502 then success", failedPOSTs: 1, postStatus: 502, retryAfter: "2", wantRequests: "GET POST GET GET POST", wantCreated: true},
		{name: "502 after acceptance", failedPOSTs: 1, postStatus: 502, acceptedPOST: 1, wantRequests: "GET POST GET", wantReused: true},
		{name: "502 with a stale review listing", failedPOSTs: 1, postStatus: 502, acceptedPOST: 1, hiddenListings: 1, wantRequests: "GET POST GET GET", wantReused: true},
		{name: "connection lost after acceptance", failedPOSTs: 1, acceptedPOST: 1, disconnect: true, wantRequests: "GET POST GET", wantReused: true},
		{name: "201 body interrupted", failedPOSTs: 1, acceptedPOST: 1, postStatus: 201, disconnect: true, wantRequests: "GET POST GET", wantCreated: true},
		{name: "201 body interrupted and marker unavailable", failedPOSTs: 1, acceptedPOST: 1, postStatus: 201, disconnect: true, hiddenListings: 2, wantRequests: "GET POST GET GET", wantCreated: true, wantStatus: 201},
		{name: "persistent 502", failedPOSTs: 100, postStatus: 502, wantRequests: "GET POST GET GET POST GET GET POST GET GET", wantStatus: 502},
		{name: "reconciliation failed", failedPOSTs: 1, postStatus: 502, listStatus: 403, wantRequests: "GET POST GET", wantStatus: 502},
		{name: "accepted before retry after exceeds deadline", failedPOSTs: 1, postStatus: 502, acceptedPOST: 1, retryAfter: "3600", wantRequests: "GET POST GET", wantReused: true},
		{name: "retry date exceeds deadline", failedPOSTs: 1, postStatus: 502, retryAfter: time.Now().Add(time.Hour).UTC().Format(http.TimeFormat), wantRequests: "GET POST GET GET", wantStatus: 502},
		{name: "422 is terminal", failedPOSTs: 1, postStatus: 422, wantRequests: "GET POST", wantStatus: 422},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			var mu sync.Mutex
			var requests []string
			var posts int
			var firstPost, staleListing time.Time
			hiddenListings := tc.hiddenListings
			reviews := []map[string]any{}
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-GitHub-Request-Id", "local-publish-request")
				if r.Method == http.MethodPost && r.URL.Path == "/api/graphql" {
					_, _ = w.Write([]byte(`{"data":{"viewer":{"login":"publisher"}}}`))
					return
				}
				if r.URL.Path != "/api/v3/repos/acme/widget/pulls/3/reviews" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				requests = append(requests, r.Method)
				switch r.Method {
				case http.MethodGet:
					if posts > 0 && tc.listStatus != 0 {
						w.WriteHeader(tc.listStatus)
						return
					}
					if posts == 1 && tc.retryAfter == "2" && time.Since(firstPost) < 2*time.Second {
						t.Error("marker lookup ran before Retry-After elapsed")
					}
					visible := reviews
					if len(reviews) > 0 && hiddenListings > 0 {
						visible = reviews[:0]
						hiddenListings--
						staleListing = time.Now()
					} else if !staleListing.IsZero() && time.Since(staleListing) < 5*time.Second {
						t.Error("marker recheck left no time for the listing to catch up")
					}
					if err := json.NewEncoder(w).Encode(visible); err != nil {
						t.Error(err)
					}
				case http.MethodPost:
					var request ReviewRequest
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.CommitID != fx.run.HeadCommit ||
						request.Event != "COMMENT" || !HasExactMarker(request.Body, MarkerLine(fx.runID)) {
						t.Errorf("invalid review request: %+v, %v", request, err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					posts++
					if posts == 1 {
						firstPost = time.Now()
					}
					review := submittedReview(int64(len(reviews)+1), request.Body)
					if posts <= tc.failedPOSTs {
						if posts == tc.acceptedPOST {
							reviews = append(reviews, review)
						}
						if tc.disconnect {
							if tc.postStatus == 201 {
								w.Header().Set("Content-Length", "100")
								w.WriteHeader(http.StatusCreated)
								_, _ = w.Write([]byte(`{"id":`))
								if err := http.NewResponseController(w).Flush(); err != nil {
									t.Error(err)
									return
								}
							}
							conn, _, err := http.NewResponseController(w).Hijack()
							if err != nil {
								t.Error(err)
							} else {
								_ = conn.Close()
							}
							return
						}
						if tc.retryAfter != "" {
							w.Header().Set("Retry-After", tc.retryAfter)
						}
						w.WriteHeader(tc.postStatus)
						_, _ = w.Write([]byte(`{"message":"review POST failed"}`))
						return
					}
					reviews = append(reviews, review)
					w.WriteHeader(http.StatusCreated)
					if err := json.NewEncoder(w).Encode(review); err != nil {
						t.Error(err)
					}
				default:
					t.Errorf("unexpected request method: %s", r.Method)
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}))
			defer server.Close()
			ca := filepath.Join(t.TempDir(), "ca.pem")
			if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("SSL_CERT_FILE", ca)
			t.Setenv("GH_HOST", strings.TrimPrefix(server.URL, "https://"))
			t.Setenv("GH_ENTERPRISE_TOKEN", "synthetic-local-test-token")
			t.Setenv("GH_TOKEN", "")
			t.Setenv("GH_CONFIG_DIR", t.TempDir())

			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			db := NewMemoryDB()
			writeChecks := 0
			result, err := Run(ctx, fx.request(true), Deps{
				Store: fx.store, DB: db, Publisher: NewGitHubPublisher(githubcli.Run),
				AuthorizeWrite: func(context.Context) error {
					writeChecks++
					return nil
				},
			})
			mu.Lock()
			defer mu.Unlock()
			if want := strings.Fields(tc.wantRequests); !slices.Equal(requests, want) {
				t.Fatalf("requests = %v, want %v (result=%+v, err=%v)", requests, want, result, err)
			}
			if result.Created != tc.wantCreated || result.Reused != tc.wantReused {
				t.Fatalf("incorrect publication flags: %+v", result)
			}
			if tc.wantStatus != 0 {
				var request *githubcli.RequestError
				message := "GitHub review creation failed"
				switch tc.wantStatus {
				case 201:
					message = "GitHub accepted the review but its response could not be verified"
				case 422:
					message = "GitHub review rejected"
				}
				if publishError(t, err).Message != message || !errors.As(err, &request) ||
					request.Diagnostic.Status != tc.wantStatus || request.RequestID != "local-publish-request" {
					t.Fatalf("incorrect terminal classification: %v", err)
				}
				if tc.listStatus != 0 {
					diagnostic := err.Error()
					if !strings.Contains(diagnostic, "http_status=502") || !strings.Contains(diagnostic, "http_status=403") ||
						!strings.Contains(diagnostic, "GitHub marker lookup failed") {
						t.Fatalf("missing POST or lookup diagnosis: %v", err)
					}
				}
				if tc.wantCreated {
					if len(reviews) != 1 || result.Publication == nil || result.Publication.ReviewID != 0 {
						t.Fatalf("failure lost evidence of the accepted review: %+v, reviews=%d", result, len(reviews))
					}
				} else if len(reviews) != 0 || result.Publication != nil {
					t.Fatalf("failure reported a publication: %+v, reviews=%d", result, len(reviews))
				}
				if result.HistoryRunID != "" || len(db.Runs) != 0 || writeChecks != posts {
					t.Fatalf("failure wrote history: %+v, history=%d, write checks=%d", result, len(db.Runs), writeChecks)
				}
				return
			}
			if err != nil || len(reviews) != 1 || result.Publication == nil || result.Publication.ReviewID != 1 ||
				result.HistoryRunID != fx.runID || writeChecks != posts+1 {
				t.Fatalf("incorrect publication: %+v, reviews=%d, write checks=%d, err=%v", result, len(reviews), writeChecks, err)
			}
			stored, err := db.ExistingPublication(ctx, fx.runID)
			if err != nil || stored == nil || *stored != *result.Publication {
				t.Fatalf("incorrect publication record: %+v, err=%v", stored, err)
			}
		})
	}
}
