package githubonboarding

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/managementconfig"
)

type memoryParameters struct{ values map[string]string }

func (m *memoryParameters) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	v, ok := m.values[aws.ToString(in.Name)]
	if !ok {
		return nil, &smithy.GenericAPIError{Code: "ParameterNotFound", Message: "missing"}
	}
	return &ssm.GetParameterOutput{Parameter: &types.Parameter{Name: in.Name, Value: aws.String(v)}}, nil
}
func (m *memoryParameters) PutParameter(_ context.Context, in *ssm.PutParameterInput, _ ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	name := aws.ToString(in.Name)
	if _, ok := m.values[name]; ok && !aws.ToBool(in.Overwrite) {
		return nil, &types.ParameterAlreadyExists{}
	}
	m.values[name] = aws.ToString(in.Value)
	return &ssm.PutParameterOutput{}, nil
}

type fakeConverter struct {
	result Result
	err    error
	calls  int
}

func (f *fakeConverter) Convert(context.Context, string) (Result, error) {
	f.calls++
	return f.result, f.err
}

func fixture(t *testing.T) (Handler, *memoryParameters, *fakeConverter, string, Request) {
	t.Helper()
	state := strings.Repeat("a", 43)
	now := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
	req := Request{State: state, Owner: "conn-castle", OwnerID: 9, OwnerType: "Organization", Admin: "nicholasjconn", AdminID: 77, AppName: "MAR conn-castle abc123", LifecycleURL: "https://lifecycle.example", ManagementURL: "https://management.example", WebhookURL: "https://webhook.example/", ExpiresAt: now.Add(time.Hour)}
	raw, _ := json.Marshal(req)
	params := &memoryParameters{values: map[string]string{path(state, "request"): string(raw)}}
	convert := &fakeConverter{result: Result{ID: 123, Slug: "mar-test", ClientID: "Iv1.test", ClientSecret: "secret", WebhookSecret: "hook", PEM: "-----BEGIN RSA PRIVATE KEY-----\nkey\n-----END RSA PRIVATE KEY-----", Owner: Owner{Login: "conn-castle", ID: 9, Type: "Organization"}, Permissions: permissions(), Events: []string{"pull_request"}}}
	return Handler{Parameters: params, GitHub: convert, Now: func() time.Time { return now }}, params, convert, state, req
}

// browserCreationPage exercises the authorized browser boundary that offers App
// creation. The unauthenticated saved link only bridges credentials to GitHub.
func browserCreationPage(t *testing.T, h Handler, p *memoryParameters, req Request) *httptest.ResponseRecorder {
	t.Helper()
	token := strings.Repeat("s", 43)
	for key, value := range map[string]any{
		"identity":   BrowserIdentity{Admin: managementconfig.User{ID: req.AdminID, Login: req.Admin, Type: "User"}},
		"attempt":    BrowserAttempt{Digest: SetupDigest(token), Expires: h.now().Add(time.Hour).Unix()},
		"selection":  Owner{ID: req.OwnerID, Login: req.Owner, Type: req.OwnerType},
		"progress":   BrowserProgress{Phase: "connect_github"},
		"onboarding": req.State,
	} {
		if err := WriteSetup(context.Background(), p, key, value, true); err != nil {
			t.Fatal(err)
		}
	}
	r := httptest.NewRequest("GET", "https://management.example/setup", nil)
	r.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
	w := httptest.NewRecorder()
	BrowserSetup{Parameters: &connectSSM{values: p.values}, Now: h.Now}.ServeHTTP(w, r)
	return w
}

func TestSetupRendersExactNoScriptManifest(t *testing.T) {
	h, p, _, state, req := fixture(t)
	w := browserCreationPage(t, h, p, req)
	body := w.Body.String()
	if w.Code != 200 || !strings.Contains(body, `action="/setup/create-app?state=`+state+`"`) {
		t.Fatalf("unexpected setup: %d %s", w.Code, body)
	}
	for _, want := range []string{"github/manifest/callback", "github/install/callback",
		"https://management.example/auth/callback", "https://lifecycle.example/auth/callback", "pull_request", "check_run", "issue_comment", "checks", "issues", "webhook.example"} {
		if !strings.Contains(body, want) {
			t.Errorf("manifest missing %q", want)
		}
	}
	manifest, _ := json.Marshal(req.manifest())
	if strings.Contains(string(manifest), "client_secret") || strings.Contains(string(manifest), "pem") {
		t.Fatal("credential field in manifest")
	}
}

func TestManifestRequestsOnlyCurrentProductPermissions(t *testing.T) {
	_, _, _, _, req := fixture(t)
	p := req.manifest()["default_permissions"].(map[string]string)
	if len(p) != 4 || p["contents"] != "read" || p["pull_requests"] != "write" || p["checks"] != "write" || p["issues"] != "read" {
		t.Fatalf("unexpected App permission request: %v", p)
	}
}

