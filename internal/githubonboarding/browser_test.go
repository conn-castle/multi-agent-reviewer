package githubonboarding

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/managementconfig"
)

func TestBrowserSetupRequiresAWSAttemptAndFreezesSelectedOwner(t *testing.T) {
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	token := strings.Repeat("s", 43)
	p := &connectSSM{values: map[string]string{managementconfig.OutputsParameter: `{"url":"https://customer.example"}`}}
	ctx := context.Background()
	for k, v := range map[string]any{"identity": BrowserIdentity{Account: "123456789012", Region: "us-east-1", Admin: managementconfig.User{ID: 77, Login: "admin", Type: "User"}, Release: strings.Repeat("a", 64)}, "attempt": BrowserAttempt{Digest: SetupDigest(token), Expires: now.Add(time.Hour).Unix()}, "progress": BrowserProgress{Phase: "connect_github", Message: "Connect GitHub"}} {
		if err := WriteSetup(ctx, p, k, v, false); err != nil {
			t.Fatal(err)
		}
	}
	lookups, starts := 0, 0
	stubOrganizationProfile(t, p, strings.Repeat("a", 64), now, func(string) { lookups++ })
	h := BrowserSetup{Parameters: p, Now: func() time.Time { return now }, Start: func(context.Context) error { starts++; return nil }}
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
	if w := request("GET", "/setup?token="+token, "", "", nil); w.Code != 303 || w.Header().Get("Location") != "/setup/welcome" || w.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("claim did not strip token: %d %v", w.Code, w.Header())
	} else if cookie := w.Header().Get("Set-Cookie"); !strings.HasPrefix(cookie, setupCookie+"=") || !strings.Contains(cookie, "HttpOnly") || !strings.Contains(cookie, "Secure") || !strings.Contains(cookie, "SameSite=Lax") || !strings.Contains(cookie, "Path=/") {
		t.Fatalf("setup cookie lacks its protections: %s", cookie)
	}
	if w := request("GET", "/setup/welcome", "", token, nil); w.Code != 200 || !strings.Contains(w.Body.String(), "Welcome to your MAR installation.") || !strings.Contains(w.Body.String(), "123456789012") || !strings.Contains(w.Body.String(), `href="/setup">Continue to GitHub setup`) || strings.Contains(w.Body.String(), `name="organization"`) || strings.Contains(w.Body.String(), `data-poll="true"`) {
		t.Fatal("AWS entry page did not clearly identify the self-hosted installation before GitHub setup")
	}
	if w := request("GET", "/setup/welcome", "", "", nil); strings.Contains(w.Body.String(), "123456789012") || strings.Contains(w.Body.String(), "Welcome to your MAR installation.") {
		t.Fatal("anonymous entry page exposed private installation context")
	}
	if w := request("POST", "/setup/lookup", "https://attacker.example", token, url.Values{"owner": {"example-org"}, "kind": {"Organization"}}); w.Code != 403 {
		t.Fatal("foreign origin admitted")
	}
	// Setup forms are tiny; an oversized body is rejected before any lookup.
	if w := request("POST", "/setup/lookup", "https://customer.example", token, url.Values{"kind": {"Organization"}, "organization": {strings.Repeat("x", 5000)}}); w.Code != 400 {
		t.Fatalf("oversized form accepted: %d", w.Code)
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
		name, method, path, phase, status, cookie       string
		expired, missingProgress, renewal, emptyMessage bool
		code                                            int
		action                                          string
		guidance                                        string
	}{
		{name: "not started", method: "GET", path: "/setup", missingProgress: true, code: 503, guidance: "Open the AWS installation run and build logs below"},
		{name: "valid public progress", method: "GET", path: "/setup", phase: "connect_github", code: 200},
		{name: "valid unauthorized submission", method: "POST", path: "/setup/owner", phase: "connect_github", code: 403, action: "Open ContinueSetup", guidance: "Open ContinueSetup from your AWS setup stack Outputs."},
		{name: "valid authorized session", method: "GET", path: "/setup", phase: "connect_github", cookie: token, code: 200},
		{name: "invalid link before expiry", method: "GET", path: "/setup?token=wrong", phase: "connect_github", code: 403, action: "Open ContinueSetup", guidance: "Open ContinueSetup from your AWS setup stack Outputs."},
		{name: "expired public progress", method: "GET", path: "/setup", phase: "connect_github", expired: true, renewal: true, code: 200, action: "CREATE_COMPLETE"},
		{name: "expired empty progress", method: "GET", path: "/setup", phase: "connect_github", expired: true, emptyMessage: true, renewal: true, code: 200, action: "CREATE_COMPLETE"},
		{name: "expired submission", method: "POST", path: "/setup/owner", phase: "connect_github", cookie: token, expired: true, renewal: true, code: 403, action: "CREATE_COMPLETE"},
		{name: "expired link", method: "GET", path: "/setup?token=" + token, phase: "connect_github", expired: true, renewal: true, code: 403, action: "CREATE_COMPLETE"},
		{name: "expired failed workflow", method: "GET", path: "/setup", phase: "failed", status: "FAILED", expired: true, renewal: true, code: 200, action: "CREATE_COMPLETE"},
		{name: "expired before bootstrap", method: "GET", path: "/setup", phase: "failed", status: "FAILED", expired: true, renewal: true, code: 200, action: "Retry installation"},
		{name: "expired running workflow", method: "GET", path: "/setup", phase: "installing", status: "RUNNING", expired: true, code: 200, action: "Do not start another execution"},
		{name: "expired unconfirmed workflow", method: "GET", path: "/setup", phase: "failed", status: "START_UNCONFIRMED", expired: true, code: 200, action: "Do not start another execution"},
		{name: "valid unconfirmed session", method: "GET", path: "/setup", phase: "failed", status: "START_UNCONFIRMED", code: 200, action: "not confirmed", guidance: "Reconcile the saved request there"},
		{name: "valid unconfirmed submission", method: "POST", path: "/setup/owner", phase: "failed", status: "START_UNCONFIRMED", code: 403, action: "not confirmed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &connectSSM{values: map[string]string{}}
			expires := now.Add(time.Hour).Unix()
			if tc.expired {
				expires = now.Unix()
			}
			values := map[string]any{"attempt": BrowserAttempt{Digest: SetupDigest(token), Expires: expires}, "identity": BrowserIdentity{Admin: managementconfig.User{ID: 77, Login: "admin", Type: "User"}, Release: release}}
			if !tc.missingProgress {
				message := "AWS endpoints are ready. Choose your GitHub App owner and connect GitHub."
				if tc.emptyMessage {
					message = ""
				}
				values["progress"] = BrowserProgress{Phase: tc.phase, Release: release, Message: message}
			}

			for key, value := range values {
				if err := WriteSetup(context.Background(), p, key, value, false); err != nil {
					t.Fatal(err)
				}
			}
			starts := 0
			h := BrowserSetup{Parameters: p, Now: func() time.Time { return now }, Status: func(context.Context) (BuildStatus, error) { return BuildStatus{State: tc.status}, nil }, Start: func(context.Context) error { starts++; return nil }}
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
			if tc.guidance != "" && !strings.Contains(body, tc.guidance) {
				t.Fatalf("missing cause-specific guidance %q", tc.guidance)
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
				if tc.status == "FAILED" && !strings.Contains(body, "The AWS installation run stopped.") {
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

func TestSetupIconResumesOnlyAnAuthorizedSavedApp(t *testing.T) {
	now := time.Now()
	token := strings.Repeat("s", 43)
	state := strings.Repeat("a", 43)
	admin := managementconfig.User{ID: 77, Login: "admin", Type: "User"}
	for _, tc := range []struct {
		name     string
		owner    Owner
		settings string
		expires  time.Time
	}{
		{"personal", Owner{ID: 77, Login: "admin", Type: "User"}, "https://github.com/settings/apps/mar-test", now.Add(time.Hour)},
		{"organization", Owner{ID: 42, Login: "example-org", Type: "Organization"}, "https://github.com/organizations/example-org/settings/apps/mar-test", now.Add(time.Hour)},
		// Setup authorization resumes the saved App after its request expires.
		{"expired request", Owner{ID: 42, Login: "example-org", Type: "Organization"}, "https://github.com/organizations/example-org/settings/apps/mar-test", now.Add(-time.Minute)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &connectSSM{values: map[string]string{}}
			for key, value := range map[string]any{
				"identity":   BrowserIdentity{Account: "123456789012", Region: "us-east-1", Admin: admin, Release: strings.Repeat("a", 64)},
				"attempt":    BrowserAttempt{Digest: SetupDigest(token), Expires: now.Add(time.Hour).Unix()},
				"selection":  tc.owner,
				"progress":   BrowserProgress{Phase: "connecting_github", Message: "Preparing GitHub setup"},
				"onboarding": state,
			} {
				if err := WriteSetup(context.Background(), p, key, value, true); err != nil {
					t.Fatal(err)
				}
			}
			raw, _ := json.Marshal(Request{State: state, Owner: tc.owner.Login, OwnerType: tc.owner.Type, OwnerID: tc.owner.ID, Admin: admin.Login, AdminID: admin.ID, AppName: "MAR test", LifecycleURL: "https://lifecycle.example", ManagementURL: "https://customer.example", WebhookURL: "https://webhook.example", ExpiresAt: tc.expires})
			p.values[path(state, "request")] = string(raw)
			p.values[path(state, "complete")] = "mar-test"
			workflow, final := "RUNNING", false
			icon := func(method string, cookie bool) *httptest.ResponseRecorder {
				h := BrowserSetup{Parameters: p, Now: func() time.Time { return now }, Final: final, Status: func(context.Context) (BuildStatus, error) { return BuildStatus{State: workflow}, nil }}
				r := httptest.NewRequest(method, "https://customer.example/setup/icon", nil)
				if cookie {
					r.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				return w
			}
			toStatus := func(w *httptest.ResponseRecorder) bool {
				return w.Code == http.StatusSeeOther && w.Header().Get("Location") == "/setup"
			}
			var logs bytes.Buffer
			old := slog.Default()
			t.Setenv("MAR_LOG_LEVEL", "DEBUG")
			logctx.Start(&logs, "githubonboarding")
			defer slog.SetDefault(old)
			// Saving credentials isn't finished: the status page reports it.
			if w := icon("GET", true); !toStatus(w) {
				t.Fatalf("Icon page offered before AWS verified the saved App: %d", w.Code)
			}
			p.values[path(state, "ready")] = "mar-test"
			w := icon("GET", true)
			body := w.Body.String()
			// The redirect and the icon page are logged with the status page's fields.
			records := logRecords(t, &logs, "browser_setup_response")
			if len(records) != 2 {
				t.Fatalf("Icon requests logged %d responses, want 2", len(records))
			}
			for i, want := range []struct {
				status float64
				action string
			}{{http.StatusSeeOther, "saving_credentials"}, {http.StatusOK, "offer_icon"}} {
				record := records[i]
				if record["route"] != "/setup/icon" || record["response_status"] != want.status || record["github_action"] != want.action {
					t.Errorf("Icon response %d logged %v", i, record)
				}
				for _, field := range []string{"authorized", "selected", "phase", "workflow_status", "workflow_active", "github_link_ready", "workspace_ready", "finish_requested"} {
					if _, ok := record[field]; !ok {
						t.Errorf("Icon response %d log is missing %s", i, field)
					}
				}
			}
			for _, want := range []string{"Add MAR’s icon to your reviews.", "Step 2 of 3 · Connect GitHub", tc.settings, `href="https://github.com/apps/mar-test/installations/new">Continue to GitHub →`, `href="https://github.com/apps/mar-test/installations/new">Skip for now →`, "123456789012", `data-poll="false"`} {
				if w.Code != http.StatusOK || !strings.Contains(body, want) {
					t.Errorf("Authorized icon page missing %q (status %d)", want, w.Code)
				}
			}
			if strings.Contains(body, `name="manifest"`) {
				t.Error("Icon page offered App creation")
			}
			// A failed or definitive answer is shown with its status, never
			// replaced by a redirect to a page that may then look ready.
			saved := p.values[path(state, "request")]
			p.failGet = map[string]string{path(state, "request"): "ThrottlingException"}
			if w := icon("GET", true); w.Code != http.StatusServiceUnavailable || w.Header().Get("Location") != "" || !strings.Contains(w.Body.String(), "Installation state could not be checked.") || strings.Contains(w.Body.String(), "installations/new") {
				t.Fatalf("Unavailable setup state was not reported on the icon request: %d", w.Code)
			}
			p.failGet = nil
			mismatched, _ := json.Marshal(Request{State: state, Owner: "other-owner", OwnerType: tc.owner.Type, OwnerID: tc.owner.ID, Admin: admin.Login, AdminID: admin.ID, AppName: "MAR test", LifecycleURL: "https://lifecycle.example", ManagementURL: "https://customer.example", WebhookURL: "https://webhook.example", ExpiresAt: tc.expires})
			p.values[path(state, "request")] = string(mismatched)
			if w := icon("GET", true); w.Code != http.StatusConflict || w.Header().Get("Location") != "" || !strings.Contains(w.Body.String(), "doesn’t match this installation") || strings.Contains(w.Body.String(), "installations/new") {
				t.Fatalf("Mismatched setup request was not reported on the icon request: %d", w.Code)
			}
			p.values[path(state, "request")] = saved
			// Without this browser's setup authorization, after the dashboard
			// replaced setup, or once work stopped, nothing is offered here.
			if w := icon("GET", false); !toStatus(w) || strings.Contains(w.Body.String(), "installations/new") {
				t.Fatalf("Unauthorized icon request was answered: %d", w.Code)
			}
			if w := icon("POST", true); w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "GET" {
				t.Fatalf("Icon page accepted %d for POST", w.Code)
			}
			workflow = "FAILED"
			if w := icon("GET", true); !toStatus(w) {
				t.Fatalf("Stopped setup offered the icon page: %d", w.Code)
			}
			workflow, final = "RUNNING", true
			if w := icon("GET", true); !toStatus(w) {
				t.Fatalf("Read-only setup offered the icon page: %d", w.Code)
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

func TestBrowserSetupShowsUsefulActionsAsGitHubBecomesReady(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	t.Setenv("MAR_LOG_LEVEL", "DEBUG")
	logctx.Start(&logs, "githubonboarding")
	defer slog.SetDefault(old)
	now := time.Now()
	token := strings.Repeat("s", 43)
	p := &connectSSM{values: map[string]string{managementconfig.OutputsParameter: `{"url":"https://customer.example"}`}}
	for key, value := range map[string]any{
		"identity":  BrowserIdentity{Admin: managementconfig.User{ID: 77, Login: "admin", Type: "User"}, Release: strings.Repeat("a", 64)},
		"attempt":   BrowserAttempt{Digest: SetupDigest(token), Expires: now.Add(time.Hour).Unix()},
		"selection": Owner{ID: 42, Login: "example-org", Type: "Organization"},
		"progress":  BrowserProgress{Phase: "connecting_github", Message: "Preparing GitHub setup"},
	} {
		if err := WriteSetup(context.Background(), p, key, value, true); err != nil {
			t.Fatal(err)
		}
	}
	starts := 0
	workflowStatus, running := "RUNNING", ""
	h := BrowserSetup{Parameters: p, Now: func() time.Time { return now }, Status: func(context.Context) (BuildStatus, error) {
		return BuildStatus{State: workflowStatus, Running: running}, nil
	}, Start: func(context.Context) error { starts++; return nil }}
	request := func(method string) *httptest.ResponseRecorder {
		path := "/setup"
		body := ""
		if method == "POST" {
			path = "/setup/owner"
			body = "retry=yes"
		}
		r := httptest.NewRequest(method, "https://customer.example"+path, strings.NewReader(body))
		r.Header.Set("Origin", "https://customer.example")
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	pending := request("GET").Body.String()
	if strings.Contains(pending, "Resume GitHub setup") || strings.Contains(pending, "Create GitHub App →") || strings.Contains(pending, ">Continue →<") || !strings.Contains(pending, "Preparing GitHub App setup") {
		t.Fatal("Running setup offered an ineffective action or hid progress")
	}
	if w := request("POST"); w.Code != 303 || w.Header().Get("Location") != "/setup" || starts != 0 {
		t.Fatal("Resume from a stale page started work instead of showing the running workflow")
	}
	if err := WriteSetup(context.Background(), p, "onboarding", strings.Repeat("a", 43), true); err != nil {
		t.Fatal(err)
	}
	state := strings.Repeat("a", 43)
	req := Request{State: state, Owner: "example-org", OwnerType: "Organization", OwnerID: 42, Admin: "admin", AdminID: 77, AppName: "MAR test", LifecycleURL: "https://lifecycle.example", ManagementURL: "https://customer.example", WebhookURL: "https://webhook.example", ExpiresAt: now.Add(time.Hour)}
	raw, _ := json.Marshal(req)
	p.values[path(state, "request")] = string(raw)
	ready := request("GET").Body.String()
	if !strings.Contains(ready, `action="/setup/create-app?state=`+state+`"`) || !strings.Contains(ready, `name="manifest"`) || strings.Contains(ready, `href="/github/setup?`) || strings.Contains(ready, ">Continue →<") {
		t.Fatal("GitHub creation did not offer the revalidated handoff")
	}
	click := func(state string, form url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "https://customer.example/setup/create-app?state="+state, strings.NewReader(form.Encode()))
		r.Header.Set("Origin", "https://customer.example")
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	manifest, _ := json.Marshal(req.manifest())
	form := url.Values{"manifest": {string(manifest)}}
	if w := click(state, form); w.Code != 307 || w.Header().Get("Location") != "https://github.com/organizations/example-org/settings/apps/new?state="+state {
		t.Fatalf("An active handoff did not preserve the POST to GitHub: HTTP %d", w.Code)
	}
	if w := click(strings.Repeat("b", 43), form); w.Code != 303 || w.Header().Get("Location") != "/setup" {
		t.Fatalf("A replaced request could still leave for GitHub: HTTP %d", w.Code)
	}
	if w := click(state, url.Values{"manifest": {string(manifest), "{}"}}); w.Code != 409 || w.Header().Get("Location") != "" {
		t.Fatalf("An altered form could still leave for GitHub: HTTP %d", w.Code)
	}
	// A GitHub return only changes guidance. It cannot claim the connection
	// is verified, and the next status check retains this context.
	p.values[path(state, "complete")] = "mar-test"
	p.values[path(state, "ready")] = "mar-test"
	returned := httptest.NewRequest("GET", "https://customer.example/setup?github=returned", nil)
	returned.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
	result := httptest.NewRecorder()
	running = "arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewerInstaller:github-verify"
	h.ServeHTTP(result, returned)
	if body := result.Body.String(); result.Code != 200 || !strings.Contains(body, "Verifying repository access.") || !strings.Contains(body, `data-poll-url="/setup?github=returned"`) || !strings.Contains(body, `id="refresh-status" href="/setup?github=returned"`) || strings.Contains(body, `id="install-github-app"`) || strings.Contains(body, `href="/">Continue →`) {
		t.Fatal("Returning from GitHub repeated approval or falsely confirmed repository access")
	}
	// The return is only a hint (a request for approval or a reopened link
	// also lands here), so repository selection stays one click away.
	if body := result.Body.String(); !strings.Contains(body, `id="return-to-github" href="https://github.com/apps/mar-test/installations/new"`) || strings.Contains(body, `name="manifest"`) {
		t.Fatal("Returning from GitHub hid the way back to repository selection")
	}
	running = "arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewerInstaller:bootstrap-renewal"
	result = httptest.NewRecorder()
	h.ServeHTTP(result, returned)
	if strings.Contains(result.Body.String(), "Verifying repository access.") {
		t.Fatal("A setup-link renewal was presented as GitHub verification")
	}
	// Setup authorization lets an expired request resume the App it saved.
	expired := req
	expired.ExpiresAt = now.Add(-time.Minute)
	expiredRaw, _ := json.Marshal(expired)
	p.values[path(state, "request")] = string(expiredRaw)
	if w := request("GET"); w.Code != 200 || !strings.Contains(w.Body.String(), `href="/setup/icon">Continue GitHub setup →`) || strings.Contains(w.Body.String(), `name="manifest"`) {
		t.Fatalf("Expired request with a saved App did not resume GitHub setup: %d", w.Code)
	}
	delete(p.values, path(state, "complete"))
	delete(p.values, path(state, "ready"))
	workflowStatus = "SUCCEEDED"
	if w := click(state, form); w.Code != 410 || w.Header().Get("Location") != "" || strings.Contains(w.Body.String(), ">Resume GitHub setup</button>") || !strings.Contains(w.Body.String(), "A GitHub callback that already started can still finish") {
		t.Fatalf("Clicking from an expired tab did not show the wait and refresh path: HTTP %d", w.Code)
	}
	afterGrace := expired
	afterGrace.ExpiresAt = now.Add(-expiredAttemptGrace - time.Minute)
	afterGraceRaw, _ := json.Marshal(afterGrace)
	p.values[path(state, "request")] = string(afterGraceRaw)
	if w := request("GET"); w.Code != 410 || !strings.Contains(w.Body.String(), ">Resume GitHub setup</button>") {
		t.Fatalf("Resume stayed unavailable after the callback grace period: HTTP %d", w.Code)
	}
	workflowStatus = "RUNNING"
	// Without a saved App, expiry and binding mismatches are definitive and
	// never offer App creation or an endless retry.
	for _, tc := range []struct {
		change func(*Request)
		status int
	}{
		{func(r *Request) { r.OwnerID++ }, 409},
		{func(r *Request) { r.AdminID++ }, 409},
		{func(r *Request) { r.Admin = "other-admin" }, 409},
		{func(r *Request) { r.ExpiresAt = now.Add(-time.Minute) }, 410},
		// GitHub started creating an App, but the expired request can no
		// longer save it.
		{func(r *Request) {
			r.ExpiresAt = now.Add(-expiredAttemptGrace - time.Minute)
			p.values[path(state, "conversion")] = "claim"
		}, 410},
	} {
		changed := req
		tc.change(&changed)
		invalid, _ := json.Marshal(changed)
		p.values[path(state, "request")] = string(invalid)
		w := request("GET")
		body := w.Body.String()
		if w.Code != tc.status || strings.Contains(body, `action="/setup/create-app`) || !strings.Contains(body, "Setup needs attention") || strings.Contains(body, "Retry shortly") {
			t.Fatalf("Expired or misbound request: %d, want %d without App creation or retry", w.Code, tc.status)
		}
		// The workflow is still RUNNING, but automatic checks cannot change
		// this answer; manual refresh remains.
		if !strings.Contains(body, `data-poll="false"`) || !strings.Contains(body, `id="refresh-status"`) {
			t.Fatalf("Definitive request problem %d kept polling or lost manual refresh", w.Code)
		}
		if _, claimed := p.values[path(state, "conversion")]; claimed && !strings.Contains(body, "delete that unused App") {
			t.Fatal("An expired claimed App did not explain how to recover it")
		}
		delete(p.values, path(state, "conversion"))
	}
	expiredLogged := false
	for _, record := range logRecords(t, &logs, "browser_setup_failed") {
		if record["reason"] == "request_expired" {
			expiredLogged = record["level"] == "INFO"
		}
	}
	if !expiredLogged {
		t.Fatal("An expired GitHub setup request was not logged as a decision")
	}
	p.values[path(state, "request")] = string(raw)
	// App creation already in progress may still finish, so it keeps checking,
	// including just after expiry: a callback that passed its check in time
	// can still save the App.
	p.values[path(state, "conversion")] = "claim"
	for _, expiry := range []time.Time{now.Add(time.Hour), now.Add(-time.Minute)} {
		inFlight := req
		inFlight.ExpiresAt = expiry
		claimed, _ := json.Marshal(inFlight)
		p.values[path(state, "request")] = string(claimed)
		if w := request("GET"); w.Code != 409 || !strings.Contains(w.Body.String(), "App creation was already started") || !strings.Contains(w.Body.String(), `data-poll="true"`) || strings.Contains(w.Body.String(), "delete that unused App") {
			t.Fatalf("Creation in progress (expiry %s) stopped checking: %d", expiry.Sub(now), w.Code)
		}
	}
	p.values[path(state, "request")] = string(raw)
	delete(p.values, path(state, "conversion"))
	// A failed App is recovered through AWS setup, without CLI-only directions.
	p.values[path(state, "complete")] = "mar-test"
	p.values[path(state, "failed")] = "app-settings-mismatch"
	if w := request("GET"); w.Code != 409 || !strings.Contains(w.Body.String(), "setup logs in AWS") || strings.Contains(w.Body.String(), "installer command") {
		t.Fatal("Browser App recovery did not give usable AWS instructions")
	}
	delete(p.values, path(state, "complete"))
	delete(p.values, path(state, "failed"))
	workflowStatus = "FAILED"
	paused := request("GET").Body.String()
	if !strings.Contains(paused, "Setup needs attention") || !strings.Contains(paused, "Resume GitHub setup") || !strings.Contains(paused, "The AWS installation run stopped.") {
		t.Fatal("A stopped workflow hid recovery behind a ready notice")
	}
	workflowStatus = "SUCCEEDED"
	if err := WriteSetup(context.Background(), p, "progress", BrowserProgress{Phase: "confirm_installation", Message: "GitHub is connected"}, true); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), token) {
		t.Fatal("setup logs exposed private authorization")
	}
	logs.Reset()
	const requestID = "setup-regression-request"
	setup := httptest.NewRequest("GET", "https://customer.example/setup", nil)
	setup = setup.WithContext(logctx.With(setup.Context(), logctx.HTTPRequestID, requestID))
	setup.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
	response := httptest.NewRecorder()
	h.ServeHTTP(response, setup)
	if response.Code != http.StatusOK {
		t.Fatalf("setup response: HTTP %d", response.Code)
	}
	connected := response.Body.String()
	var loggedReference string
	for _, record := range logctxtest.Lines(t, logs.Bytes()) {
		if record["msg"] == "browser_setup_response" && record["github_link_ready"] == true {
			loggedReference, _ = record["http_request_id"].(string)
			if _, duplicate := record["request_id"]; duplicate {
				t.Fatalf("duplicate request_id on setup response: %v", record)
			}
		}
	}
	if loggedReference != requestID || !strings.Contains(connected, loggedReference) || strings.Contains(logs.String(), token) {
		t.Fatalf("Support reference and log do not correlate, or setup logs exposed private authorization: %s", &logs)
	}

	if !strings.Contains(connected, `href="/">Continue →`) || strings.Contains(connected, "Create GitHub App") {
		t.Fatal("Connected installation did not offer the workspace")
	}

	// Finish setup confirmed in the dashboard: the final workflow is followed
	// here, by any browser, before it reports completing.
	release := strings.Repeat("a", 64)
	const github, finish = "arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewerInstaller:github-1", "arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewerInstaller:complete-1"
	for key, value := range map[string]any{"complete": release, "progress": BrowserProgress{Phase: "confirm_installation", Execution: github, Release: release}} {
		if err := WriteSetup(context.Background(), p, key, value, true); err != nil {
			t.Fatal(err)
		}
	}
	// The GitHub run that reported the connection is still finishing: not
	// yet the final work.
	workflowStatus, running = "RUNNING", github
	if body := request("GET").Body.String(); strings.Contains(body, "Finishing setup in AWS.") || !strings.Contains(body, "GitHub is connected.") {
		t.Fatalf("the GitHub run was presented as Finish setup: %s", body)
	}
	workflowStatus, running = "RUNNING", finish
	anonymous := httptest.NewRecorder()
	h.ServeHTTP(anonymous, httptest.NewRequest("GET", "https://customer.example/setup", nil))
	for name, body := range map[string]string{"authorized": request("GET").Body.String(), "anonymous": anonymous.Body.String()} {
		if !strings.Contains(body, "Finishing setup in AWS.") || !strings.Contains(body, "Creating resources for reviews") || !strings.Contains(body, `data-poll="true"`) || strings.Contains(body, ">Continue →<") || strings.Contains(body, "Continue to your workspace") {
			t.Fatalf("%s browser did not follow the requested final setup: %s", name, body)
		}
	}
	// A confirmation that never started work keeps Continue for a retry.
	workflowStatus = "SUCCEEDED"
	if body := request("GET").Body.String(); strings.Contains(body, "Finishing setup in AWS.") || !strings.Contains(body, `href="/">Continue →`) {
		t.Fatal("An unstarted Finish setup was presented as running")
	}
	if err := WriteSetup(context.Background(), p, "progress", BrowserProgress{Phase: "complete", Release: release}, true); err != nil {
		t.Fatal(err)
	}
	if body := request("GET").Body.String(); !strings.Contains(body, "Your AWS resources are ready.") || !strings.Contains(body, `href="/">Continue to your workspace →`) || strings.Contains(body, "data-refresh") || strings.Contains(body, `data-poll="true"`) {
		t.Fatalf("Completed installation lacks its dashboard action: %s", body)
	}
}

// Personal ownership is fixed to the approved administrator; only an
// organization is looked up by name.
// interleavedSSM runs one action right after a named read returns, standing
// in for a writer that acts between two reads of the same page.
type interleavedSSM struct {
	*connectSSM
	after string
	then  func()
}

func (s *interleavedSSM) GetParameter(ctx context.Context, in *ssm.GetParameterInput, opts ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	out, err := s.connectSSM.GetParameter(ctx, in, opts...)
	if s.then != nil && aws.ToString(in.Name) == s.after {
		then := s.then
		s.then = nil
		then()
	}
	return out, err
}

// A successful connection cleans up its attempt while the user waits on the
// installation status or holds an old GitHub link. A request that read the
// attempt before cleanup began must neither offer another App nor report a
// failure; it shows the connection finishing until AWS reports it.
func TestSuccessfulCleanupNeverReoffersAppCreation(t *testing.T) {
	now := time.Now()
	token := strings.Repeat("s", 43)
	state := strings.Repeat("a", 43)
	req := Request{State: state, Owner: "example-org", OwnerType: "Organization", OwnerID: 42, Admin: "admin", AdminID: 77, AppName: "MAR example-org", LifecycleURL: "https://lifecycle.example", ManagementURL: "https://customer.example", WebhookURL: "https://webhook.example", ExpiresAt: now.Add(time.Hour)}
	raw, _ := json.Marshal(req)
	attempt := func(t *testing.T, after string) *interleavedSSM {
		base := &connectSSM{values: map[string]string{managementconfig.OutputsParameter: `{"url":"https://customer.example"}`}}
		for key, value := range map[string]any{
			"identity":   BrowserIdentity{Admin: managementconfig.User{ID: 77, Login: "admin", Type: "User"}, Release: strings.Repeat("a", 64)},
			"attempt":    BrowserAttempt{Digest: SetupDigest(token), Expires: now.Add(time.Hour).Unix()},
			"selection":  Owner{ID: 42, Login: "example-org", Type: "Organization"},
			"progress":   BrowserProgress{Phase: "connecting_github", Message: "Connecting GitHub"},
			"onboarding": state,
		} {
			if err := WriteSetup(context.Background(), base, key, value, true); err != nil {
				t.Fatal(err)
			}
		}
		for name, value := range map[string]string{"request": string(raw), "result": `{"slug":"mar-test"}`, "complete": "mar-test", "ready": "mar-test", "conversion": "claim"} {
			base.values[path(state, name)] = value
		}
		// Connect saved the App's management sign-in before its ready marker.
		base.values[managementconfig.ConfigParameter] = `{"client_id":"Iv1.test"}`
		return &interleavedSSM{connectSSM: base, after: after, then: func() {
			if err := cleanupAttempt(context.Background(), base, state, connectedCleanupFailure); err != nil {
				t.Error(err)
			}
		}}
	}
	running := func(context.Context) (BuildStatus, error) { return BuildStatus{State: "RUNNING"}, nil }
	for _, after := range []string{SetupPrefix + "onboarding", path(state, "request")} {
		t.Run("installation status, cleanup after "+strings.TrimPrefix(after, AppParameterPrefix), func(t *testing.T) {
			logs := captureLogs(t)
			p := attempt(t, after)
			r := httptest.NewRequest("GET", "https://customer.example/setup?github=returned", nil)
			r.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
			w := httptest.NewRecorder()
			BrowserSetup{Parameters: p, Status: running}.ServeHTTP(w, r)
			body := w.Body.String()
			if p.then != nil {
				t.Fatal("cleanup did not run between the page's reads")
			}
			if w.Code != 200 || strings.Contains(body, `name="manifest"`) || strings.Contains(body, "settings/apps/new") || !strings.Contains(body, "Confirming your GitHub connection.") || !strings.Contains(body, `data-poll="true"`) {
				t.Fatalf("cleanup re-offered App creation or lost progress: %d %s", w.Code, body)
			}
			if records := logRecords(t, logs, "browser_setup_failed"); len(records) != 0 {
				t.Fatalf("successful cleanup was logged as a failure: %v", records)
			}
		})
	}
	// The run can finish between this page's progress and status reads: its
	// final report is then newer than the page's, never a stopped setup.
	t.Run("installation status, run finished after the progress read", func(t *testing.T) {
		p := attempt(t, SetupPrefix+"progress")
		p.then = func() {
			if err := cleanupAttempt(context.Background(), p.connectSSM, state, connectedCleanupFailure); err != nil {
				t.Error(err)
			}
			for key, value := range map[string]any{"github-connected": strings.Repeat("a", 64), "progress": BrowserProgress{Phase: "confirm_installation", Message: "GitHub is connected."}} {
				if err := WriteSetup(context.Background(), p.connectSSM, key, value, true); err != nil {
					t.Error(err)
				}
			}
		}
		r := httptest.NewRequest("GET", "https://customer.example/setup", nil)
		r.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
		w := httptest.NewRecorder()
		succeeded := func(context.Context) (BuildStatus, error) { return BuildStatus{State: "SUCCEEDED"}, nil }
		BrowserSetup{Parameters: p, Status: succeeded}.ServeHTTP(w, r)
		body := w.Body.String()
		if p.then != nil || w.Code != 200 || !strings.Contains(body, "GitHub is connected.") || !strings.Contains(body, `href="/">Continue →`) || strings.Contains(body, "Resume GitHub setup") || strings.Contains(body, `name="manifest"`) {
			t.Fatalf("a finished run was shown as stopped setup: %d %s", w.Code, body)
		}
	})
	t.Run("GitHub link during cleanup", func(t *testing.T) {
		p := attempt(t, path(state, "request"))
		w := httptest.NewRecorder()
		Handler{Parameters: p, Now: func() time.Time { return now }, Status: running}.ServeHTTP(w, httptest.NewRequest("GET", "https://customer.example"+setupURL(state), nil))
		if p.then != nil || w.Code != 303 || w.Header().Get("Location") != "/setup" || strings.Contains(w.Body.String(), `name="manifest"`) {
			t.Fatalf("saved link re-offered creation or lost canonical progress during cleanup: %d %s", w.Code, w.Body.String())
		}
	})
	// A page can also read the attempt mid-conversion (claimed, nothing
	// saved yet) while the callback and installer save the credentials and
	// clean up. Whatever it observed, its last read before offering creation
	// must be the credentials, which are never deleted.
	inFlight := func(t *testing.T) *interleavedSSM {
		p := attempt(t, managementconfig.ConfigParameter)
		base := p.connectSSM
		for _, name := range []string{"result", "complete", "ready"} {
			delete(base.values, path(state, name))
		}
		delete(base.values, managementconfig.ConfigParameter)
		p.then = func() {
			for name, value := range map[string]string{"result": `{"slug":"mar-test"}`, "complete": "mar-test", "ready": "mar-test"} {
				base.values[path(state, name)] = value
			}
			base.values[managementconfig.ConfigParameter] = `{"client_id":"Iv1.test"}`
			if err := cleanupAttempt(context.Background(), base, state, connectedCleanupFailure); err != nil {
				t.Error(err)
			}
		}
		return p
	}
	t.Run("installation status, credentials saved and cleaned up after their read", func(t *testing.T) {
		p := inFlight(t)
		r := httptest.NewRequest("GET", "https://customer.example/setup", nil)
		r.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
		w := httptest.NewRecorder()
		BrowserSetup{Parameters: p, Status: running}.ServeHTTP(w, r)
		if body := w.Body.String(); p.then != nil || strings.Contains(body, `name="manifest"`) || strings.Contains(body, "settings/apps/new") {
			t.Fatalf("a conversion in flight re-offered App creation: %d %s", w.Code, body)
		}
	})
	t.Run("saved link, credentials saved and cleaned up after their read", func(t *testing.T) {
		p := inFlight(t)
		w := httptest.NewRecorder()
		Handler{Parameters: p, Now: func() time.Time { return now }}.ServeHTTP(w, httptest.NewRequest("GET", "https://customer.example"+setupURL(state), nil))
		if body := w.Body.String(); p.then != nil || strings.Contains(body, `name="manifest"`) || strings.Contains(body, "settings/apps/new") {
			t.Fatalf("a conversion in flight re-offered App creation: %d %s", w.Code, body)
		}
	})
}

// Any run reports its final phase before it ends. A page that read progress
// just before that report and the finished status just after it shows the
// final report, never an earlier step as if no run were working on it.
func TestFinishedRunIsShownFromItsFinalReport(t *testing.T) {
	token := strings.Repeat("s", 43)
	base := &connectSSM{values: map[string]string{managementconfig.OutputsParameter: `{"url":"https://customer.example"}`}}
	for key, value := range map[string]any{
		"identity": BrowserIdentity{Admin: managementconfig.User{ID: 77, Login: "admin", Type: "User"}, Release: strings.Repeat("a", 64)},
		"attempt":  BrowserAttempt{Digest: SetupDigest(token), Expires: time.Now().Add(time.Hour).Unix()},
		"progress": BrowserProgress{Phase: "installing", Message: "Creating your MAR dashboard."},
	} {
		if err := WriteSetup(context.Background(), base, key, value, true); err != nil {
			t.Fatal(err)
		}
	}
	p := &interleavedSSM{connectSSM: base, after: SetupPrefix + "progress", then: func() {
		if err := WriteSetup(context.Background(), base, "progress", BrowserProgress{Phase: "connect_github", Message: "AWS endpoints are ready."}, true); err != nil {
			t.Error(err)
		}
	}}
	succeeded := func(context.Context) (BuildStatus, error) { return BuildStatus{State: "SUCCEEDED"}, nil }
	r := httptest.NewRequest("GET", "https://customer.example/setup", nil)
	r.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
	w := httptest.NewRecorder()
	BrowserSetup{Parameters: p, Status: succeeded}.ServeHTTP(w, r)
	body := w.Body.String()
	if p.then != nil || w.Code != 200 || !strings.Contains(body, "Connect your repositories.") || strings.Contains(body, "isn’t ready yet") {
		t.Fatalf("a finished run was shown from its earlier report: %d %s", w.Code, body)
	}
}

func TestBrowserSetupOwnerChoiceUsesFixedAdministrator(t *testing.T) {
	token := strings.Repeat("s", 43)
	p := &connectSSM{values: map[string]string{managementconfig.OutputsParameter: `{"url":"https://customer.example"}`}}
	for key, value := range map[string]any{
		"identity": BrowserIdentity{Admin: managementconfig.User{ID: 77, Login: "admin", Type: "User"}, Release: strings.Repeat("a", 64)},
		"attempt":  BrowserAttempt{Digest: SetupDigest(token), Expires: time.Now().Add(time.Hour).Unix()},
		"progress": BrowserProgress{Phase: "connect_github"},
	} {
		if err := WriteSetup(context.Background(), p, key, value, true); err != nil {
			t.Fatal(err)
		}
	}
	var looked []string
	stubOrganizationProfile(t, p, strings.Repeat("a", 64), time.Now(), func(login string) { looked = append(looked, "/users/"+login) })
	h := BrowserSetup{Parameters: p}
	lookup := func(form url.Values) string {
		r := httptest.NewRequest("POST", "https://customer.example/setup/lookup", strings.NewReader(form.Encode()))
		r.Header.Set("Origin", "https://customer.example")
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("lookup HTTP %d: %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	// A leftover organization name never changes the personal owner.
	personal := lookup(url.Values{"kind": {"User"}, "owner": {"admin"}, "organization": {"example-org"}})
	if len(looked) != 0 || !strings.Contains(personal, `name="id" value="77"`) || !strings.Contains(personal, "Is this the right GitHub account?") || !strings.Contains(personal, "<fieldset disabled>") {
		t.Fatalf("personal choice did not confirm the fixed administrator: %v %s", looked, personal)
	}
	organization := lookup(url.Values{"kind": {"Organization"}, "owner": {"admin"}, "organization": {" example-org "}})
	if len(looked) != 1 || !strings.HasSuffix(looked[0], "/example-org") || !strings.Contains(organization, `name="id" value="42"`) || !strings.Contains(organization, `value="example-org"`) {
		t.Fatalf("organization lookup did not use the entered name: %v %s", looked, organization)
	}
}

// A failed final workflow after Finish setup belongs to the final step: it
// never offers a GitHub resume that cannot start it. Bootstrap routes to the
// dashboard's owner-only retry; the full function explains recovery only.
func TestBrowserSetupFailedFinishRecoversFinalStep(t *testing.T) {
	token, release := strings.Repeat("s", 43), strings.Repeat("a", 64)
	for _, final := range []bool{false, true} {
		p := &connectSSM{values: map[string]string{managementconfig.OutputsParameter: `{"url":"https://customer.example"}`}}
		for key, value := range map[string]any{
			"identity":         BrowserIdentity{Admin: managementconfig.User{ID: 77, Login: "admin", Type: "User"}, Release: release},
			"attempt":          BrowserAttempt{Digest: SetupDigest(token), Expires: time.Now().Add(time.Hour).Unix()},
			"selection":        Owner{ID: 42, Login: "example-org", Type: "Organization"},
			"github-connected": release,
			"complete":         release,
			"progress":         BrowserProgress{Phase: "failed", Execution: "arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewerInstaller:complete-1", Release: release, Message: "Installation stopped."},
		} {
			if err := WriteSetup(context.Background(), p, key, value, true); err != nil {
				t.Fatal(err)
			}
		}
		h := BrowserSetup{Parameters: p, Final: final, Status: func(context.Context) (BuildStatus, error) { return BuildStatus{State: "FAILED"}, nil }}
		r := httptest.NewRequest("GET", "https://customer.example/setup", nil)
		r.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		body := w.Body.String()
		if w.Code != 200 || !strings.Contains(body, "Step 3 of 3 · Finish setup") || strings.Contains(body, "Connect GitHub<small>In progress") || strings.Contains(body, "Resume GitHub setup") || strings.Contains(body, "Reconcile") {
			t.Fatalf("final=%v: failed Finish setup shown as a GitHub step: %s", final, body)
		}
		retry := strings.Contains(body, "choose Finish setup") && strings.Contains(body, `href="/">Continue →`)
		if retry == final {
			t.Fatalf("final=%v: wrong recovery route (dashboard retry offered=%v): %s", final, retry, body)
		}
		if final && (strings.Contains(body, "<form") || !strings.Contains(body, "rolled back")) {
			t.Fatalf("full function offered a control or lacks recovery guidance: %s", body)
		}
		// After the dashboard starts a retry, the previous failed report can
		// remain until its worker starts. Even an expired browser follows it.
		h.Status = func(context.Context) (BuildStatus, error) {
			return BuildStatus{State: "RUNNING", Running: "arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewerInstaller:complete-2"}, nil
		}
		for _, authorized := range []bool{true, false} {
			if !authorized {
				if err := WriteSetup(context.Background(), p, "attempt", BrowserAttempt{Digest: SetupDigest(token), Expires: time.Now().Add(-time.Hour).Unix()}, true); err != nil {
					t.Fatal(err)
				}
			}
			r = httptest.NewRequest("GET", "https://customer.example/setup", nil)
			if authorized {
				r.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
			}
			w = httptest.NewRecorder()
			h.ServeHTTP(w, r)
			body = w.Body.String()
			if w.Code != 200 || !strings.Contains(body, "Finishing setup in AWS.") || !strings.Contains(body, `data-poll="true"`) || !strings.Contains(body, `http-equiv="refresh"`) || strings.Contains(body, "Setup needs attention") || strings.Contains(body, `href="/">Continue →`) || strings.Contains(body, "To retry installation completion") {
				t.Fatalf("final=%v authorized=%v: running retry kept the old failure instead of following progress: %s", final, authorized, body)
			}
		}
	}
}

// Completion is public. A setup link opened then loses its bearer before the
// page renders, whatever the token's state, and no authority is granted.
func TestBrowserSetupCompletionStripsSetupToken(t *testing.T) {
	token, release := strings.Repeat("s", 43), strings.Repeat("a", 64)
	for name, expires := range map[string]time.Duration{"valid": time.Hour, "expired": -time.Hour} {
		p := &connectSSM{values: map[string]string{}}
		for key, value := range map[string]any{
			"attempt":  BrowserAttempt{Digest: SetupDigest(token), Expires: time.Now().Add(expires).Unix()},
			"progress": BrowserProgress{Phase: "complete", Release: release},
		} {
			if err := WriteSetup(context.Background(), p, key, value, true); err != nil {
				t.Fatal(err)
			}
		}
		h := BrowserSetup{Parameters: p, Final: true, Status: func(context.Context) (BuildStatus, error) { return BuildStatus{State: "SUCCEEDED"}, nil }}
		for _, query := range []string{token, "malformed"} {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("GET", "https://customer.example/setup?token="+query, nil))
			if w.Code != 303 || w.Header().Get("Location") != "/setup" || w.Header().Get("Set-Cookie") != "" || w.Header().Get("Referrer-Policy") != "no-referrer" || strings.Contains(w.Body.String(), query) {
				t.Fatalf("%s %s: token not stripped safely: %d %v", name, query, w.Code, w.Header())
			}
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "https://customer.example/setup", nil))
		if w.Code != 200 || !strings.Contains(w.Body.String(), "Your AWS resources are ready.") {
			t.Fatalf("%s: clean completion page missing: %d", name, w.Code)
		}
	}
}

// A transient status read failure keeps automatic refresh going, including
// without JavaScript, so the page recovers when AWS answers again.
func TestBrowserSetupTransientFailureKeepsRefreshing(t *testing.T) {
	p := &connectSSM{values: map[string]string{}}
	if err := WriteSetup(context.Background(), p, "progress", BrowserProgress{Phase: "completing", Release: strings.Repeat("a", 64)}, true); err != nil {
		t.Fatal(err)
	}
	h := BrowserSetup{Parameters: p, Status: func(context.Context) (BuildStatus, error) { return BuildStatus{}, errors.New("throttled") }}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "https://customer.example/setup", nil))
	body := w.Body.String()
	if w.Code != 503 || !strings.Contains(body, `data-poll="true"`) || !strings.Contains(body, `<noscript><meta http-equiv="refresh"`) {
		t.Fatalf("transient failure stopped refreshing: %d %s", w.Code, body)
	}
}

// Steps follow only reported phases, running work is never a failure, and
// guidance matches what the serving function can do.
func TestBrowserSetupStepsFollowReportedWork(t *testing.T) {
	token, release := strings.Repeat("s", 43), strings.Repeat("a", 64)
	// The run that wrote the progress, and a later one.
	const reported, later = "arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewerInstaller:github-1", "arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewerInstaller:github-2"
	for _, tc := range []struct {
		name, phase, status string
		execution, running  string
		selected, finish    bool
		authorized, final   bool
		want, reject        []string
	}{
		{name: "GitHub connected waits for Continue on its own step", phase: "confirm_installation", status: "SUCCEEDED", authorized: true, selected: true,
			want:   []string{"Step 2 of 3 · Connect GitHub", `class="done active" aria-current="step"><span class="step-number" aria-hidden="true">✓</span><span>Connect GitHub<small>Complete`, `href="/">Continue →`, `data-poll="false"`},
			reject: []string{"Finish setup<small>Complete", `aria-current="step"><span class="step-number" aria-hidden="true">3`, `<li class="active" aria-current="step"`}},
		{name: "dashboard still being prepared", phase: "installing", status: "RUNNING", running: reported,
			want:   []string{"Step 1 of 3 · Prepare AWS", "Preparing your MAR dashboard.", `data-poll="true"`},
			reject: []string{"Prepare AWS<small>Complete", "Connect your repositories."}},
		{name: "owner selection waits until the dashboard is prepared", phase: "installing", status: "RUNNING", running: reported, authorized: true,
			want:   []string{"Preparing your MAR dashboard.", `data-poll="true"`},
			reject: []string{"Choose repository access", `action="/setup/lookup"`}},
		{name: "dashboard report with no run", phase: "installing", status: "SUCCEEDED",
			want:   []string{"Your MAR dashboard isn’t ready yet.", "Open ContinueSetup", `data-poll="false"`},
			reject: []string{"Preparing your MAR dashboard.", "spinner"}},
		{name: "paused before the dashboard", phase: "paused", status: "SUCCEEDED", authorized: true,
			want:   []string{"Setup needs attention", "Step 1 of 3 · Prepare AWS"},
			reject: []string{"Prepare AWS<small>Complete"}},
		{name: "GitHub retry running after a failure", phase: "failed", status: "RUNNING", execution: reported, running: later, authorized: true, selected: true,
			want:   []string{"Preparing GitHub App setup.", "Step 2 of 3 · Connect GitHub", `data-poll="true"`},
			reject: []string{"Setup needs attention", "Resume GitHub setup", "Create GitHub App →", "Installation stopped."}},
		{name: "failing run still shutting down", phase: "failed", status: "RUNNING", execution: reported, running: reported, authorized: true, selected: true,
			want:   []string{"Setup needs attention", "Installation stopped.", "Waiting for AWS to finish stopping this run", `data-poll="true"`},
			reject: []string{"Preparing GitHub App setup.", "retrying"}},
		{name: "failure without a recorded run", phase: "failed", status: "RUNNING", running: later, authorized: true, selected: true,
			want:   []string{"Setup needs attention"},
			reject: []string{"Preparing GitHub App setup.", "retrying"}},
		{name: "failed Finish setup still shutting down", phase: "failed", status: "RUNNING", execution: reported, running: reported, authorized: true, selected: true, finish: true,
			want:   []string{"Setup needs attention", "Step 3 of 3 · Finish setup"},
			reject: []string{"Finishing setup in AWS."}},
		{name: "Finish setup retry over a pause", phase: "paused", status: "RUNNING", execution: reported, running: later, authorized: true, selected: true, finish: true,
			want:   []string{"Finishing setup in AWS.", "Step 3 of 3 · Finish setup"},
			reject: []string{"Preparing GitHub App setup.", "Setup needs attention"}},
		{name: "retry seen without authorization", phase: "failed", status: "RUNNING", execution: reported, running: later,
			want:   []string{"AWS is retrying your installation.", `data-poll="true"`},
			reject: []string{"Setup needs attention"}},
		{name: "completion a later workflow left needing attention", phase: "complete", status: "FAILED",
			want:   []string{"Setup needs attention", "Step 3 of 3 · Finish setup"},
			reject: []string{"Installation finished", "Continue to your workspace"}},
		{name: "unknown phase", phase: "invented", status: "SUCCEEDED", authorized: true, selected: true,
			reject: []string{"<small>Complete"}},
		{name: "account linking stopped, unauthorized", phase: "linking_account", status: "FAILED", execution: reported,
			reject: []string{"continue GitHub setup", "<form"}},
		{name: "read-only failed completion, unauthorized", phase: "failed", status: "SUCCEEDED", finish: true, final: true,
			want:   []string{"Step 3 of 3 · Finish setup", "can’t be retried there"},
			reject: []string{"continue GitHub setup", "<form"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &connectSSM{values: map[string]string{managementconfig.OutputsParameter: `{"url":"https://customer.example"}`}}
			values := map[string]any{
				"identity":   BrowserIdentity{Admin: managementconfig.User{ID: 77, Login: "admin", Type: "User"}, Release: release},
				"attempt":    BrowserAttempt{Digest: SetupDigest(token), Expires: time.Now().Add(time.Hour).Unix()},
				"progress":   BrowserProgress{Phase: tc.phase, Execution: tc.execution, Release: release, Message: "Installation stopped."},
				"onboarding": strings.Repeat("b", 43),
			}
			if tc.selected {
				values["selection"] = Owner{ID: 42, Login: "example-org", Type: "Organization"}
			}
			if tc.finish {
				values["complete"] = release
			}
			for key, value := range values {
				if err := WriteSetup(context.Background(), p, key, value, true); err != nil {
					t.Fatal(err)
				}
			}
			h := BrowserSetup{Parameters: p, Final: tc.final, Status: func(context.Context) (BuildStatus, error) {
				return BuildStatus{State: tc.status, Running: tc.running}, nil
			}}
			r := httptest.NewRequest("GET", "https://customer.example/setup", nil)
			if tc.authorized {
				r.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			body := w.Body.String()
			for _, want := range tc.want {
				if !strings.Contains(body, want) {
					t.Errorf("missing %q", want)
				}
			}
			for _, reject := range tc.reject {
				if strings.Contains(body, reject) {
					t.Errorf("unexpected %q", reject)
				}
			}
			if t.Failed() {
				t.Log(body)
			}
		})
	}
}

// Recovery stays actionable even if status reads fail, and persisted text can
// never choose the AWS-console destination or expose an arbitrary failure cause.
func TestSetupRecoveryLinksUseOnlyValidatedAWSResources(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	for _, execution := range []string{
		"arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewerInstaller:github-failed",
		"https://attacker.example/private-cause",
		"arn:aws:states:eu-west-1:123456789012:execution:MultiAgentReviewerInstaller:other-region",
	} {
		t.Run(execution, func(t *testing.T) {
			p := &connectSSM{values: map[string]string{}}
			if err := WriteSetup(context.Background(), p, "progress", BrowserProgress{Phase: "failed", Execution: execution, Message: "Installation stopped.", Reason: "lambda_quota_insufficient"}, false); err != nil {
				t.Fatal(err)
			}
			h := BrowserSetup{Parameters: p, Status: func(context.Context) (BuildStatus, error) {
				return BuildStatus{}, errors.New("private provider cause must not appear")
			}}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("GET", "https://customer.example/setup", nil))
			body := w.Body.String()
			if w.Code != 503 || !strings.Contains(body, "Open build logs") || !strings.Contains(body, "Open setup stack") || !strings.Contains(body, "Your action") || !strings.Contains(body, "Choose Refresh status to check again.") {
				t.Fatalf("failure has no actionable recovery: %d %s", w.Code, body)
			}
			if strings.Contains(body, "private provider cause") || strings.Contains(body, "attacker.example") || strings.Contains(body, "eu-west-1") {
				t.Fatal("untrusted diagnostic exposed")
			}
			// Anonymous viewers get only the generic workflow list; the exact run
			// ARN would disclose the private AWS account ID.
			if strings.Contains(body, "123456789012") || strings.Contains(body, "executions/details/") || !strings.Contains(body, "Find installation workflow") {
				t.Fatalf("anonymous recovery exposed the private run or lost the workflow link: %s", body)
			}
		})
	}
}

func TestFailedSetupKeepsConsoleLinksInItsAccountAndRegion(t *testing.T) {
	now := time.Now()
	token := strings.Repeat("s", 43)
	for _, tc := range []struct {
		name, region, execution string
		exact                   bool
	}{
		{"owned run", "us-east-1", "arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewerInstaller:github-failed", true},
		{"another account", "us-east-1", "arn:aws:states:us-east-1:999999999999:execution:MultiAgentReviewerInstaller:github-failed", false},
		{"another region", "us-east-1", "arn:aws:states:eu-west-1:123456789012:execution:MultiAgentReviewerInstaller:github-failed", false},
		{"another workflow", "us-east-1", "arn:aws:states:us-east-1:123456789012:execution:OtherInstaller:github-failed", false},
		{"invalid run name", "us-east-1", "arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewerInstaller:unsafe%2Fname", false},
		{"invalid region", "us-east-1.attacker.example", "arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewerInstaller:github-failed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AWS_REGION", tc.region)
			p := &connectSSM{values: map[string]string{}}
			for key, value := range map[string]any{
				"progress": BrowserProgress{Phase: "failed", Reason: "github_connection_failed", Message: "private raw failure must not appear", Execution: tc.execution},
				"identity": BrowserIdentity{Account: "123456789012", Region: "us-east-1", Admin: managementconfig.User{ID: 77, Login: "admin", Type: "User"}},
				"attempt":  BrowserAttempt{Digest: SetupDigest(token), Expires: now.Add(time.Hour).Unix()},
			} {
				if err := WriteSetup(context.Background(), p, key, value, false); err != nil {
					t.Fatal(err)
				}
			}
			h := BrowserSetup{Parameters: p, Status: func(context.Context) (BuildStatus, error) { return BuildStatus{State: "FAILED"}, nil }}
			r := httptest.NewRequest("GET", "https://customer.example/setup", nil)
			r.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			body := w.Body.String()
			if w.Code != 200 || !strings.Contains(body, "The GitHub App connection could not be completed or verified.") || strings.Contains(body, "private raw failure") {
				t.Fatalf("safe failure reason not shown: %d %s", w.Code, body)
			}
			if strings.Contains(body, "Open installation run") != tc.exact {
				t.Fatal("foreign/invalid execution linked, or owned execution hidden")
			}
			if strings.Contains(body, `action="/setup/lookup"`) {
				t.Fatal("stopped setup offered premature account selection")
			}
			if tc.name == "invalid region" && strings.Contains(body, `href="https://us-east-1.attacker.example`) {
				t.Fatal("invalid region became a destination")
			}
		})
	}
}

func TestPreflightFailureShowsSafeCodeBuildReasonAndFinalRecoveryStripsExpiredToken(t *testing.T) {
	ctx := context.Background()
	release := strings.Repeat("a", 64)
	p := &connectSSM{values: map[string]string{}}
	for key, value := range map[string]any{
		"progress": BrowserProgress{Phase: "paused", Release: release, Reason: "build_capacity_exceeded", Message: "private upstream cause must not appear"},
		"complete": release,
		"attempt":  BrowserAttempt{Expires: time.Now().Add(-time.Hour).Unix()},
	} {
		if err := WriteSetup(ctx, p, key, value, false); err != nil {
			t.Fatal(err)
		}
	}
	h := BrowserSetup{Parameters: p, Final: true, Status: func(context.Context) (BuildStatus, error) { return BuildStatus{State: "FAILED"}, nil }}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "https://customer.example/setup?token=expired", nil))
	if w.Code != 303 || w.Header().Get("Location") != "/setup" || w.Header().Get("Set-Cookie") != "" || w.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("expired final link not stripped safely: %d %v", w.Code, w.Header())
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "https://customer.example/setup", nil))
	body := w.Body.String()
	if w.Code != 200 || !strings.Contains(body, "CodeBuild could not start because AWS build capacity or its account quota was exceeded.") || !strings.Contains(body, "No build log may exist.") || strings.Contains(body, "private upstream cause") || strings.Contains(body, "Checked just now") {
		t.Fatalf("preflight cause lost or falsely fresh: %d %s", w.Code, body)
	}
}
