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
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestReportingTokenHasOnlyReportingPermissions(t *testing.T) {
	key := testKey(t, false)
	want := map[string]string{"checks": "write", "issues": "write", "pull_requests": "read"}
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
				permissions := map[string]string{"checks": "write", "issues": "write", "pull_requests": "read", "metadata": "read"}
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
				if !strings.Contains(string(body), `"contents":"read"`) || !strings.Contains(string(body), `"pull_requests":"read"`) || !strings.Contains(string(body), `"issues":"read"`) || !strings.Contains(string(body), `"checks":"read"`) || !strings.Contains(string(body), `"statuses":"read"`) || strings.Contains(string(body), `"write"`) {
					t.Errorf("request scope = %s", body)
					return
				}
				w.Header().Set("content-type", "application/json")
				w.WriteHeader(http.StatusCreated)
				w.Write([]byte(`{"token":"token-value","expires_at":"2026-08-23T20:30:00Z","repository_selection":"selected","repositories":[{"full_name":"Conn-Castle/Repo"}],"permissions":{"contents":"read","metadata":"read","pull_requests":"read","issues":"read","checks":"read","statuses":"read"}}`))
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
		w.Write([]byte(`{"token":"token-value","expires_at":"2026-08-23T21:00:00Z","repository_selection":"selected","repositories":[{"full_name":"conn-castle/repo"}],"permissions":{"contents":"read","pull_requests":"read","issues":"read","checks":"read","statuses":"read"}}`))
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
	for _, permission := range []string{"contents", "pull_requests", "issues", "checks", "statuses"} {
		for _, access := range []string{"", "write"} {
			t.Run(permission+"/"+access, func(t *testing.T) {
				permissions := map[string]string{"contents": "read", "pull_requests": "read", "issues": "read", "checks": "read", "statuses": "read"}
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
		w.Write([]byte(`{"token":"token-value","expires_at":"2026-08-23T20:30:00Z","repository_selection":"selected","repositories":[{"full_name":"conn-castle/.github"}],"permissions":{"contents":"read","metadata":"read","pull_requests":"read","issues":"read","checks":"read","statuses":"read"}}`))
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