func TestPersonalManifestUsesDocumentedStateAction(t *testing.T) {
	h, p, _, state, req := fixture(t)
	req.Owner, req.OwnerType = "nicholasjconn", "User"
	raw, _ := json.Marshal(req)
	p.values[path(state, "request")] = string(raw)
	browserCreationPage(t, h, p, req)
	p.values[managementconfig.OutputsParameter] = `{"url":"https://management.example"}`
	manifest, _ := json.Marshal(req.manifest())
	form := url.Values{"manifest": {string(manifest)}}
	r := httptest.NewRequest("POST", "https://management.example/setup/create-app?state="+state, strings.NewReader(form.Encode()))
	r.Header.Set("Origin", "https://management.example")
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(&http.Cookie{Name: setupCookie, Value: strings.Repeat("s", 43)})
	w := httptest.NewRecorder()
	BrowserSetup{Parameters: &connectSSM{values: p.values}, Now: h.Now}.ServeHTTP(w, r)
	if w.Code != http.StatusTemporaryRedirect || w.Header().Get("Location") != "https://github.com/settings/apps/new?state="+state {
		t.Fatal("personal action or CSRF state missing")
	}
}

func TestCallbackStoresSecretsOnceAndNeverRendersThem(t *testing.T) {
	h, p, g, state, _ := fixture(t)
	target := "https://management.example/github/manifest/callback?state=" + state + "&code=one-time"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
	if w.Code != http.StatusSeeOther || g.calls != 1 {
		t.Fatalf("callback: %d calls=%d", w.Code, g.calls)
	}
	stored := p.values[path(state, "result")]
	for _, want := range []string{"secret", "hook", "PRIVATE KEY"} {
		if !strings.Contains(stored, want) {
			t.Errorf("stored result missing %q", want)
		}
	}
	if strings.Contains(w.Body.String(), "secret") || strings.Contains(w.Body.String(), "PRIVATE KEY") {
		t.Fatal("secret rendered")
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
	if w.Code != http.StatusSeeOther || g.calls != 1 {
		t.Fatalf("replay reconverted: %d calls=%d", w.Code, g.calls)
	}
}

func TestSetupWaitsForReadyBeforeInstall(t *testing.T) {
	h, p, _, state, _ := fixture(t)
	p.values[path(state, "complete")] = "mar-test"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/setup?state="+state, nil))
	if strings.Contains(w.Body.String(), "installations/new") || !strings.Contains(w.Body.String(), `data-poll="true"`) {
		t.Fatal("installation exposed before credentials ready")
	}
	p.values[path(state, "ready")] = "mar-test"
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/setup?state="+state, nil))
	if !strings.Contains(w.Body.String(), "https://github.com/apps/mar-test/installations/new") {
		t.Fatal("missing install link after ready")
	}
}

func TestBrowserApprovalOffersOptionalIconOnlyAfterCredentialsAreReady(t *testing.T) {
	h, p, convert, state, _ := fixture(t)
	get := func(target string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example"+target, nil))
		return w
	}
	callback := "/github/manifest/callback?state=" + state + "&code=once&flow=browser"
	w := get(callback)
	continuation := w.Header().Get("Location")
	if w.Code != 303 || continuation != "/github/setup?state="+state || convert.calls != 1 {
		t.Fatal("GitHub creation did not preserve the browser continuation")
	}
	if err := WriteSetup(context.Background(), p, "progress", BrowserProgress{Phase: string(AwaitingAppApproval)}, true); err != nil {
		t.Fatal(err)
	}
	h.Status = func(context.Context) (BuildStatus, error) {
		t.Fatal("the approval return should work without a running build")
		return BuildStatus{}, nil
	}
	if w = get(continuation); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/setup" {
		t.Fatal("the approval return did not continue from the saved checkpoint")
	}
	if err := WriteSetup(context.Background(), p, "progress", BrowserProgress{Phase: string(AwaitingRepositoryApproval)}, true); err != nil {
		t.Fatal(err)
	}
	p.values[path(state, "ready")] = "mar-test"
	if w = get(continuation); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "https://github.com/apps/mar-test/installations/new") {
		t.Fatal("saved state link lost repository selection in a browser without the setup cookie")
	}
	delete(p.values, path(state, "ready"))
	h.Status = nil
	w = get(continuation)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `data-poll="true"`) || w.Header().Get("Location") != "" || strings.Contains(w.Body.String(), "Create GitHub App") {
		t.Fatal("Browser continued before AWS secured credentials or offered duplicate creation")
	}
	p.values[path(state, "ready")] = "mar-test"
	w = get(continuation)
	if w.Code != 200 || w.Header().Get("Location") != "" || !strings.Contains(w.Body.String(), "Add MAR’s icon to your reviews.") || !strings.Contains(w.Body.String(), `href="https://github.com/apps/mar-test/installations/new">Skip for now`) {
		t.Fatal("Ready browser flow did not offer the optional icon page and a direct skip to GitHub")
	}
	check := httptest.NewRequest("GET", "https://management.example"+continuation, nil)
	check.Header.Set("X-MAR-Status", "1")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, check)
	if w.Code != 200 || w.Header().Get("Location") != "" || !strings.Contains(w.Body.String(), "Add MAR’s icon to your reviews.") || !strings.Contains(w.Body.String(), `data-poll="false"`) {
		t.Fatal("A background check did not stop on the optional icon page")
	}
	w = get("/github/install/callback?state=" + state + "&flow=browser&installation_id=123")
	if w.Code != 303 || w.Header().Get("Location") != "/setup?github=returned" {
		t.Fatal("Repository approval did not return to the installation status in the same tab")
	}
	if replay := get(callback); replay.Code != 303 || convert.calls != 1 {
		t.Fatal("Browser callback replay created or converted another App")
	}
	w = get("/github/setup?state=" + state)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Add MAR’s icon to your reviews.") {
		t.Fatal("saved onboarding link lost the browser continuation")
	}
	p.values[path(state, "failed")] = "app-settings-mismatch"
	w = get(continuation)
	if w.Code != 303 || w.Header().Get("Location") != "/setup" {
		t.Fatal("Failed App verification did not return to the installation status")
	}
	if w = get("/github/setup?state=" + state); w.Code != 303 || w.Header().Get("Location") != "/setup" {
		t.Fatal("saved onboarding link lost canonical recovery")
	}
	// GitHub's return grants nothing, so a late or replayed one reaches the
	// installation status even after the request is gone or expired.
	delete(p.values, path(state, "request"))
	for _, target := range []string{"/github/install/callback?state=" + state + "&flow=browser", "/github/install/callback?flow=browser&installation_id=1"} {
		if w = get(target); w.Code != 303 || w.Header().Get("Location") != "/setup?github=returned" {
			t.Fatalf("A late GitHub return did not reach the installation status: %d", w.Code)
		}
	}
	// After cleanup, a saved browser link returns to installation progress
	// with or without a flow query.
	if w = get(continuation); w.Code != 303 || w.Header().Get("Location") != "/setup" {
		t.Fatalf("A cleaned-up browser link did not return to the installation status: %d", w.Code)
	}
	if w = get("/github/setup?state=" + state); w.Code != 303 || w.Header().Get("Location") != "/setup" {
		t.Fatalf("saved link lost browser recovery: %d", w.Code)
	}
	// A creation callback without its request cannot save GitHub's one-time
	// credentials. It stays a 410 that keeps the existing App and points to
	// installation status regardless of the flow query.
	if w = get(callback); w.Code != 410 || !strings.Contains(w.Body.String(), "Review installation status →") || !strings.Contains(w.Body.String(), "don’t create another one") || strings.Contains(w.Body.String(), "installer") || convert.calls != 1 {
		t.Fatalf("A browser creation callback without its request lacked browser recovery: %d", w.Code)
	}
	if w = get(strings.Replace(callback, "&flow=browser", "", 1)); w.Code != 410 || !strings.Contains(w.Body.String(), "Review installation status →") {
		t.Fatalf("creation callback lost browser recovery: %d", w.Code)
	}
}

