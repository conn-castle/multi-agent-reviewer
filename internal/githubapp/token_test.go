package githubapp

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

func TestReportingTokenHasOnlyReportingPermissions(t *testing.T) {
	key := testKey(t, false)
	want := map[string]string{"checks": "write", "pull_requests": "write"}
	for _, extra := range []bool{false, true} {
		t.Run(fmtBool(extra), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Repositories []string          `json:"repositories"`
					Permissions  map[string]string `json:"permissions"`
				}
				if json.NewDecoder(r.Body).Decode(&request) != nil || !reflect.DeepEqual(request.Permissions, want) || !reflect.DeepEqual(request.Repositories, []string{"repo"}) {
					t.Errorf("scope=%+v", request)
				}
				permissions := map[string]string{"checks": "write", "pull_requests": "write", "metadata": "read"}
				if extra {
					permissions["contents"] = "read"
				}
				w.WriteHeader(201)
				json.NewEncoder(w).Encode(map[string]any{"token": "test", "expires_at": time.Now().UTC().Add(30 * time.Minute).Format(time.RFC3339), "repository_selection": "selected", "repositories": []map[string]string{{"full_name": "acme/repo"}}, "permissions": permissions})
			}))
			defer server.Close()
			_, err := (Client{Config: Config{Owner: "acme", AppID: 1, InstallationID: 2}, APIURL: server.URL}).MintReporting(context.Background(), "repo", key)
			if (err != nil) != extra {
				t.Fatalf("extra=%v err=%v", extra, err)
			}
		})
	}
}

type mintTransportFixture struct {
	calls    int
	failures int
}

func (f *mintTransportFixture) RoundTrip(*http.Request) (*http.Response, error) {
	f.calls++
	if f.calls <= f.failures {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "synthetic DNS failure", Name: "fixture.invalid"}}
	}
	body, _ := json.Marshal(map[string]any{"token": "test", "expires_at": time.Now().UTC().Add(30 * time.Minute).Format(time.RFC3339),
		"repository_selection": "selected", "repositories": []map[string]string{{"full_name": "acme/repo"}},
		"permissions": map[string]string{"checks": "write", "pull_requests": "write"}})
	return &http.Response{StatusCode: 201, Body: io.NopCloser(strings.NewReader(string(body))), Header: make(http.Header)}, nil
}

func TestReportingMintTransportRetriesRecoverAndExhaust(t *testing.T) {
	key := testKey(t, false)
	for _, failures := range []int{2, 3} {
		fixture := &mintTransportFixture{failures: failures}
		client := Client{Config: Config{Owner: "acme", AppID: 1, InstallationID: 2}, HTTP: &http.Client{Transport: fixture}}
		token, err := client.MintReporting(context.Background(), "repo", key)
		if fixture.calls != 3 || (err == nil) != (failures == 2) {
			t.Fatalf("failures=%d calls=%d token=%q error=%v", failures, fixture.calls, token, err)
		}
		if failures == 3 && !errors.Is(err, ErrMintTransport) {
			t.Fatalf("missing mint transport classification: %v", err)
		}
	}
}

func fmtBool(value bool) string {
	if value {
		return "excess scope rejected"
	}
	return "exact scope accepted"
}

