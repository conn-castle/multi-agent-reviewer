package githubonboarding

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/management"
)

func TestBrowserSetupRequiresAWSAttemptAndFreezesSelectedOwner(t *testing.T) {
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	token := strings.Repeat("s", 43)
	p := &connectSSM{values: map[string]string{management.OutputsParameter: `{"url":"https://customer.example"}`}}
	ctx := context.Background()
	for k, v := range map[string]any{"identity": BrowserIdentity{Admin: management.User{ID: 77, Login: "admin", Type: "User"}, Release: strings.Repeat("a", 64)}, "attempt": BrowserAttempt{Digest: SetupDigest(token), Expires: now.Add(time.Hour).Unix()}, "progress": BrowserProgress{Phase: "connect_github", Message: "Connect GitHub"}} {
		if err := WriteSetup(ctx, p, k, v, false); err != nil {
			t.Fatal(err)
		}
	}
	lookups, starts := 0, 0
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lookups++
		if r.Header.Get("Authorization") != "" {
			t.Error("public profile lookup used credentials")
		}
		account := management.User{ID: 42, Login: "example-org", Type: "Organization"}
		if strings.HasSuffix(r.URL.Path, "/intruder") {
			account = management.User{ID: 99, Login: "intruder", Type: "User"}
		}
		json.NewEncoder(w).Encode(account)
	}))
	defer github.Close()
	h := BrowserSetup{Parameters: p, GitHub: management.GitHub{HTTP: github.Client(), APIURL: github.URL}, Now: func() time.Time { return now }, Start: func(context.Context) error { starts++; return nil }}
	request := func(method, path, origin, cookie string, form url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "https://customer.example"+path, strings.NewReader(form.Encode()))
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: setupCookie, Value: cookie})
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := request("GET", "/setup", "", "", nil); w.Code != 200 || strings.Contains(w.Body.String(), "@admin") || strings.Contains(w.Body.String(), "Look up account") {
		t.Fatalf("public status exposed privileged setup: %d %s", w.Code, w.Body.String())
	}
	if w := request("POST", "/setup/owner", "https://customer.example", "", url.Values{"owner": {"example-org"}, "kind": {"Organization"}, "id": {"42"}}); w.Code != 403 {
		t.Fatalf("unclaimed setup selected owner: %d", w.Code)
	}
	if w := request("GET", "/setup?token="+token, "", "", nil); w.Code != 303 || w.Header().Get("Location") != "/setup" || !strings.Contains(w.Header().Get("Set-Cookie"), "HttpOnly") {
		t.Fatalf("claim did not strip token: %d %v", w.Code, w.Header())
	}
	if w := request("POST", "/setup/lookup", "https://attacker.example", token, url.Values{"owner": {"example-org"}, "kind": {"Organization"}}); w.Code != 403 {
		t.Fatal("foreign origin admitted")
	}
	if lookups != 0 {
		t.Fatal("unauthorized requests reached GitHub")
	}

	if w := request("POST", "/setup/lookup", "https://customer.example", token, url.Values{"owner": {"admin"}, "kind": {"User"}}); w.Code != 200 || !strings.Contains(w.Body.String(), "@admin") {
		t.Fatal("saved personal administrator was not reused")
	}
	if lookups != 0 {
		t.Fatal("personal App ownership repeated an unauthenticated lookup")
	}
	if w := request("POST", "/setup/owner", "https://customer.example", token, url.Values{"owner": {"intruder"}, "kind": {"User"}, "id": {"99"}}); w.Code != 400 {
		t.Fatal("another personal owner accepted")
	}
	if w := request("POST", "/setup/owner", "https://customer.example", token, url.Values{"owner": {"example-org"}, "kind": {"Organization"}, "id": {"999"}}); w.Code != 409 {
		t.Fatal("changed organization identity accepted")
	}
	if w := request("POST", "/setup/owner", "https://customer.example", token, url.Values{"owner": {"example-org"}, "kind": {"Organization"}, "id": {"42"}}); w.Code != 303 {
		t.Fatalf("owner selection failed: %d %s", w.Code, w.Body.String())
	}
	if starts != 1 {
		t.Fatalf("durable GitHub setup not started: %d", starts)
	}
	if w := request("POST", "/setup/owner", "https://customer.example", token, url.Values{"owner": {"intruder"}, "kind": {"User"}, "id": {"99"}}); w.Code != 409 {
		t.Fatal("selected owner changed")
	}
	var saved Owner
	if err := ReadSetup(ctx, p, "selection", &saved); err != nil || saved.ID != 42 {
		t.Fatalf("selected owner lost: %+v %v", saved, err)
	}
	now = now.Add(time.Hour)
	if w := request("POST", "/setup/owner", "https://customer.example", token, url.Values{"retry": {"yes"}}); w.Code != 403 {
		t.Fatal("expired attempt started work")
	}
	if starts != 1 {
		t.Fatal("expired or conflicting request started more work")
	}
}