func TestSetupRecoversFromStoredResultWithoutOfferingCreation(t *testing.T) {
	h, p, g, state, _ := fixture(t)
	stored, _ := json.Marshal(g.result)
	p.values[path(state, "result")] = string(stored)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/setup?state="+state, nil))
	body := w.Body.String()
	if w.Code != 200 || strings.Contains(body, "Create GitHub App") || strings.Contains(body, "settings/apps/new") {
		t.Fatalf("setup offered another App creation: %d %s", w.Code, body)
	}
	if !strings.Contains(w.Body.String(), `data-poll="true"`) || !strings.Contains(body, "Preparing your GitHub connection.") {
		t.Fatalf("stored result did not resume credential securing: %s", body)
	}
	if p.values[path(state, "complete")] != "mar-test" {
		t.Fatalf("complete marker not recovered from stored result: %q", p.values[path(state, "complete")])
	}
}

func TestCallbackDoesNotConvertWhenResultAlreadyStored(t *testing.T) {
	h, p, g, state, _ := fixture(t)
	first := g.result
	stored, _ := json.Marshal(first)
	p.values[path(state, "result")] = string(stored)
	g.result = Result{ID: 999, Slug: "other-app", ClientID: "Iv1.other", ClientSecret: "other-secret", WebhookSecret: "other-hook", PEM: "-----BEGIN RSA PRIVATE KEY-----\nother\n-----END RSA PRIVATE KEY-----", Owner: Owner{Login: "conn-castle", ID: 9, Type: "Organization"}, Permissions: permissions(), Events: []string{"pull_request"}}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/manifest/callback?state="+state+"&code=second-app", nil))
	if w.Code != http.StatusSeeOther || g.calls != 0 {
		t.Fatalf("callback reconverted stored result: %d calls=%d", w.Code, g.calls)
	}
	if p.values[path(state, "result")] != string(stored) {
		t.Fatal("stored conversion was replaced")
	}
	if p.values[path(state, "complete")] != first.Slug {
		t.Fatalf("complete marked with %q, want %q", p.values[path(state, "complete")], first.Slug)
	}
}

type resultRaceParameters struct {
	*memoryParameters
	resultGets int
}

func (r *resultRaceParameters) GetParameter(ctx context.Context, in *ssm.GetParameterInput, opts ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	if strings.HasSuffix(aws.ToString(in.Name), "/result") {
		r.resultGets++
		if r.resultGets == 1 {
			return nil, &smithy.GenericAPIError{Code: "ParameterNotFound", Message: "missing"}
		}
	}
	return r.memoryParameters.GetParameter(ctx, in, opts...)
}