func TestMintScopesAndSignsInstallationToken(t *testing.T) {
	now := time.Date(2026, 8, 23, 20, 0, 0, 0, time.UTC)
	for name, privateKey := range map[string]string{"PKCS#1": testKey(t, false), "PKCS#8": testKey(t, true)} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if request.Method != http.MethodPost || request.URL.Path != "/app/installations/67890/access_tokens" || request.Header.Get("Accept") != apiAccept || request.Header.Get("X-GitHub-Api-Version") != apiVersion || request.Header.Get("User-Agent") != userAgent {
					t.Errorf("request did not use the pinned App boundary: %#v", request)
					return
				}
				assertJWTClaims(t, request.Header.Get("Authorization"), now)
				defer request.Body.Close()
				body, err := io.ReadAll(request.Body)
				if err != nil {
					t.Errorf("read request body: %v", err)
					return
				}
				if !strings.Contains(string(body), `"contents":"read"`) || !strings.Contains(string(body), `"pull_requests":"read"`) || strings.Contains(string(body), `"issues"`) || strings.Contains(string(body), `"checks"`) || strings.Contains(string(body), `"statuses"`) || strings.Contains(string(body), `"write"`) {
					t.Errorf("request scope = %s", body)
					return
				}
				w.Header().Set("content-type", "application/json")
				w.WriteHeader(http.StatusCreated)
				w.Write([]byte(`{"token":"token-value","expires_at":"2026-08-23T20:30:00Z","repository_selection":"selected","repositories":[{"full_name":"Conn-Castle/Repo"}],"permissions":{"contents":"read","metadata":"read","pull_requests":"read"}}`))
			}))
			defer server.Close()
			client := Client{Config: Config{Owner: "conn-castle", AppID: 12345, InstallationID: 67890}, APIURL: server.URL, Now: func() time.Time { return now }}
			token, err := client.Mint(context.Background(), "repo", privateKey)
			if err != nil || token != "token-value" {
				t.Fatalf("Mint = %q, %v", token, err)
			}
		})
	}
}

func assertJWTClaims(t *testing.T, authorization string, now time.Time) {
	t.Helper()
	parts := strings.Split(strings.TrimPrefix(authorization, "Bearer "), ".")
	if len(parts) != 3 {
		t.Errorf("authorization is not a three-part JWT")
		return
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Errorf("decode JWT claims: %v", err)
		return
	}
	var claims struct {
		Issuer   string `json:"iss"`
		IssuedAt int64  `json:"iat"`
		Expires  int64  `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Errorf("decode JWT claim shape: %v", err)
		return
	}
	if claims.Issuer != "12345" || claims.IssuedAt != now.Add(-jwtClockSkew).Unix() || claims.Expires != now.Add(jwtLifetime).Unix() {
		t.Errorf("JWT claims = %+v", claims)
	}
}

func TestMintRejectsUnsafeResponsesWithoutLeakingSecrets(t *testing.T) {
	now := time.Date(2026, 8, 23, 20, 0, 0, 0, time.UTC)
	responses := []string{
		`{"token":"secret-token","expires_at":"2026-08-23T20:30:00Z","repository_selection":"all","repositories":[{"full_name":"conn-castle/repo"}],"permissions":{"contents":"read"}}`,
		`{"token":"secret-token","expires_at":"2026-08-23T20:30:00Z","repository_selection":"selected","repositories":[{"full_name":"other/repo"}],"permissions":{"contents":"read"}}`,
		`{"token":"secret-token","expires_at":"2026-08-23T20:05:00Z","repository_selection":"selected","repositories":[{"full_name":"conn-castle/repo"}],"permissions":{"contents":"read"}}`,
		`{"token":"secret-token","expires_at":"2026-08-23T20:30:00Z","repository_selection":"selected","repositories":[{"full_name":"conn-castle/repo"}],"permissions":{"contents":"write"}}`,
		`{"token":"secret-token","expires_at":"2026-08-23T20:30:00Z","repository_selection":"selected","repositories":[{"full_name":"conn-castle/repo"}],"permissions":{"contents":"read","administration":"read"}}`,
		`{"token":"secret-token","expires_at":"2026-08-23T20:30:00Z","repository_selection":"selected","repositories":[{"full_name":"conn-castle/repo"}],"permissions":{"contents":"read","checks":"write"}}`,
	}
	for _, response := range responses {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(response))
		}))
		_, err := (Client{Config: Config{Owner: "conn-castle", AppID: 1, InstallationID: 2}, APIURL: server.URL, Now: func() time.Time { return now }}).Mint(context.Background(), "repo", testKey(t, false))
		server.Close()
		if !errors.Is(err, ErrMintFailed) || !errors.Is(err, ErrMintResponse) || strings.Contains(err.Error(), "secret-token") {
			t.Fatalf("unsafe response error = %v", err)
		}
	}
}

func TestMintAllowsTheBoundedRoundTripExpiryTolerance(t *testing.T) {
	now := time.Date(2026, 8, 23, 20, 0, 0, 900_000_000, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"token":"token-value","expires_at":"2026-08-23T21:00:00Z","repository_selection":"selected","repositories":[{"full_name":"conn-castle/repo"}],"permissions":{"contents":"read","pull_requests":"read"}}`))
	}))
	defer server.Close()
	client := Client{Config: Config{Owner: "conn-castle", AppID: 1, InstallationID: 2}, APIURL: server.URL, Now: func() time.Time { return now }}
	if token, err := client.Mint(context.Background(), "repo", testKey(t, false)); err != nil || token != "token-value" {
		t.Fatalf("Mint = %q, %v", token, err)
	}
}

