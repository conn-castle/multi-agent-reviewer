package githubonboarding

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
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
	req := Request{State: state, Owner: "conn-castle", OwnerType: "Organization", Admin: "nicholasjconn", AppName: "MAR conn-castle abc123", ManagementURL: "https://management.example", WebhookURL: "https://webhook.example/", ExpiresAt: now.Add(time.Hour)}
	raw, _ := json.Marshal(req)
	params := &memoryParameters{values: map[string]string{path(state, "request"): string(raw)}}
	convert := &fakeConverter{result: Result{ID: 123, Slug: "mar-test", ClientID: "Iv1.test", ClientSecret: "secret", WebhookSecret: "hook", PEM: "-----BEGIN RSA PRIVATE KEY-----\nkey\n-----END RSA PRIVATE KEY-----", Owner: Owner{Login: "conn-castle", ID: 9, Type: "Organization"}, Permissions: permissions(), Events: []string{"pull_request"}}}
	return Handler{Parameters: params, GitHub: convert, Now: func() time.Time { return now }}, params, convert, state, req
}

func TestSetupRendersExactNoScriptManifest(t *testing.T) {
	h, _, _, state, req := fixture(t)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/setup?state="+state, nil))
	body := w.Body.String()
	if w.Code != 200 || strings.Contains(body, "<script") || !strings.Contains(body, "https://github.com/organizations/conn-castle/settings/apps/new") {
		t.Fatalf("unexpected setup: %d %s", w.Code, body)
	}
	for _, want := range []string{"github/manifest/callback", "github/install/callback", "auth/callback", "pull_request", "check_run", "checks", "webhook.example"} {
		if !strings.Contains(body, want) {
			t.Errorf("manifest missing %q", want)
		}
	}
	if !strings.Contains(body, "settings/apps/new?state="+state) {
		t.Fatal("CSRF state missing from GitHub action URL")
	}
	manifest, _ := json.Marshal(req.manifest())
	if strings.Contains(string(manifest), "client_secret") || strings.Contains(string(manifest), "pem") {
		t.Fatal("credential field in manifest")
	}
}

func TestManifestRequestsOnlyCurrentProductPermissions(t *testing.T) {
	_, _, _, _, req := fixture(t)
	p := req.manifest()["default_permissions"].(map[string]string)
	if len(p) != 3 || p["contents"] != "read" || p["pull_requests"] != "write" || p["checks"] != "write" {
		t.Fatalf("unexpected App permission request: %v", p)
	}
}

func TestPersonalManifestUsesDocumentedStateAction(t *testing.T) {
	h, p, _, state, req := fixture(t)
	req.Owner, req.OwnerType = "nicholasjconn", "User"
	raw, _ := json.Marshal(req)
	p.values[path(state, "request")] = string(raw)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/setup?state="+state, nil))
	if !strings.Contains(w.Body.String(), "https://github.com/settings/apps/new?state="+state) {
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
	if strings.Contains(w.Body.String(), "installations/new") || w.Header().Get("Refresh") != "3" {
		t.Fatal("installation exposed before credentials ready")
	}
	p.values[path(state, "ready")] = "mar-test"
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/setup?state="+state, nil))
	if !strings.Contains(w.Body.String(), "https://github.com/apps/mar-test/installations/new") {
		t.Fatal("missing install link after ready")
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
	if w.Header().Get("Refresh") != "3" || !strings.Contains(body, "Securing App credentials") {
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

func TestValidateResultAcceptsCheckRunSubscription(t *testing.T) {
	_, _, g, _, req := fixture(t)
	for _, events := range [][]string{{"pull_request"}, {"pull_request", "check_run"}, {"check_run", "pull_request"}} {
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

func TestExactResultAllowsOnlyImplicitMetadata(t *testing.T) {
	_, _, g, _, req := fixture(t)
	g.result.Permissions["metadata"] = "read"
	if err := validateResult(req, g.result); err != nil {
		t.Fatalf("implicit metadata rejected: %v", err)
	}
	g.result.Owner.Login = "other"
	if validateResult(req, g.result) == nil {
		t.Fatal("wrong owner accepted")
	}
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
	slog.SetDefault(logctx.NewJSONLogger(&logs))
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
	if record["level"] != "ERROR" || record["reason"] != "conversion_failed" || record["cause_reason"] != "github_rejected" || record["github_operation"] != "convert_manifest" || record["http_status"] != float64(422) || record["github_request_id"] != "ABCD:1234" || record["response_status"] != float64(502) || record["route"] != "/github/manifest/callback" || record["state_digest"] != stateDigest(state) {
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
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "installer confirmation delayed") || p.values[path(state, "result")] == "" {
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
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Securing App credentials") {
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
	if w.Code != http.StatusGone {
		t.Fatalf("expired request accepted by unauthenticated route: %d", w.Code)
	}
	record := onlyRecord(t, logs, "github_onboarding_failed", state)
	if record["level"] != "WARN" || record["reason"] != "request_expired" {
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
	if record["level"] != "WARN" || record["reason"] != "state_invalid" || record["state_digest"] != nil {
		t.Fatalf("invalid state record: %v", record)
	}
}

type failingWriter struct{ header http.Header }

func (f *failingWriter) Header() http.Header       { return f.header }
func (f *failingWriter) WriteHeader(int)           {}
func (f *failingWriter) Write([]byte) (int, error) { return 0, errors.New("client disconnected") }

func TestRenderFailureIsLogged(t *testing.T) {
	h, _, _, state, _ := fixture(t)
	logs := captureLogs(t)
	h.ServeHTTP(&failingWriter{header: http.Header{}}, httptest.NewRequest(http.MethodGet, "https://management.example/github/install/callback?state="+state, nil))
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

func TestSetupSendsFailedAttemptToInstallerRecovery(t *testing.T) {
	for _, marker := range []string{"app-settings-mismatch", "result-invalid"} {
		h, p, _, state, _ := fixture(t)
		p.values[path(state, "complete")] = "mar-test"
		p.values[path(state, "failed")] = marker
		logs := captureLogs(t)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://management.example/github/setup?state="+state, nil))
		if w.Code != http.StatusConflict || strings.Contains(w.Body.String(), "installations/new") || !strings.Contains(w.Body.String(), "Rerun the installer command; it names the exact recovery step") {
			t.Fatalf("%s: failed attempt page: %d %s", marker, w.Code, w.Body.String())
		}
		record := onlyRecord(t, logs, "github_onboarding_failed", state)
		if record["reason"] != "attempt_failed" || record["level"] != "WARN" {
			t.Fatalf("%s: record %v", marker, record)
		}
	}
}

func TestCallbackKeepsOneManifestCodeAcrossUncertainConversion(t *testing.T) {
	h, p, g, state, _ := fixture(t)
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
	setup := httptest.NewRecorder()
	h.ServeHTTP(setup, httptest.NewRequest("GET", "https://management.example/github/setup?state="+state, nil))
	if setup.Code != 409 || strings.Contains(setup.Body.String(), `name="manifest"`) || !strings.Contains(setup.Body.String(), "original GitHub callback") {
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