func (r *resultRaceParameters) PutParameter(ctx context.Context, in *ssm.PutParameterInput, opts ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	if strings.HasSuffix(aws.ToString(in.Name), "/result") {
		return nil, &types.ParameterAlreadyExists{}
	}
	return r.memoryParameters.PutParameter(ctx, in, opts...)
}

func TestCallbackRejectsMismatchedStoredConversion(t *testing.T) {
	h, p, g, state, _ := fixture(t)
	first := g.result
	stored, _ := json.Marshal(first)
	p.values[path(state, "result")] = string(stored)
	h.Parameters = &resultRaceParameters{memoryParameters: p}
	g.result = Result{ID: 999, Slug: "other-app", ClientID: "Iv1.other", ClientSecret: "other-secret", WebhookSecret: "other-hook", PEM: "-----BEGIN RSA PRIVATE KEY-----\nother\n-----END RSA PRIVATE KEY-----", Owner: Owner{Login: "conn-castle", ID: 9, Type: "Organization"}, Permissions: permissions(), Events: []string{"pull_request"}}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/manifest/callback?state="+state+"&code=second-app", nil))
	if w.Code != http.StatusConflict || g.calls != 1 {
		t.Fatalf("mismatched conversion not rejected: %d calls=%d body=%s", w.Code, g.calls, w.Body.String())
	}
	if p.values[path(state, "complete")] != "" {
		t.Fatalf("complete marked from second App: %q", p.values[path(state, "complete")])
	}
	if p.values[path(state, "result")] != string(stored) {
		t.Fatal("first conversion was replaced")
	}
}

func TestCallbackRejectsMismatchedOrOversizedResult(t *testing.T) {
	for _, scenario := range []string{"key", "size"} {
		t.Run(scenario, func(t *testing.T) {
			h, p, g, state, _ := fixture(t)
			if scenario == "key" {
				g.result.PEM = "not a key"
			} else {
				g.result.PEM = "-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("x", 4096) + "\n-----END PRIVATE KEY-----"
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/manifest/callback?state="+state+"&code=x", nil))
			if w.Code < 400 || p.values[path(state, "result")] != "" {
				t.Fatalf("unsafe result stored: %d", w.Code)
			}
		})
	}
}

func TestValidateResultSubscriptions(t *testing.T) {
	_, _, g, _, req := fixture(t)
	for _, events := range [][]string{{"pull_request"}, {"pull_request", "check_run"}, {"check_run", "pull_request"},
		{"pull_request", "issue_comment"}, {"pull_request", "check_run", "issue_comment"}} {
		g.result.Events = events
		if err := validateResult(req, g.result); err != nil {
			t.Fatalf("events %v: %v", events, err)
		}
	}
	for _, events := range [][]string{{"check_run"}, {"pull_request", "issues"}, {"pull_request", "check_run", "issues"}, {"pull_request", "pull_request"}} {
		g.result.Events = events
		if validateResult(req, g.result) == nil {
			t.Fatalf("accepted unexpected events %v", events)
		}
	}
}

func TestExactResultAllowsMetadataAndReadOnlyIssues(t *testing.T) {
	_, _, g, _, req := fixture(t)
	g.result.Permissions["metadata"] = "read"
	if err := validateResult(req, g.result); err != nil {
		t.Fatalf("implicit metadata rejected: %v", err)
	}
	g.result.Permissions["issues"] = "write"
	if validateResult(req, g.result) == nil {
		t.Fatal("issues:write accepted")
	}
	g.result.Permissions["issues"] = "read"
	if err := validateResult(req, g.result); err != nil {
		t.Fatalf("optional issues:read rejected: %v", err)
	}
	g.result.Owner.Login = "renamed-owner"
	if err := validateResult(req, g.result); err != nil {
		t.Fatalf("same numeric owner rename rejected: %v", err)
	}
	g.result.Owner.Login = req.Owner
	g.result.Owner.ID++
	if validateResult(req, g.result) == nil {
		t.Fatal("matching handle with a different numeric owner accepted")
	}
	g.result.Owner.ID = req.OwnerID
	g.result.Owner.Login = req.Owner
	g.result.Permissions["administration"] = "write"
	if validateResult(req, g.result) == nil {
		t.Fatal("excess permission accepted")
	}
}

// captureLogs installs the production JSON handler into a buffer.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	t.Setenv("MAR_LOG_LEVEL", "DEBUG")
	logctx.Start(&logs, "githubonboarding")
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

func logRecords(t *testing.T, logs *bytes.Buffer, msg string) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("non-JSON log line %q", line)
		}
		if record["msg"] == msg {
			records = append(records, record)
		}
	}
	return records
}

// onlyRecord returns the single msg record and checks it never carries the
// onboarding state (which authorizes the setup link) or the creation code.
func onlyRecord(t *testing.T, logs *bytes.Buffer, msg, state string) map[string]any {
	t.Helper()
	if strings.Contains(logs.String(), state) || strings.Contains(logs.String(), "one-time") {
		t.Fatalf("log exposed onboarding state or code: %s", logs.String())
	}
	records := logRecords(t, logs, msg)
	if len(records) != 1 {
		t.Fatalf("want one %s record, got %v", msg, records)
	}
	return records[0]
}

// failingParameters fails GetParameter or PutParameter for names ending in a
// suffix, with an AWS API error whose message must never be logged.
type failingParameters struct {
	*memoryParameters
	getSuffix, putSuffix string
	code                 string
	puts                 int
}