func TestMintRejectsMissingOrExcessivePreparationPermissions(t *testing.T) {
	now := time.Date(2026, 8, 23, 20, 0, 0, 0, time.UTC)
	key := testKey(t, false)
	for _, permission := range []string{"contents", "pull_requests"} {
		for _, access := range []string{"", "write"} {
			t.Run(permission+"/"+access, func(t *testing.T) {
				permissions := map[string]string{"contents": "read", "pull_requests": "read"}
				if access == "" {
					delete(permissions, permission)
				} else {
					permissions[permission] = access
				}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(map[string]any{"token": "secret-token", "expires_at": "2026-08-23T20:30:00Z", "repository_selection": "selected", "repositories": []map[string]string{{"full_name": "conn-castle/repo"}}, "permissions": permissions})
				}))
				defer server.Close()
				_, err := (Client{Config: Config{Owner: "conn-castle", AppID: 1, InstallationID: 2}, APIURL: server.URL, Now: func() time.Time { return now }}).Mint(context.Background(), "repo", key)
				if !errors.Is(err, ErrMintResponse) || strings.Contains(err.Error(), "secret-token") {
					t.Fatalf("Mint error = %v", err)
				}
			})
		}
	}
}

func TestMintPublicationUsesOnlyPublicationScopes(t *testing.T) {
	now := time.Date(2026, 8, 23, 20, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			return
		}
		if !strings.Contains(string(body), `"pull_requests":"write"`) || !strings.Contains(string(body), `"contents":"read"`) || strings.Contains(string(body), `"checks"`) {
			t.Errorf("publication scope = %s", body)
			return
		}
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"token":"token-value","expires_at":"2026-08-23T20:30:00Z","repository_selection":"selected","repositories":[{"full_name":"conn-castle/repo"}],"permissions":{"contents":"read","pull_requests":"write","metadata":"read"}}`))
	}))
	defer server.Close()
	if token, err := (Client{Config: Config{Owner: "conn-castle", AppID: 1, InstallationID: 2}, APIURL: server.URL, Now: func() time.Time { return now }}).MintPublication(context.Background(), "repo", testKey(t, false)); err != nil || token != "token-value" {
		t.Fatalf("MintPublication = %q, %v", token, err)
	}
}

func TestMintAcceptsDotGithubRepository(t *testing.T) {
	now := time.Date(2026, 8, 23, 20, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			return
		}
		if !strings.Contains(string(body), `".github"`) {
			t.Errorf("request repository = %s", body)
			return
		}
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"token":"token-value","expires_at":"2026-08-23T20:30:00Z","repository_selection":"selected","repositories":[{"full_name":"conn-castle/.github"}],"permissions":{"contents":"read","metadata":"read","pull_requests":"read"}}`))
	}))
	defer server.Close()
	client := Client{Config: Config{Owner: "conn-castle", AppID: 12345, InstallationID: 67890}, APIURL: server.URL, Now: func() time.Time { return now }}
	token, err := client.Mint(context.Background(), ".github", testKey(t, false))
	if err != nil || token != "token-value" {
		t.Fatalf("Mint(.github) = %q, %v", token, err)
	}
}

