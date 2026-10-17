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
