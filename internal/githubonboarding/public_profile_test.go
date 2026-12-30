package githubonboarding

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/managementconfig"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

func TestBrowserOrganizationUsesScopedGrantAndFreezesExactProfile(t *testing.T) {
	now := time.Now().UTC()
	release := strings.Repeat("a", 64)
	installation := "c39b4041-1eb8-4811-9654-23ebd3e24a43"
	token := strings.Repeat("s", 43)
	p := &memoryParameters{values: map[string]string{managementconfig.OutputsParameter: `{"url":"https://customer.example"}`}}
	for k, v := range map[string]any{
		"identity":               BrowserIdentity{Admin: managementconfig.User{ID: 77, Login: "admin", Type: "User"}, Release: release},
		"attempt":                BrowserAttempt{Digest: SetupDigest(token), Expires: now.Add(time.Hour).Unix()},
		"progress":               BrowserProgress{Phase: "connect_github", Release: release},
		"control":                map[string]any{"installation": installation, "release": release, "progress_url": "https://progress.lambda-url.us-east-1.on.aws/"},
		"download-authorization": map[string]any{"token": strings.Repeat("d", 43), "installation_id": installation, "release_id": release, "expires_at": now.Add(time.Hour).Unix()},
	} {
		if err := WriteSetup(context.Background(), p, k, v, false); err != nil {
			t.Fatal(err)
		}
	}
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	calls := 0
	status := 200
	patch := map[string]any{}
	var responseBody string
	var readError error
	starts := 0
	http.DefaultTransport = testevidence.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.String() != "https://multiagentreviewer.com/api/installation-downloads/profile" || r.Method != "POST" || r.Header.Get("Authorization") != "Bearer "+strings.Repeat("d", 43) {
			t.Fatalf("unscoped or unauthenticated lookup: %s", r.URL)
		}
		var input map[string]any
		json.NewDecoder(r.Body).Decode(&input)
		if len(input) != 3 || input["organization_login"] != "Example-Org" || input["installation_id"] != installation || input["release_id"] != release {
			t.Fatalf("invalid profile request: %v", input)
		}
		value := map[string]any{"id": 42, "login": "example-org", "type": "Organization", "installation_id": installation, "release_id": release, "expires_at": now.Add(time.Hour).Unix()}
		for k, v := range patch {
			value[k] = v
		}
		raw, _ := json.Marshal(value)
		var body io.Reader = strings.NewReader(string(raw))
		if responseBody != "" {
			body = strings.NewReader(responseBody)
		}
		if readError != nil {
			body = iotest.ErrReader(readError)
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Retry-After": {"60"}}, Body: io.NopCloser(body)}, nil
	})
	h := BrowserSetup{Parameters: p, Now: func() time.Time { return now }, Start: func(context.Context) error { starts++; return nil }}
	owner := "Example-Org"
	const requestID = "setup-profile-request"
	request := func(path, id string) *httptest.ResponseRecorder {
		form := url.Values{"owner": {owner}, "kind": {"Organization"}, "id": {id}}
		r := httptest.NewRequest("POST", "https://customer.example"+path, strings.NewReader(form.Encode()))
		r = r.WithContext(logctx.With(r.Context(), logctx.HTTPRequestID, requestID))
		r.Header.Set("Origin", "https://customer.example")
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	owner = "x/y"
	if w := request("/setup/lookup", ""); w.Code != 400 || !strings.Contains(w.Body.String(), "Check the organization name") || strings.Contains(w.Body.String(), "Retry no earlier than") || strings.Contains(w.Body.String(), "Open installation progress to renew") {
		t.Fatalf("invalid name recovery: %d %s", w.Code, w.Body.String())
	}
	owner = "Example-Org"
	for _, change := range []map[string]any{{"id": 0}, {"id": 42.5}, {"type": "User"}, {"login": "other"}, {"release_id": "wrong"}, {"expires_at": now.Add(2 * time.Hour).Unix()}} {
		patch = change
		w := request("/setup/owner", "42")
		if w.Code == 303 || p.values[SetupPrefix+"selection"] != "" {
			t.Fatalf("mismatched owner frozen: %d", w.Code)
		}
	}
	patch = map[string]any{}
	status = 429
	if w := request("/setup/lookup", ""); !strings.Contains(w.Body.String(), "Retry no earlier than") {
		t.Fatal("rate time missing")
	}
	for _, inputError := range []string{"github_not_found", "github_type", "github_account"} {
		status = 400
		patch = map[string]any{"error": inputError}
		w := request("/setup/lookup", "")
		if w.Code != 400 || !strings.Contains(w.Body.String(), "Check and correct the organization name") || strings.Contains(w.Body.String(), "Retry no earlier than") || strings.Contains(w.Body.String(), "after service recovery") {
			t.Fatalf("input failure misclassified: %d %s", w.Code, w.Body.String())
		}
	}
	patch = map[string]any{}
	logs := logctxtest.Capture(t, "githubonboarding")
	progress := p.values[SetupPrefix+"progress"]
	for _, test := range []struct {
		status int
		body   string
		err    error
		reason string
		cause  string
	}{
		{502, "<html>private upstream detail</html>", nil, "profile_response_invalid", "*json.SyntaxError"},
		{504, "<html>private upstream detail</html>", nil, "profile_response_invalid", "*json.SyntaxError"},
		{503, "<html>private upstream detail</html>", nil, "profile_response_invalid", "*json.SyntaxError"},
		{503, strings.Repeat("x", 16385), nil, "profile_response_too_large", ""},
		{200, "", errors.New("private upstream detail"), "profile_body_read_failed", "*errors.errorString"},
		{200, "<html>private upstream detail</html>", nil, "", ""},
	} {
		logs.Reset()
		status, responseBody, readError = test.status, test.body, test.err
		w := request("/setup/lookup", "")
		if w.Code != 502 || strings.Contains(w.Body.String(), "private upstream detail") || p.values[SetupPrefix+"selection"] != "" || p.values[SetupPrefix+"progress"] != progress || starts != 0 {
			t.Fatalf("unsafe vendor failure: %d %s", w.Code, w.Body.String())
		}
		records := logctxtest.Records(t, logs.Bytes(), "browser_setup_public_profile_failed")
		if test.reason != "" {
			if !strings.Contains(w.Body.String(), "temporarily unavailable. Retry shortly") || strings.Contains(w.Body.String(), "contact MAR support") || !strings.Contains(w.Body.String(), "Support reference: "+requestID) {
				t.Fatalf("transient vendor failure has no correlated retry guidance: %s", w.Body.String())
			}
			if len(records) != 1 {
				t.Fatalf("want one profile warning, got %v", records)
			}
			line := records[0]
			if line["level"] != "WARN" || line["service_http_status"] != float64(test.status) || line["reason"] != test.reason || line["http_request_id"] != requestID {
				t.Fatalf("wrong profile warning: %v", line)
			}
			for _, name := range []string{"service_request_id", "github_request_id"} {
				if _, exists := line[name]; exists {
					t.Fatalf("profile warning has an unknown %s: %v", name, line)
				}
			}
			cause, exists := line["error_types"]
			types, _ := cause.([]any)
			if test.cause == "" && exists || test.cause != "" && (len(types) != 1 || types[0] != test.cause) {
				t.Fatalf("wrong profile warning cause: %v", line)
			}
		} else if !strings.Contains(w.Body.String(), "invalid public profile; contact MAR support") || len(records) != 0 {
			t.Fatalf("invalid success response no longer fails closed: %s", w.Body.String())
		}
		if strings.Contains(logs.String(), "private upstream detail") || len(logctxtest.Records(t, logs.Bytes(), "browser_setup_public_profile_unavailable")) != 0 {
			t.Fatalf("unexpected profile log: %s", logs)
		}
	}
	responseBody, readError = "", nil
	status = 401
	patch = map[string]any{"request_id": "profile-service-1"}
	logs.Reset()
	if w := request("/setup/lookup", ""); !strings.Contains(w.Body.String(), "Renew download access") {
		t.Fatal("vendor expiry has no renewal action")
	}
	line := onlyRecord(t, logs, "browser_setup_public_profile_failed", token)
	if line["service_request_id"] != "profile-service-1" || line["request_id"] != nil || line["service_http_status"] != float64(401) || line["status"] != nil {
		t.Fatalf("lost service request identity: %v", line)
	}
	patch = nil
	status = 200
	if w := request("/setup/owner", "999"); w.Code != 409 {
		t.Fatal("changed numeric owner accepted")
	}
	if w := request("/setup/owner", "42"); w.Code != 303 {
		t.Fatalf("org selection: %d %s", w.Code, w.Body.String())
	}
	if starts != 1 {
		t.Fatal("selection did not start existing GitHub flow")
	}
	selected := p.values[SetupPrefix+"selection"]
	if w := request("/setup/owner", "99"); w.Code != 409 || p.values[SetupPrefix+"selection"] != selected {
		t.Fatal("selected owner changed")
	}
	delete(p.values, SetupPrefix+"selection")
	before := calls
	var grant map[string]any
	json.Unmarshal([]byte(p.values[SetupPrefix+"download-authorization"]), &grant)
	grant["expires_at"] = now.Unix() - 1
	WriteSetup(context.Background(), p, "download-authorization", grant, true)
	if w := request("/setup/lookup", ""); !strings.Contains(w.Body.String(), "Renew download access") || !strings.Contains(w.Body.String(), `href="https://progress.lambda-url.us-east-1.on.aws/"`) {
		t.Fatal("expiry has no retained private recovery")
	}
	if calls != before {
		t.Fatal("expired grant reached vendor")
	}
	// A recreated setup's starter marker has no local deadline; MAR decides.
	grant["expires_at"], grant["initial"] = 0, true
	WriteSetup(context.Background(), p, "download-authorization", grant, true)
	if w := request("/setup/owner", "42"); w.Code != 303 || calls != before+1 {
		t.Fatalf("starter marker was not checked by MAR: %d %s", w.Code, w.Body.String())
	}
	delete(p.values, SetupPrefix+"selection")
	status = 401
	if w := request("/setup/lookup", ""); !strings.Contains(w.Body.String(), "Renew download access") || calls != before+2 {
		t.Fatal("rejected starter marker has no renewal action")
	}
}

// The browser setup resolves organizations using a current scoped MAR grant.
func stubOrganizationProfile(t *testing.T, p *memoryParameters, release string, now time.Time, visit func(string)) {
	t.Helper()
	const installation = "c39b4041-1eb8-4811-9654-23ebd3e24a43"
	for key, value := range map[string]any{
		"control":                map[string]any{"installation": installation, "release": release},
		"download-authorization": map[string]any{"token": strings.Repeat("d", 43), "installation_id": installation, "release_id": release, "expires_at": now.Add(time.Hour).Unix()},
	} {
		if err := WriteSetup(context.Background(), p, key, value, false); err != nil {
			t.Fatal(err)
		}
	}
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = testevidence.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://multiagentreviewer.com/api/installation-downloads/profile" || r.Header.Get("Authorization") != "Bearer "+strings.Repeat("d", 43) {
			t.Fatal("profile lookup did not use the scoped grant")
		}
		var input struct {
			Login string `json:"organization_login"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Fatal(err)
		}
		visit(input.Login)
		raw, _ := json.Marshal(map[string]any{"id": 42, "login": "example-org", "type": "Organization", "installation_id": installation, "release_id": release, "expires_at": now.Add(time.Hour).Unix()})
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
	})
}