func TestMintClassifiesSafeFailures(t *testing.T) {
	if _, err := (Client{}).Mint(context.Background(), "repo", "private"); !errors.Is(err, ErrMintConfiguration) {
		t.Fatalf("configuration error = %v", err)
	}
	if _, err := (Client{Config: Config{Owner: "conn-castle", AppID: 1, InstallationID: 2}}).Mint(context.Background(), "repo", "private"); !errors.Is(err, ErrMintPrivateKey) {
		t.Fatalf("private key error = %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "secret response", http.StatusForbidden) }))
	defer server.Close()
	_, err := (Client{Config: Config{Owner: "conn-castle", AppID: 1, InstallationID: 2}, APIURL: server.URL}).Mint(context.Background(), "repo", testKey(t, false))
	if !errors.Is(err, ErrMintStatus) || !strings.Contains(err.Error(), "HTTP 403") || strings.Contains(err.Error(), "secret response") {
		t.Fatalf("status error = %v", err)
	}
}

func testKey(t *testing.T, pkcs8 bool) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	if pkcs8 {
		data, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: data}))
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

// Every mint failure is MAR-authored with its class sentence, so a stage
// reports the specific problem while errors.Is still matches both sentinels.
func TestMintFailuresAreAuthoredClassSentences(t *testing.T) {
	now := time.Date(2026, 8, 23, 20, 0, 0, 0, time.UTC)
	serve := func(status int, body string) string {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			w.Write([]byte(body))
		}))
		t.Cleanup(server.Close)
		return server.URL
	}
	valid := Config{Owner: "conn-castle", AppID: 1, InstallationID: 2}
	for _, tc := range []struct {
		name   string
		client Client
		key    string
		class  error
	}{
		{name: "configuration", client: Client{}, key: "private", class: ErrMintConfiguration},
		{name: "private key", client: Client{Config: valid}, key: "private", class: ErrMintPrivateKey},
		{name: "oversized response", client: Client{Config: valid, APIURL: serve(http.StatusCreated, strings.Repeat("x", maxResponseBytes+1))}, class: ErrMintTransport},
		{name: "wrong scope", client: Client{Config: valid, Now: func() time.Time { return now }, APIURL: serve(http.StatusCreated, `{"token":"secret-token","expires_at":"2026-08-23T20:30:00Z","repository_selection":"all","repositories":[{"full_name":"conn-castle/repo"}],"permissions":{"contents":"read","pull_requests":"read"}}`)}, class: ErrMintResponse},
		{name: "rejected", client: Client{Config: valid, APIURL: serve(http.StatusForbidden, "secret response")}, class: ErrMintStatus},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := tc.key
			if key == "" {
				key = testKey(t, false)
			}
			_, err := tc.client.Mint(context.Background(), "repo", key)
			if !errors.Is(err, ErrMintFailed) || !errors.Is(err, tc.class) {
				t.Fatalf("err=%v does not match the mint sentinels", err)
			}
			if got := failure.Message(err); got != tc.class.Error() {
				t.Fatalf("authored message=%q want %q", got, tc.class.Error())
			}
			if strings.Contains(err.Error(), "secret") {
				t.Fatalf("external text escaped: %v", err)
			}
		})
	}
}

// AppJWT failures carry the same authored class sentences as Mint, so the
// onboarding and readiness callers report the specific problem.
func TestAppJWTFailuresAreAuthoredClassSentences(t *testing.T) {
	now := time.Date(2026, 8, 23, 20, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		appID int64
		key   string
		class error
	}{
		{name: "configuration", appID: 0, key: "private", class: ErrMintConfiguration},
		{name: "private key", appID: 1, key: "PRIVATE not pem", class: ErrMintPrivateKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := AppJWT(tc.appID, tc.key, now)
			if !errors.Is(err, ErrMintFailed) || !errors.Is(err, tc.class) || failure.Message(err) != tc.class.Error() {
				t.Fatalf("err=%v", err)
			}
			if strings.Contains(err.Error(), "PRIVATE") {
				t.Fatalf("external text escaped: %v", err)
			}
		})
	}
	jwt, err := AppJWT(1, testKey(t, false), now)
	if err != nil || strings.Count(jwt, ".") != 2 {
		t.Fatalf("jwt=%q err=%v", jwt, err)
	}
}