func (f *failingParameters) GetParameter(ctx context.Context, in *ssm.GetParameterInput, opts ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	if f.getSuffix != "" && strings.HasSuffix(aws.ToString(in.Name), f.getSuffix) {
		return nil, &smithy.GenericAPIError{Code: f.code, Message: "raw service text"}
	}
	return f.memoryParameters.GetParameter(ctx, in, opts...)
}

func (f *failingParameters) PutParameter(ctx context.Context, in *ssm.PutParameterInput, opts ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	if f.putSuffix != "" && strings.HasSuffix(aws.ToString(in.Name), f.putSuffix) {
		f.puts++
		return nil, &smithy.GenericAPIError{Code: f.code, Message: "raw service text"}
	}
	return f.memoryParameters.PutParameter(ctx, in, opts...)
}

func TestCallbackConversionFailureIsLoggedAndStoresNothing(t *testing.T) {
	h, p, g, state, _ := fixture(t)
	g.err = &Error{Reason: "github_rejected", Message: "GitHub conversion rejected (HTTP 422, convert_manifest, request ABCD:1234)", Operation: "convert_manifest", HTTPStatus: 422, GitHubRequestID: "ABCD:1234"}
	logs := captureLogs(t)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/manifest/callback?state="+state+"&code=one-time", nil))
	if w.Code != http.StatusBadGateway || p.values[path(state, "result")] != "" {
		t.Fatalf("conversion failure: %d stored=%q", w.Code, p.values[path(state, "result")])
	}
	record := onlyRecord(t, logs, "github_onboarding_failed", state)
	if record["level"] != "ERROR" || record["reason"] != "conversion_failed" || record["cause_reason"] != "github_rejected" || record["github_operation"] != "convert_manifest" || record["github_status"] != float64(422) || record["github_request_id"] != "ABCD:1234" || record["response_status"] != float64(502) || record["route"] != "/github/manifest/callback" || record["state_digest"] != stateDigest(state) {
		t.Fatalf("conversion failure record: %v", record)
	}
}

func TestCallbackResultStoreFailureRendersRecoveryAndLogs(t *testing.T) {
	h, p, _, state, _ := fixture(t)
	params := &failingParameters{memoryParameters: p, putSuffix: "/result", code: "ThrottlingException"}
	h.Parameters = params
	logs := captureLogs(t)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/manifest/callback?state="+state+"&code=one-time", nil))
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "App created but setup needs recovery") || params.puts != 3 {
		t.Fatalf("store failure: %d puts=%d %s", w.Code, params.puts, w.Body.String())
	}
	if _, ok := p.values[path(state, "result")]; ok {
		t.Fatal("result stored despite failure")
	}
	if strings.Contains(logs.String(), "raw service text") {
		t.Fatal("logged raw SDK text")
	}
	record := onlyRecord(t, logs, "github_onboarding_failed", state)
	if record["level"] != "ERROR" || record["reason"] != "result_store_failed" || record["error_code"] != "ThrottlingException" || record["aws_operation"] != "PutParameter" || record["response_status"] != float64(503) {
		t.Fatalf("store failure record: %v", record)
	}
}

func TestCallbackCompleteMarkerFailureKeepsCredentialsAndLogs(t *testing.T) {
	h, p, _, state, _ := fixture(t)
	h.Parameters = &failingParameters{memoryParameters: p, putSuffix: "/complete", code: "AccessDeniedException"}
	logs := captureLogs(t)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/manifest/callback?state="+state+"&code=one-time", nil))
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "setup confirmation delayed") || p.values[path(state, "result")] == "" {
		t.Fatalf("marker failure: %d %s", w.Code, w.Body.String())
	}
	record := onlyRecord(t, logs, "github_onboarding_failed", state)
	if record["reason"] != "complete_marker_failed" || record["error_code"] != "AccessDeniedException" {
		t.Fatalf("marker failure record: %v", record)
	}
}

func TestSetupRecordsSwallowedCompleteMarkerFailure(t *testing.T) {
	h, p, g, state, _ := fixture(t)
	stored, _ := json.Marshal(g.result)
	p.values[path(state, "result")] = string(stored)
	h.Parameters = &failingParameters{memoryParameters: p, putSuffix: "/complete", code: "ThrottlingException"}
	logs := captureLogs(t)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/setup?state="+state, nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Preparing your GitHub connection.") {
		t.Fatalf("stored result must still resume: %d", w.Code)
	}
	record := onlyRecord(t, logs, "github_onboarding_marker_failed", state)
	if record["level"] != "WARN" || record["reason"] != "complete_marker_failed" || record["error_code"] != "ThrottlingException" || record["state_digest"] != stateDigest(state) {
		t.Fatalf("marker record: %v", record)
	}
}

func TestHandlerStillRejectsExpiredRequestWithStoredResult(t *testing.T) {
	h, p, g, state, _ := fixture(t)
	stored, _ := json.Marshal(g.result)
	p.values[path(state, "result")] = string(stored)
	h.Now = func() time.Time { return time.Date(2026, 9, 9, 13, 0, 0, 0, time.UTC) }
	logs := captureLogs(t)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/setup?state="+state, nil))
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/setup" {
		t.Fatalf("expired request did not return to authorized setup: %d", w.Code)
	}
	record := onlyRecord(t, logs, "github_onboarding_redirected", state)
	if record["level"] != "INFO" || record["reason"] != "request_expired" {
		t.Fatalf("expiry record: %v", record)
	}
}