// Exercise the rendered HTTP contract: invalid authorization cannot offer
// privileged forms or concurrent renewal, and expired status must give one
// recovery action without losing stopped-workflow diagnostics.
func TestBrowserSetupRecoveryStates(t *testing.T) {
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	token, release := strings.Repeat("s", 43), strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, method, path, phase, status, cookie, cache string
		expired, missingProgress, renewal, emptyMessage  bool
		code                                             int
		action                                           string
	}{
		{name: "not started", method: "GET", path: "/setup", missingProgress: true, code: 503},
		{name: "valid public progress", method: "GET", path: "/setup", phase: "connect_github", code: 200},
		{name: "valid unauthorized submission", method: "POST", path: "/setup/owner", phase: "connect_github", code: 403, action: "Open ContinueSetup"},
		{name: "valid authorized session", method: "GET", path: "/setup", phase: "connect_github", cookie: token, code: 200},
		{name: "invalid link before expiry", method: "GET", path: "/setup?token=wrong", phase: "connect_github", code: 403, action: "Open ContinueSetup"},
		{name: "expired public progress", method: "GET", path: "/setup", phase: "connect_github", expired: true, cache: release, renewal: true, code: 200, action: "CREATE_COMPLETE"},
		{name: "expired empty progress", method: "GET", path: "/setup", phase: "connect_github", expired: true, emptyMessage: true, cache: release, renewal: true, code: 200, action: "CREATE_COMPLETE"},
		{name: "expired submission", method: "POST", path: "/setup/owner", phase: "connect_github", cookie: token, expired: true, cache: release, renewal: true, code: 403, action: "CREATE_COMPLETE"},
		{name: "expired link", method: "GET", path: "/setup?token=" + token, phase: "connect_github", expired: true, cache: release, renewal: true, code: 403, action: "CREATE_COMPLETE"},
		{name: "expired failed workflow", method: "GET", path: "/setup", phase: "failed", status: "FAILED", expired: true, cache: release, renewal: true, code: 200, action: "CREATE_COMPLETE"},
		{name: "expired before cache", method: "GET", path: "/setup", phase: "failed", status: "FAILED", expired: true, code: 200, action: "Retry installation"},
		{name: "expired running workflow", method: "GET", path: "/setup", phase: "installing", status: "RUNNING", expired: true, cache: release, code: 200, action: "Do not start another execution"},
		{name: "expired unconfirmed workflow", method: "GET", path: "/setup", phase: "failed", status: "START_UNCONFIRMED", expired: true, cache: release, code: 200, action: "Do not start another execution"},
		{name: "valid unconfirmed session", method: "GET", path: "/setup", phase: "failed", status: "START_UNCONFIRMED", code: 200, action: "not confirmed"},
		{name: "valid unconfirmed submission", method: "POST", path: "/setup/owner", phase: "failed", status: "START_UNCONFIRMED", code: 403, action: "not confirmed"},
		{name: "mismatched cache", method: "GET", path: "/setup", phase: "failed", expired: true, cache: strings.Repeat("b", 64), code: 503, action: "do not match"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &connectSSM{values: map[string]string{}}
			expires := now.Add(time.Hour).Unix()
			if tc.expired {
				expires = now.Unix()
			}
			values := map[string]any{"attempt": BrowserAttempt{Digest: SetupDigest(token), Expires: expires}, "identity": BrowserIdentity{Admin: management.User{ID: 77, Login: "admin", Type: "User"}, Release: release}}
			if !tc.missingProgress {
				message := "AWS endpoints are ready. Choose your GitHub App owner and connect GitHub."
				if tc.emptyMessage {
					message = ""
				}
				values["progress"] = BrowserProgress{Phase: tc.phase, Release: release, Message: message}
			}
			if tc.cache != "" {
				values["cache"] = map[string]string{"Release": tc.cache}
			}
			for key, value := range values {
				if err := WriteSetup(context.Background(), p, key, value, false); err != nil {
					t.Fatal(err)
				}
			}
			starts := 0
			h := BrowserSetup{Parameters: p, Now: func() time.Time { return now }, Status: func(context.Context) (string, error) { return tc.status, nil }, Start: func(context.Context) error { starts++; return nil }}
			r := httptest.NewRequest(tc.method, "https://customer.example"+tc.path, nil)
			if tc.cookie != "" {
				r.AddCookie(&http.Cookie{Name: setupCookie, Value: tc.cookie})
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			body := w.Body.String()
			if w.Code != tc.code {
				t.Fatalf("HTTP %d; want %d: %s", w.Code, tc.code, body)
			}
			if tc.action != "" && !strings.Contains(body, tc.action) {
				t.Fatalf("missing recovery action %q: %s", tc.action, body)
			}
			if strings.Contains(body, "setup-link-renewal") != tc.renewal {
				t.Fatalf("unexpected manual renewal visibility: %s", body)
			}
			if tc.expired && tc.code != 503 {
				if !strings.Contains(body, "authorization expired") || strings.Contains(body, "AWS endpoints are ready") {
					t.Fatalf("expired state conflicts with saved progress: %s", body)
				}
				if strings.Contains(body, "<form") || w.Header().Get("Set-Cookie") != "" {
					t.Fatal("expired authorization exposed setup actions")
				}
				if tc.status == "FAILED" && !strings.Contains(body, "Installation work stopped in AWS (FAILED)") {
					t.Fatal("workflow failure diagnostic lost")
				}
			}
			if tc.status == "START_UNCONFIRMED" && (strings.Contains(body, "Installation work stopped") || strings.Contains(body, "<form")) {
				t.Fatal("unconfirmed start presented as stopped or offered another action")
			}
			if starts != 0 {
				t.Fatal("status or unauthorized request started work")
			}
			if strings.Contains(body, token) || strings.Contains(body, "<p role=\"status\"> ") {
				t.Fatal("token leaked or status has a stray leading space")
			}
		})
	}
}

func TestBrowserSetupClaimUsesOneExpirationSnapshot(t *testing.T) {
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	token := strings.Repeat("s", 43)
	p := &connectSSM{values: map[string]string{}}
	for key, value := range map[string]any{"progress": BrowserProgress{Phase: "connect_github"}, "attempt": BrowserAttempt{Digest: SetupDigest(token), Expires: now.Add(time.Second).Unix()}} {
		if err := WriteSetup(context.Background(), p, key, value, false); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	h := BrowserSetup{Parameters: p, Now: func() time.Time { calls++; return now.Add(time.Duration(calls-1) * 2 * time.Second) }}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "https://customer.example/setup?token="+token, nil))
	if w.Code != 303 {
		t.Fatalf("claim did not use a consistent clock snapshot: HTTP %d, %d clock reads", w.Code, calls)
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || cookies[0].MaxAge != 1 {
		t.Fatalf("claim cookie lifetime inconsistent: %v", cookies)
	}
}