func TestReportingMintRetriesAreBoundedAndScoped(t *testing.T) {
	key := testKey(t, false)
	for _, tc := range []struct {
		name                        string
		status, failures, wantCalls int
		reporting, success          bool
	}{
		{"reporting recovers", 503, 2, 3, true, true},
		{"reporting exhausted", 502, 3, 3, true, false},
		{"reporting permission", 403, 1, 1, true, false},
		{"publication unchanged", 503, 1, 1, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls <= tc.failures {
					w.WriteHeader(tc.status)
					return
				}
				w.WriteHeader(201)
				json.NewEncoder(w).Encode(map[string]any{"token": "test", "expires_at": time.Now().UTC().Add(30 * time.Minute).Format(time.RFC3339), "repository_selection": "selected", "repositories": []map[string]string{{"full_name": "acme/repo"}}, "permissions": map[string]string{"checks": "write", "pull_requests": "write"}})
			}))
			defer server.Close()
			client := Client{Config: Config{Owner: "acme", AppID: 1, InstallationID: 2}, APIURL: server.URL}
			var err error
			if tc.reporting {
				_, err = client.MintReporting(context.Background(), "repo", key)
			} else {
				_, err = client.MintPublication(context.Background(), "repo", key)
			}
			if (err == nil) != tc.success || calls != tc.wantCalls {
				t.Fatalf("calls=%d error=%v", calls, err)
			}
		})
	}
}

func TestReportingMintTimeoutIsNotRetried(t *testing.T) {
	key := testKey(t, false)
	var calls atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); <-release }))
	defer server.Close()
	_, err := (Client{Config: Config{Owner: "acme", AppID: 1, InstallationID: 2}, APIURL: server.URL, HTTP: &http.Client{Timeout: 20 * time.Millisecond}}).MintReporting(context.Background(), "repo", key)
	close(release)
	if err == nil || calls.Load() != 1 {
		t.Fatalf("calls=%d error=%v", calls.Load(), err)
	}
}

func TestValidOwnerAndRepository(t *testing.T) {
	for _, owner := range []string{"a", "acme", "conn-castle", strings.Repeat("a", 39)} {
		if !ValidOwner(owner) {
			t.Errorf("ValidOwner(%q) = false, want true", owner)
		}
	}
	for _, owner := range []string{"", "-acme", "my_org", "my.org", ".github", strings.Repeat("a", 40), "acme/repo"} {
		if ValidOwner(owner) {
			t.Errorf("ValidOwner(%q) = true, want false", owner)
		}
	}
	for _, repo := range []string{"a", "widget", ".github", ".dotfiles", "_tools", "my.repo-1_2", strings.Repeat("r", 100)} {
		if !ValidRepository(repo) {
			t.Errorf("ValidRepository(%q) = false, want true", repo)
		}
		if err := (Config{Owner: "acme", AppID: 1, InstallationID: 2}).Validate(repo); err != nil {
			t.Errorf("Config.Validate(%q) unexpected error: %v", repo, err)
		}
	}
	for _, repo := range []string{"", ".", "..", "-repo", strings.Repeat("r", 101), "a/b", "repo name"} {
		if ValidRepository(repo) {
			t.Errorf("ValidRepository(%q) = true, want false", repo)
		}
		if err := (Config{Owner: "acme", AppID: 1, InstallationID: 2}).Validate(repo); !errors.Is(err, ErrMintConfiguration) {
			t.Errorf("Config.Validate(%q) = %v, want ErrMintConfiguration", repo, err)
		}
	}
}