func TestRequestReadFailureIsRetryableNotExpired(t *testing.T) {
	h, p, _, state, _ := fixture(t)
	h.Parameters = &failingParameters{memoryParameters: p, getSuffix: "/request", code: "AccessDeniedException"}
	logs := captureLogs(t)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/setup?state="+state, nil))
	if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), "expired") {
		t.Fatalf("denied request read reported as expired: %d %s", w.Code, w.Body.String())
	}
	record := onlyRecord(t, logs, "github_onboarding_failed", state)
	if record["level"] != "ERROR" || record["reason"] != "request_read_failed" || record["error_code"] != "AccessDeniedException" {
		t.Fatalf("request read record: %v", record)
	}
}

func TestInvalidStateIsLoggedWithoutState(t *testing.T) {
	h, _, _, _, _ := fixture(t)
	logs := captureLogs(t)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/setup?state=short-secret", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid state: %d", w.Code)
	}
	record := onlyRecord(t, logs, "github_onboarding_failed", "short-secret")
	if record["level"] != "DEBUG" || record["reason"] != "state_invalid" || record["state_digest"] != nil {
		t.Fatalf("invalid state record: %v", record)
	}
}

type failingWriter struct{ header http.Header }

func (f *failingWriter) Header() http.Header       { return f.header }
func (f *failingWriter) WriteHeader(int)           {}
func (f *failingWriter) Write([]byte) (int, error) { return 0, errors.New("client disconnected") }

func TestRenderFailureIsLogged(t *testing.T) {
	h, p, _, state, _ := fixture(t)
	p.values[path(state, "complete")] = "mar-test"
	logs := captureLogs(t)
	h.ServeHTTP(&failingWriter{header: http.Header{}}, httptest.NewRequest(http.MethodGet, "https://management.example/github/setup?state="+state, nil))
	record := onlyRecord(t, logs, "github_onboarding_failed", state)
	if record["level"] != "ERROR" || record["reason"] != "render_failed" || record["response_status"] != float64(200) {
		t.Fatalf("render record: %v", record)
	}
}

func TestClientConvertHTTPContract(t *testing.T) {
	_, _, g, _, _ := fixture(t)
	var gotPath string
	status, body := http.StatusCreated, ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		if r.Method != http.MethodPost || r.Header.Get("X-GitHub-Api-Version") == "" {
			t.Errorf("unexpected conversion request %s", r.Method)
		}
		w.Header().Set("X-GitHub-Request-Id", "ABCD:1234")
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	defer server.Close()
	client := Client{HTTP: server.Client(), APIURL: server.URL}
	raw, _ := json.Marshal(g.result)
	body = string(raw)
	result, err := client.Convert(context.Background(), "code/../x")
	if err != nil || !sameConversion(result, g.result) || gotPath != "/app-manifests/code%2F..%2Fx/conversions" {
		t.Fatalf("201 conversion: %v path=%s", err, gotPath)
	}
	for _, test := range []struct {
		name, reason, body string
		status             int
	}{
		{name: "rejected", reason: "github_rejected", status: http.StatusUnprocessableEntity, body: `{"message":"secret-bearing body"}`},
		{name: "oversized", reason: "github_response_invalid", status: http.StatusCreated, body: strings.Repeat("x", 256<<10+1)},
		{name: "not JSON", reason: "github_response_invalid", status: http.StatusCreated, body: "secret-bearing body"},
	} {
		status, body = test.status, test.body
		_, err = client.Convert(context.Background(), "code")
		var typed *Error
		if !errors.As(err, &typed) || typed.Reason != test.reason || typed.Operation != "convert_manifest" || typed.HTTPStatus != test.status || typed.GitHubRequestID != "ABCD:1234" || strings.Contains(err.Error(), "secret-bearing") || !strings.Contains(err.Error(), "ABCD:1234") {
			t.Fatalf("%s: %#v", test.name, err)
		}
	}
	server.Close()
	_, err = client.Convert(context.Background(), "code")
	var typed *Error
	if !errors.As(err, &typed) || typed.Reason != "github_unavailable" || typed.HTTPStatus != 0 {
		t.Fatalf("transport failure: %#v", err)
	}
}

func TestSetupSendsFailedAttemptToBrowserRecovery(t *testing.T) {
	for _, marker := range []string{"app-settings-mismatch", "result-invalid"} {
		h, p, _, state, _ := fixture(t)
		p.values[path(state, "complete")] = "mar-test"
		p.values[path(state, "failed")] = marker
		logs := captureLogs(t)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/setup?state="+state, nil))
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/setup" || strings.Contains(w.Body.String(), "installations/new") {
			t.Fatalf("%s: failed attempt lost browser recovery: %d %s", marker, w.Code, w.Body.String())
		}
		record := onlyRecord(t, logs, "github_onboarding_redirected", state)
		if record["reason"] != "attempt_failed" || record["level"] != "WARN" {
			t.Fatalf("%s: record %v", marker, record)
		}
	}
}

func TestCallbackKeepsOneManifestCodeAcrossUncertainConversion(t *testing.T) {
	h, p, g, state, req := fixture(t)
	g.err = errors.New("transport failure")
	first := httptest.NewRecorder()
	h.ServeHTTP(first, httptest.NewRequest("GET", "https://management.example/github/manifest/callback?state="+state+"&code=original", nil))
	if first.Code != 502 || g.calls != 1 {
		t.Fatalf("unexpected first outcome: %d %d", first.Code, g.calls)
	}
	other := httptest.NewRecorder()
	h.ServeHTTP(other, httptest.NewRequest("GET", "https://management.example/github/manifest/callback?state="+state+"&code=different-app", nil))
	if other.Code != 409 || g.calls != 1 {
		t.Fatal("a second App conversion replaced an uncertain first conversion")
	}
	setup := browserCreationPage(t, h, p, req)
	if setup.Code != 409 || strings.Contains(setup.Body.String(), `name="manifest"`) || !strings.Contains(setup.Body.String(), "go back to it and reload it") {
		t.Fatalf("uncertain conversion offered another App: %d %s", setup.Code, setup.Body.String())
	}
	g.err = nil
	retry := httptest.NewRecorder()
	h.ServeHTTP(retry, httptest.NewRequest("GET", "https://management.example/github/manifest/callback?state="+state+"&code=original", nil))
	if retry.Code != 303 || g.calls != 2 || p.values[path(state, "result")] == "" {
		t.Fatalf("same-code recovery failed: %d %d", retry.Code, g.calls)
	}
}

// Model SSM's ciphertext-on-read behavior instead of letting the memory fake
// silently decrypt every parameter. Non-secret markers must survive a retry.
type encryptedMarkers struct {
	*memoryParameters
	secure map[string]bool
}

func (p *encryptedMarkers) PutParameter(ctx context.Context, in *ssm.PutParameterInput, opts ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	out, err := p.memoryParameters.PutParameter(ctx, in, opts...)
	if err == nil {
		p.secure[aws.ToString(in.Name)] = in.Type == types.ParameterTypeSecureString
	}
	return out, err
}
func (p *encryptedMarkers) GetParameter(ctx context.Context, in *ssm.GetParameterInput, opts ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	out, err := p.memoryParameters.GetParameter(ctx, in, opts...)
	if err == nil && p.secure[aws.ToString(in.Name)] && !aws.ToBool(in.WithDecryption) {
		out.Parameter.Value = aws.String("opaque encrypted value")
	}
	return out, err
}
func TestSameManifestCodeRetriesWithSSMEncryptionSemantics(t *testing.T) {
	h, p, g, state, _ := fixture(t)
	h.Parameters = &encryptedMarkers{memoryParameters: p, secure: map[string]bool{}}
	g.err = errors.New("transient GitHub failure")
	target := "https://management.example/github/manifest/callback?state=" + state + "&code=original"
	first := httptest.NewRecorder()
	h.ServeHTTP(first, httptest.NewRequest("GET", target, nil))
	if first.Code != 502 {
		t.Fatal(first.Code)
	}
	g.err = nil
	retry := httptest.NewRecorder()
	h.ServeHTTP(retry, httptest.NewRequest("GET", target, nil))
	if retry.Code != 303 {
		t.Fatalf("legitimate retry rejected after encrypted marker read: %d %s", retry.Code, retry.Body.String())
	}
}

func TestRejectedConversionRetainsUncertainClaimAndNamesSafeRecovery(t *testing.T) {
	h, p, g, state, _ := fixture(t)
	// A previous accepted conversion may have lost its response. GitHub's
	// subsequent 404/422 cannot prove that no credentials were ever issued.
	g.err = errors.New("response lost")
	first := httptest.NewRecorder()
	h.ServeHTTP(first, httptest.NewRequest("GET", "https://management.example/github/manifest/callback?state="+state+"&code=original", nil))
	for _, status := range []int{404, 422} {
		g.err = &Error{Reason: "github_rejected", Operation: "convert_manifest", HTTPStatus: status, Message: "GitHub rejected the code"}
		retry := httptest.NewRecorder()
		h.ServeHTTP(retry, httptest.NewRequest("GET", "https://management.example/github/manifest/callback?state="+state+"&code=original", nil))
		if retry.Code != 502 || !strings.Contains(retry.Body.String(), "Inspect the existing GitHub App and saved setup in AWS") {
			t.Fatalf("permanent rejection omitted actionable recovery: %d %s", retry.Code, retry.Body.String())
		}
		if p.values[path(state, "conversion")] == "" {
			t.Fatal("rejection erased an uncertain conversion")
		}
		other := httptest.NewRecorder()
		before := g.calls
		h.ServeHTTP(other, httptest.NewRequest("GET", "https://management.example/github/manifest/callback?state="+state+"&code=another-app", nil))
		if other.Code != 409 || g.calls != before {
			t.Fatal("rejection permitted a second App conversion")
		}
	}
}

func TestBrowserSavedAppReportsStoppedOrUnavailableWorkWithoutLosingCredentials(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		ready       bool
		err         error
		status      int
		waiting     bool
	}{
		{name: "running", state: "RUNNING", status: 200, waiting: true},
		{name: "failed", state: "FAILED", status: 303},
		{name: "stopped after credentials verified", state: "FAILED", ready: true, status: 303},
		{name: "ended without readiness", state: "SUCCEEDED", status: 303},
		{name: "unconfirmed", status: 303},
		// A transient read keeps the bridge's onboarding page; its script
		// keeps the current view and retries.
		{name: "AWS unavailable", err: errors.New("throttled"), status: 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, p, convert, state, _ := fixture(t)
			raw, _ := json.Marshal(convert.result)
			p.values[path(state, "result")] = string(raw)
			if tc.ready {
				p.values[path(state, "ready")] = "mar-test"
			}
			h.Status = func(context.Context) (BuildStatus, error) { return BuildStatus{State: tc.state}, tc.err }
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("GET", "https://management.example/github/setup?state="+state+"&flow=browser", nil))
			body := w.Body.String()
			if w.Code != tc.status || strings.Contains(body, `data-poll="true"`) != tc.waiting {
				t.Fatalf("status=%d, waiting=%t; expected %d/%t", w.Code, strings.Contains(body, `data-poll="true"`), tc.status, tc.waiting)
			}
			if strings.Contains(body, "Create GitHub App") || strings.Contains(body, "settings/apps/new") || convert.calls != 0 || p.values[path(state, "result")] != string(raw) {
				t.Fatal("A saved App was recreated or its credentials replaced")
			}
			// The installation status, not this bridge, reports stopped work
			// and offers Resume; it never continues to GitHub.
			if tc.status == 303 && w.Header().Get("Location") != "/setup" {
				t.Fatalf("Stopped or unconfirmed work went to %q instead of the installation status", w.Header().Get("Location"))
			}
			if tc.status == 503 && (!strings.Contains(body, `data-onboarding="true"`) || strings.Contains(body, `class="spinner"`)) {
				t.Fatal("Transient failure did not render the onboarding page")
			}
		})
	}
}

func TestGitHubReturnKeepsPrivateInstallationContext(t *testing.T) {
	h, p, _, state, _ := fixture(t)
	token := strings.Repeat("s", 43)
	for key, value := range map[string]any{"identity": BrowserIdentity{Account: "123456789012", Region: "us-east-1", Admin: managementconfig.User{ID: 77, Login: "approved-admin", Type: "User"}}, "attempt": BrowserAttempt{Digest: SetupDigest(token), Expires: h.now().Add(time.Hour).Unix()}} {
		if err := WriteSetup(context.Background(), p, key, value, false); err != nil {
			t.Fatal(err)
		}
	}
	p.values[path(state, "complete")] = "mar-test"
	for _, ready := range []bool{false, true} {
		if ready {
			p.values[path(state, "ready")] = "mar-test"
		}
		for _, tc := range []struct {
			name, cookie string
			authorized   bool
		}{{"authorized", token, true}, {"anonymous", "", false}, {"wrong", strings.Repeat("x", 43), false}, {"expired", token, false}} {
			t.Run(fmt.Sprintf("%v/%s", ready, tc.name), func(t *testing.T) {
				if tc.name == "expired" {
					raw, _ := json.Marshal(BrowserAttempt{Digest: SetupDigest(token), Expires: h.now().Add(-time.Minute).Unix()})
					p.values[SetupPrefix+"attempt"] = string(raw)
					defer func() {
						raw, _ := json.Marshal(BrowserAttempt{Digest: SetupDigest(token), Expires: h.now().Add(time.Hour).Unix()})
						p.values[SetupPrefix+"attempt"] = string(raw)
					}()
				}
				request := httptest.NewRequest("GET", "https://management.example/github/setup?state="+state+"&flow=browser", nil)
				request.Header.Set("X-MAR-Status", "1")
				if tc.cookie != "" {
					request.AddCookie(&http.Cookie{Name: setupCookie, Value: tc.cookie})
				}
				response := httptest.NewRecorder()
				h.ServeHTTP(response, request)
				if response.Code != 200 {
					t.Fatalf("return page status %d", response.Code)
				}
				for _, value := range []string{"123456789012", "us-east-1", "@approved-admin"} {
					if strings.Contains(response.Body.String(), value) != tc.authorized {
						t.Fatalf("private return context authorized=%v", tc.authorized)
					}
				}
			})
		}
	}
}

func TestCallbackRejectsRequestsWithoutNumericIdentity(t *testing.T) {
	for _, field := range []string{"owner", "administrator"} {
		t.Run(field, func(t *testing.T) {
			h, p, convert, state, req := fixture(t)
			if field == "owner" {
				req.OwnerID = 0
			} else {
				req.AdminID = 0
			}
			raw, _ := json.Marshal(req)
			p.values[path(state, "request")] = string(raw)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("GET", "https://management.example/github/manifest/callback?state="+state+"&code=one-time", nil))
			if w.Code != http.StatusGone || convert.calls != 0 {
				t.Fatalf("invalid identity reached conversion: status=%d calls=%d", w.Code, convert.calls)
			}
			if p.values[path(state, "result")] != "" || p.values[path(state, "conversion")] != "" {
				t.Fatal("invalid request claimed or stored credentials")
			}
		})
	}
}
