package management

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	sfntypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/authhandoff"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

const (
	testRequestID       = "fnurl-request-1"
	testLambdaRequestID = "lambda-request-1"
)

type logRecords struct {
	t   *testing.T
	buf *bytes.Buffer
}

// captureLogs installs the production JSON handler (as cmd/management does)
// into a buffer for the rest of the test.
func captureLogs(t *testing.T) *logRecords {
	t.Helper()
	buf := &bytes.Buffer{}
	previous := slog.Default()
	t.Setenv("MAR_LOG_LEVEL", "DEBUG")
	logctx.Start(buf, "management")
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logRecords{t: t, buf: buf}
}

func (l *logRecords) all() []map[string]any {
	l.t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(l.buf.String()), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			l.t.Fatalf("log line is not JSON: %q", line)
		}
		out = append(out, record)
	}
	return out
}

// find returns the single record with msg and reason ("" matches any).
func (l *logRecords) find(msg, reason string) map[string]any {
	l.t.Helper()
	var found []map[string]any
	for _, r := range l.all() {
		if r["msg"] == msg && (reason == "" || r["reason"] == reason) {
			found = append(found, r)
		}
	}
	if len(found) != 1 {
		l.t.Fatalf("want one %s/%s record, found %d in:\n%s", msg, reason, len(found), l.buf.String())
	}
	return found[0]
}

func (l *logRecords) none(msg string) {
	l.t.Helper()
	for _, r := range l.all() {
		if r["msg"] == msg {
			l.t.Fatalf("unexpected %s record: %v", msg, r)
		}
	}
}

func (l *logRecords) excludes(values ...string) {
	l.t.Helper()
	for _, v := range values {
		if v != "" && strings.Contains(l.buf.String(), v) {
			l.t.Fatalf("logs contain %q:\n%s", v, l.buf.String())
		}
	}
}

func assertFields(t *testing.T, record map[string]any, want map[string]any) {
	t.Helper()
	for k, v := range want {
		if n, ok := v.(int); ok {
			v = float64(n)
		}
		if record[k] != v {
			t.Fatalf("%s=%v, want %v in %v", k, record[k], v, record)
		}
	}
}

// invoke sends a request through the production Function URL adapter with
// Lambda and Function URL request identities.
func (f *fixture) invoke(t *testing.T, method, target string, form url.Values, cookies ...*http.Cookie) events.LambdaFunctionURLResponse {
	t.Helper()
	path, query, _ := strings.Cut(target, "?")
	e := events.LambdaFunctionURLRequest{RawPath: path, RawQueryString: query, Headers: map[string]string{}}
	e.RequestContext.RequestID = testRequestID
	e.RequestContext.HTTP.Method = method
	e.RequestContext.HTTP.SourceIP = "203.0.113.50"
	if method == "POST" {
		e.Headers["origin"] = f.config.Origin
		e.Headers["content-type"] = "application/x-www-form-urlencoded"
		e.Body = form.Encode()
	}
	for _, c := range cookies {
		e.Cookies = append(e.Cookies, c.Name+"="+c.Value)
	}
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: testLambdaRequestID})
	raw, err := logctxtest.Invoke(t, ctx, logctx.Lambda(FunctionURL(f.h)), e)
	var out events.LambdaFunctionURLResponse
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (f *fixture) recordCount(prefix string) int {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	n := 0
	for k := range f.store.records {
		if strings.HasPrefix(k, prefix) {
			n++
		}
	}
	return n
}

func correlated() map[string]any {
	return map[string]any{"http_request_id": testRequestID, "lambda_request_id": testLambdaRequestID}
}

func TestStoreFailureLogsReasonServiceCodeAndCorrelation(t *testing.T) {
	logs := captureLogs(t)
	f := newFixture(t)
	f.h.Store = DynamoStore{API: &fakeDynamo{t: t, fail: &smithy.GenericAPIError{Code: "ProvisionedThroughputExceededException", Message: "raw-sdk-message"}}, Table: "auth"}
	session := &http.Cookie{Name: sessionCookie, Value: strings.Repeat("s", 43)}
	if out := f.invoke(t, "GET", "/", nil, session); out.StatusCode != 503 {
		t.Fatalf("status=%d", out.StatusCode)
	}
	r := logs.find("management_operation_failed", "session_read")
	assertFields(t, r, correlated())
	assertFields(t, r, map[string]any{"level": "ERROR", "detail": "auth record read failed", "error_code": "ProvisionedThroughputExceededException", "response_status": 503})
	logs.excludes("raw-sdk-message", session.Value)
}

func TestSecurityRejectionsAreLoggedWithoutSubmittedValues(t *testing.T) {
	logs := captureLogs(t)
	f := newFixture(t)
	owner := f.login(t)
	if out := f.invoke(t, "POST", "/access/remove", url.Values{"id": {"20"}, "csrf": {"forged-csrf-value"}}, owner); out.StatusCode != 403 {
		t.Fatalf("csrf status=%d", out.StatusCode)
	}
	r := logs.find("management_request_rejected", "csrf_mismatch")
	assertFields(t, r, correlated())
	assertFields(t, r, map[string]any{"level": "INFO", "actor_id": 10, "response_status": 403})

	for range 5 {
		if start := f.invoke(t, "POST", "/auth/login", nil); start.StatusCode != 303 {
			t.Fatalf("login status=%d", start.StatusCode)
		}
	}
	if limited := f.invoke(t, "POST", "/auth/login", nil); limited.StatusCode != 429 {
		t.Fatalf("rate status=%d", limited.StatusCode)
	}
	assertFields(t, logs.find("management_request_rejected", "login_rate_limited"), map[string]any{"level": "WARN", "response_status": 429})

	e := events.LambdaFunctionURLRequest{RawPath: "/auth/login", Headers: map[string]string{"origin": "https://attacker.example", "content-type": "application/x-www-form-urlencoded"}}
	e.RequestContext.HTTP.Method = "POST"
	e.RequestContext.RequestID = testRequestID
	if out, _ := FunctionURL(f.h)(context.Background(), e); out.StatusCode != 403 {
		t.Fatalf("origin status=%d", out.StatusCode)
	}
	assertFields(t, logs.find("management_request_rejected", "origin_mismatch"), map[string]any{"level": "WARN", "http_request_id": testRequestID})
	logs.excludes("forged-csrf-value", owner.Value, "attacker.example")
}

func TestFunctionURLLogsActionsAndLeavesReadsQuiet(t *testing.T) {
	logs := captureLogs(t)
	handler := FunctionURL(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for _, path := range []string{"/api/status", "/setup", "/settings/models", "/connections/codex"} {
		event := events.LambdaFunctionURLRequest{RawPath: path}
		event.RequestContext.HTTP.Method = "GET"
		if out, err := handler(t.Context(), event); err != nil || out.StatusCode != 200 {
			t.Fatalf("read %s: status=%d err=%v", path, out.StatusCode, err)
		}
	}
	logs.none("work_phase")
	event := events.LambdaFunctionURLRequest{RawPath: "/setup/owner"}
	event.RequestContext.RequestID = testRequestID
	event.RequestContext.HTTP.Method = "POST"
	if out, err := handler(t.Context(), event); err != nil || out.StatusCode != 200 {
		t.Fatalf("action: status=%d err=%v", out.StatusCode, err)
	}
	assertFields(t, logs.find("work_phase", ""), map[string]any{"operation": "invocation_start", "route": "setup", "http_request_id": testRequestID})
}

func TestFunctionURLRejectionIsLogged(t *testing.T) {
	logs := captureLogs(t)
	f := newFixture(t)
	e := events.LambdaFunctionURLRequest{RawPath: "/settings", Body: "%%%", IsBase64Encoded: true}
	e.RequestContext.RequestID = testRequestID
	e.RequestContext.HTTP.Method = "POST"
	if out, _ := FunctionURL(f.h)(context.Background(), e); out.StatusCode != 400 {
		t.Fatalf("status=%d", out.StatusCode)
	}
	assertFields(t, logs.find("management_request_rejected", "request_body_invalid"), map[string]any{"level": "DEBUG", "http_request_id": testRequestID})
}

func TestRejectedOAuthCodeIsClientErrorAndCreatesNoSession(t *testing.T) {
	logs := captureLogs(t)
	f := newFixture(t)
	f.github = map[string]http.HandlerFunc{"/login/oauth/access_token": func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"error":"bad_verification_code","error_description":"raw github description"}`)
	}}
	state, flow := f.start(t)
	out := f.invoke(t, "GET", "/auth/callback?code=secret-code-value&state="+state, nil, flow)
	if out.StatusCode != 400 || !strings.Contains(out.Body, "GitHub authorization failed") {
		t.Fatalf("callback: %d %s", out.StatusCode, out.Body)
	}
	if f.exchanges.Load() != 1 || f.recordCount("session:") != 0 {
		t.Fatal("rejected code exchanged twice or created a session")
	}
	r := logs.find("management_request_rejected", "oauth_exchange_rejected")
	assertFields(t, r, correlated())
	assertFields(t, r, map[string]any{"level": "INFO", "operation": "sign_in", "github_error": "bad_verification_code", "response_status": 400})
	logs.excludes(state, flow.Value, "secret-code-value", "raw github description", f.config.ClientSecret)
}

func TestGitHubOutageDuringSignInIsUpstreamErrorAndCreatesNoSession(t *testing.T) {
	logs := captureLogs(t)
	f := newFixture(t)
	f.github = map[string]http.HandlerFunc{"/user": func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-GitHub-Request-Id", "ABCD:1234")
		w.WriteHeader(500)
		fmt.Fprint(w, "raw upstream body")
	}}
	state, flow := f.start(t)
	if out := f.invoke(t, "GET", "/auth/callback?code=valid&state="+state, nil, flow); out.StatusCode != 502 {
		t.Fatalf("callback status=%d", out.StatusCode)
	}
	if f.recordCount("session:") != 0 {
		t.Fatal("GitHub outage created a session")
	}
	r := logs.find("management_operation_failed", "github_unavailable")
	assertFields(t, r, correlated())
	assertFields(t, r, map[string]any{"level": "ERROR", "operation": "sign_in", "github_status": 500, "github_request_id": "ABCD:1234", "response_status": 502})
	logs.excludes("raw upstream body")
}

func TestAccessLookupFailuresUseStatusClassAndGrantNothing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		respond http.HandlerFunc
		status  int
		level   string
		reason  string
	}{
		{"server error", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }, 502, "ERROR", "github_unavailable"},
		{"too many requests", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(429) }, 502, "ERROR", "github_rate_limited"},
		{"primary rate limit", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.WriteHeader(403)
		}, 502, "ERROR", "github_rate_limited"},
		{"secondary rate limit", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(403) }, 502, "ERROR", "github_forbidden"},
		{"invalid response", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "not-json") }, 502, "ERROR", "github_invalid_response"},
		{"unknown user", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) }, 400, "INFO", "github_rejected"},
		{"not a user", func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(User{ID: 20, Login: "alice", Type: "Organization"})
		}, 400, "INFO", "account_not_user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			owner := f.login(t)
			token := csrf(t, f.request("GET", "/", nil, owner))
			logs := captureLogs(t)
			f.github = map[string]http.HandlerFunc{"/users/alice": tc.respond}
			for _, path := range []string{"/access/preview", "/access/add"} {
				w := f.request("POST", path, url.Values{"csrf": {token}, "username": {"alice"}, "id": {"20"}}, owner)
				if w.Code != tc.status {
					t.Fatalf("%s status=%d, want %d", path, w.Code, tc.status)
				}
			}
			if f.recordCount("grants:") != 0 {
				t.Fatal("failed lookup granted access")
			}
			var matched int
			for _, r := range logs.all() {
				if r["reason"] == tc.reason && r["operation"] == "access_lookup" {
					assertFields(t, r, map[string]any{"level": tc.level, "actor_id": 10, "response_status": tc.status})
					matched++
				}
			}
			if matched != 2 {
				t.Fatalf("want 2 %s records:\n%s", tc.reason, logs.buf.String())
			}
		})
	}
}

type configParameters struct {
	values map[string]string
	err    error
}

func (p configParameters) GetParameter(context.Context, *ssm.GetParameterInput, ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	return nil, errors.New("unused")
}
func (p configParameters) GetParameters(_ context.Context, in *ssm.GetParametersInput, _ ...func(*ssm.Options)) (*ssm.GetParametersOutput, error) {
	if p.err != nil {
		return nil, p.err
	}
	out := &ssm.GetParametersOutput{}
	for _, name := range in.Names {
		if v, ok := p.values[name]; ok {
			out.Parameters = append(out.Parameters, ssmtypes.Parameter{Name: aws.String(name), Value: aws.String(v)})
		}
	}
	return out, nil
}
func (p configParameters) PutParameter(context.Context, *ssm.PutParameterInput, ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	return nil, errors.New("unused")
}

func TestConfigFailuresAreDistinguishable(t *testing.T) {
	valid := `{"client_id":"client","client_secret":"config-secret-value","owner":{"id":10,"login":"owner","type":"User"},"generation":"` + strings.Repeat("g", 43) + `"}`
	outputs := `{"url":"https://workspace.example/"}`
	for _, tc := range []struct {
		name   string
		params configParameters
		reason string
		code   string
	}{
		{"read denied", configParameters{err: &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "raw-ssm-message"}}, "config_read_failed", "AccessDeniedException"},
		{"malformed", configParameters{values: map[string]string{ConfigParameter: "{config-secret-value", OutputsParameter: outputs}}, "config_malformed", ""},
		{"outputs missing", configParameters{values: map[string]string{ConfigParameter: valid}}, "outputs_missing", ""},
		{"outputs malformed", configParameters{values: map[string]string{ConfigParameter: valid, OutputsParameter: "not-json"}}, "outputs_malformed", ""},
		{"invalid", configParameters{values: map[string]string{ConfigParameter: strings.Replace(valid, `"type":"User"`, `"type":"Bot"`, 1), OutputsParameter: outputs}}, "config_invalid", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			f := newFixture(t)
			f.h.Config = func(ctx context.Context) (Config, error) { return LoadConfig(ctx, tc.params) }
			if out := f.invoke(t, "GET", "/", nil); out.StatusCode != 503 {
				t.Fatalf("status=%d", out.StatusCode)
			}
			r := logs.find("management_operation_failed", tc.reason)
			assertFields(t, r, correlated())
			if tc.code != "" {
				assertFields(t, r, map[string]any{"error_code": tc.code})
			}
			logs.excludes("raw-ssm-message", "config-secret-value")
		})
	}
}

func TestAccessRemovalAuditsOnlyActualRevocations(t *testing.T) {
	logs := captureLogs(t)
	f := newFixture(t)
	owner := f.login(t)
	token := csrf(t, f.request("GET", "/", nil, owner))
	remove := url.Values{"csrf": {token}, "id": {"20"}}
	if w := f.invoke(t, "POST", "/access/remove", remove, owner); w.StatusCode != 303 || w.Headers["Location"] != "/" {
		t.Fatalf("no-op remove: status=%d location=%q", w.StatusCode, w.Headers["Location"])
	}
	noop := logs.find("management_access_remove_noop", "grant_absent")
	assertFields(t, noop, correlated())
	assertFields(t, noop, map[string]any{"level": "INFO", "actor_id": 10, "subject_id": 20})
	logs.none("management_http_response")
	logs.none("management_access_removed")
	if grants := f.recordCount(grantsKey(f.config) + "/"); grants != 0 {
		t.Fatalf("no-op remove left %d grants", grants)
	}
	if w := f.request("POST", "/access/add", url.Values{"csrf": {token}, "username": {"alice"}, "id": {"20"}}, owner); w.Code != 303 {
		t.Fatal("grant failed")
	}
	if w := f.request("POST", "/access/remove", remove, owner); w.Code != 303 {
		t.Fatal("remove failed")
	}
	assertFields(t, logs.find("management_access_removed", ""), map[string]any{"level": "INFO", "actor_id": 10, "subject_id": 20})
	if grants := f.recordCount(grantsKey(f.config) + "/"); grants != 0 {
		t.Fatalf("revocation left %d grants", grants)
	}
}

func TestConnectionOutcomesAreClassifiedAndCorrelated(t *testing.T) {
	logs := captureLogs(t)
	f, cloud := connectionFixture(t)
	cookie := f.login(t)
	token := csrf(t, f.request("GET", "/connections/codex", nil, cookie))
	if out := f.invoke(t, "POST", "/connections/codex", url.Values{"csrf": {token}}, cookie); out.StatusCode != 303 {
		t.Fatalf("start status=%d", out.StatusCode)
	}
	a := currentAttempt(t, f)
	started := logs.find("connection_started", "")
	assertFields(t, started, correlated())
	assertFields(t, started, map[string]any{"level": "INFO", "provider": "codex", "attempt_id": a.ID, "resumed": false, "actor_id": 10})

	stale := url.Values{"csrf": {token}, "action": {"respond"}, "attempt": {"stale<script>"}, "response": {"pasted-code-value"}}
	if out := f.invoke(t, "POST", "/connections/codex", stale, cookie); out.StatusCode != 409 {
		t.Fatalf("stale status=%d", out.StatusCode)
	}
	r := logs.find("management_request_rejected", "connection_attempt_stale")
	assertFields(t, r, map[string]any{"level": "INFO", "provider": "codex", "action": "respond", "response_status": 409, "detail": "approval attempt expired"})
	if _, ok := r["attempt_id"]; ok {
		t.Fatal("unvalidated submitted attempt logged")
	}

	pasted := url.Values{"csrf": {token}, "action": {"respond"}, "attempt": {a.ID}, "response": {"pasted-code-value"}}
	if out := f.invoke(t, "POST", "/connections/codex", pasted, cookie); out.StatusCode != 400 {
		t.Fatalf("device response status=%d", out.StatusCode)
	}
	assertFields(t, logs.find("management_request_rejected", "connection_response_invalid"), map[string]any{"level": "INFO", "attempt_id": a.ID, "action": "respond"})

	cloud.states[a.arn()] = sfntypes.ExecutionStatusFailed
	cloud.failStart = true
	if out := f.invoke(t, "POST", "/connections/codex", url.Values{"csrf": {token}, "attempt": {a.ID}}, cookie); out.StatusCode != 503 {
		t.Fatalf("failed start status=%d", out.StatusCode)
	}
	next := currentAttempt(t, f)
	r = logs.find("management_operation_failed", "connection_start_unconfirmed")
	assertFields(t, r, correlated())
	assertFields(t, r, map[string]any{"level": "ERROR", "provider": "codex", "action": "start", "attempt_id": next.ID, "detail": "Codex start was not confirmed. Return to the connection page and retry the same attempt"})

	cloud.failStatus = true
	if out := f.invoke(t, "GET", "/connections/codex", nil, cookie); out.StatusCode != 503 {
		t.Fatalf("status read=%d", out.StatusCode)
	}
	assertFields(t, logs.find("management_operation_failed", "connection_describe_failed"), map[string]any{"level": "ERROR", "provider": "codex", "action": "status", "attempt_id": next.ID})
	logs.excludes("pasted-code-value", "stale<script>", "start response lost", "AWS unavailable")
}

func TestMuseApprovalStatusIsVisibleAndLoggedWithoutSecrets(t *testing.T) {
	logs := captureLogs(t)
	f, cloud := connectionFixture(t)
	f.h.Connections.Machines = map[string]string{"muse": "arn:aws:states:us-east-1:123456789012:stateMachine:MuseConnection"}
	cookie := f.login(t)
	const path = "/connections/muse"
	token := csrf(t, f.request("GET", path, nil, cookie))
	if out := f.invoke(t, "POST", path, url.Values{"csrf": {token}}, cookie); out.StatusCode != 303 {
		t.Fatalf("start status=%d", out.StatusCode)
	}
	c := f.h.Connections.forProvider("muse")
	r, err := c.current(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	a := r.Connection
	logs.buf.Reset()
	if out := f.invoke(t, "GET", path, nil, cookie); out.StatusCode != 200 || !strings.Contains(out.Body, "Starting Muse") {
		t.Fatal("login startup was not shown")
	}
	assertFields(t, logs.find("connection_status_rendered", ""), map[string]any{"provider": "muse", "attempt_id": a.ID, "approval_available": false, "polling": true})
	handoff, err := c.handoff(*a)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint := authhandoff.Checkpoint{Type: "device_code", URL: "https://auth.meta.com/oauth/device/?code=TEST12345", Code: "TEST12345", ResponseShape: "browser-device-approval"}
	if err := handoff.Publish(context.Background(), checkpoint); err != nil {
		t.Fatal(err)
	}
	logs.buf.Reset()
	for range 2 {
		out := f.invoke(t, "GET", path, nil, cookie)
		if out.StatusCode != 200 || !strings.Contains(out.Body, "Open Muse approval page") || !strings.Contains(out.Body, checkpoint.URL) || !strings.Contains(out.Body, checkpoint.Code) {
			t.Fatal("published Muse approval was not shown on refresh")
		}
		entry := logs.find("connection_status_rendered", "")
		assertFields(t, entry, correlated())
		assertFields(t, entry, map[string]any{"level": "DEBUG", "provider": "muse", "attempt_id": a.ID, "state": "Approve in your browser", "approval_available": true, "connected": false, "polling": true})
		logs.excludes(checkpoint.URL, checkpoint.Code, a.HandoffID)
		logs.buf.Reset()
	}
	cloud.states[a.arn()] = sfntypes.ExecutionStatusFailed
	if out := f.invoke(t, "GET", path, nil, cookie); out.StatusCode != 200 || !strings.Contains(out.Body, "Connection task failed") || strings.Contains(out.Body, checkpoint.Code) {
		t.Fatal("terminal failure retained a stale approval")
	}
	assertFields(t, logs.find("connection_status_rendered", ""), map[string]any{"approval_available": false, "polling": false, "state": "Connection task failed"})
}

func TestSubmittedAuthorizationResponseIsLoggedWithoutTheCode(t *testing.T) {
	logs := captureLogs(t)
	f, cloud := connectionFixture(t)
	f.h.Connections.Machines = map[string]string{"claude": "arn:aws:states:us-east-1:123456789012:stateMachine:claude"}
	cookie := f.login(t)
	token := csrf(t, f.request("GET", "/connections/claude", nil, cookie))
	if w := f.request("POST", "/connections/claude", url.Values{"csrf": {token}}, cookie); w.Code != 303 {
		t.Fatal("start failed")
	}
	req, err := cloudstage.DecodeAuth([]byte(*cloud.starts[0].Input))
	if err != nil {
		t.Fatal(err)
	}
	checkpoint := authhandoff.Checkpoint{ResponseShape: "authorization-code", URL: "https://claude.com/cai/oauth/authorize?code=true&response_type=code&state=synthetic&code_challenge=synthetic"}
	raw, _ := json.Marshal(authhandoff.Envelope{Kind: "checkpoint", Provider: "claude", AttemptID: req.AttemptID, HandoffID: req.HandoffID, Checkpoint: &checkpoint})
	cloud.values[req.CheckpointParameter] = string(raw)
	form := url.Values{"csrf": {token}, "action": {"respond"}, "attempt": {req.AttemptID}, "response": {"synthetic-authorization-code"}}
	if out := f.invoke(t, "POST", "/connections/claude", form, cookie); out.StatusCode != 303 {
		t.Fatalf("respond status=%d", out.StatusCode)
	}
	submitted := logs.find("connection_response_submitted", "")
	assertFields(t, submitted, correlated())
	assertFields(t, submitted, map[string]any{"level": "INFO", "provider": "claude", "attempt_id": req.AttemptID, "actor_id": 10})
	// The auth handoff logs with the request context, so its record carries
	// management's request correlation without an authhandoff change.
	var stored []map[string]any
	for _, r := range logs.all() {
		if r["msg"] == "provider_auth_progress" && r["event"] == "response_stored" {
			stored = append(stored, r)
		}
	}
	if len(stored) != 1 {
		t.Fatalf("want one response_stored progress record:\n%s", logs.buf.String())
	}
	assertFields(t, stored[0], correlated())
	assertFields(t, stored[0], map[string]any{"actor_id": 10, "attempt_id": req.AttemptID})
	// A repeated submit (double click) returns to the existing attempt without a write.
	writes := cloud.writes
	if out := f.invoke(t, "POST", "/connections/claude", form, cookie); out.StatusCode != 303 || out.Headers["Location"] != "/connections/claude" {
		t.Fatalf("repeated respond: status=%d headers=%v", out.StatusCode, out.Headers)
	}
	current, err := f.h.Connections.forProvider("claude").current(context.Background())
	if err != nil || current.Connection == nil || current.Connection.ID != req.AttemptID || !current.Connection.Submitted || cloud.writes != writes {
		t.Fatalf("repeated submit changed the attempt or handoff: %v, %v, writes %d -> %d", current.Connection, err, writes, cloud.writes)
	}
	logs.find("connection_response_submitted", "")
	logs.none("connection_respond_noop")
	logs.none("management_operation_failed")
	logs.excludes("synthetic-authorization-code")
}

// raceStore simulates a conditional conflict on each connection record create.
type raceStore struct{ *memoryStore }

func (s raceStore) Create(ctx context.Context, pk, sk string, r Record) error {
	if strings.HasPrefix(pk, "connection:") {
		return ErrExists
	}
	return s.memoryStore.Create(ctx, pk, sk, r)
}

type submitRaceStore struct{ *memoryStore }

func (s submitRaceStore) Replace(context.Context, string, string, Record, Record) error {
	return ErrExists
}

func TestLoginWriteContentionIsRateLimited(t *testing.T) {
	logs := captureLogs(t)
	f := newFixture(t)
	f.h.Store = submitRaceStore{f.store}
	if start := f.request("POST", "/auth/login", nil); start.Code != 303 {
		t.Fatalf("login status=%d", start.Code)
	}
	limited := f.request("POST", "/auth/login", nil)
	if limited.Code != 429 || limited.Header().Get("Retry-After") != "1" || !strings.Contains(limited.Body.String(), "Try again in 1 second") {
		t.Fatalf("unexpected retry response: %d %v %s", limited.Code, limited.Header(), limited.Body.String())
	}
	logs.find("management_request_rejected", "login_rate_limited")
	logs.none("management_operation_failed")
}

func TestSubmittedResponseRaceRetainsHandoffAndRedirect(t *testing.T) {
	f, cloud := connectionFixture(t)
	f.h.Connections.Machines = map[string]string{"claude": "arn:aws:states:us-east-1:123456789012:stateMachine:claude"}
	cookie := f.login(t)
	token := csrf(t, f.request("GET", "/connections/claude", nil, cookie))
	if out := f.request("POST", "/connections/claude", url.Values{"csrf": {token}}, cookie); out.Code != 303 {
		t.Fatalf("start status=%d", out.Code)
	}
	req, err := cloudstage.DecodeAuth([]byte(*cloud.starts[0].Input))
	if err != nil {
		t.Fatal(err)
	}
	checkpoint := authhandoff.Checkpoint{ResponseShape: "authorization-code", URL: "https://claude.com/cai/oauth/authorize?code=true&response_type=code&state=synthetic&code_challenge=synthetic"}
	raw, _ := json.Marshal(authhandoff.Envelope{Kind: "checkpoint", Provider: "claude", AttemptID: req.AttemptID, HandoffID: req.HandoffID, Checkpoint: &checkpoint})
	cloud.values[req.CheckpointParameter] = string(raw)
	f.h.Connections.Store = submitRaceStore{f.store}
	logs := captureLogs(t)
	form := url.Values{"csrf": {token}, "action": {"respond"}, "attempt": {req.AttemptID}, "response": {"synthetic-authorization-code"}}
	if out := f.request("POST", "/connections/claude", form, cookie); out.Code != 303 || out.Header().Get("Location") != "/connections/claude" {
		t.Fatalf("respond: status=%d location=%q", out.Code, out.Header().Get("Location"))
	}
	assertFields(t, logs.find("connection_response_submitted", ""), map[string]any{"provider": "claude", "attempt_id": req.AttemptID, "level": "INFO"})
	current, err := f.h.Connections.forProvider("claude").current(context.Background())
	if err != nil || current.Connection == nil || current.Connection.ID != req.AttemptID || current.Connection.Submitted || cloud.values[req.ResponseParameter] == "" {
		t.Fatalf("CAS loser did not retain the attempt and stored handoff: %v, %v", current.Connection, err)
	}
	logs.none("connection_respond_noop")
	logs.none("management_operation_failed")
	logs.excludes("synthetic-authorization-code")
}

func TestBenignConnectionStartNoopsKeepExistingState(t *testing.T) {
	t.Run("execution already started", func(t *testing.T) {
		f, cloud := connectionFixture(t)
		cookie := f.login(t)
		token := csrf(t, f.request("GET", "/connections/codex", nil, cookie))
		cloud.startExists = true
		logs := captureLogs(t)
		if out := f.invoke(t, "POST", "/connections/codex", url.Values{"csrf": {token}}, cookie); out.StatusCode != 303 || out.Headers["Location"] != "/connections/codex" {
			t.Fatalf("start: status=%d headers=%v", out.StatusCode, out.Headers)
		}
		if attempt := currentAttempt(t, f); len(cloud.starts) != 1 || aws.ToString(cloud.starts[0].Name) != attempt.ID {
			t.Fatal("start did not submit the saved attempt exactly once")
		}
		logs.none("connection_start_noop")
		logs.none("connection_started")
		logs.none("management_operation_failed")
	})
	t.Run("concurrent submit recorded first", func(t *testing.T) {
		f, cloud := connectionFixture(t)
		f.h.Connections.Store = raceStore{f.store}
		cookie := f.login(t)
		token := csrf(t, f.request("GET", "/connections/codex", nil, cookie))
		logs := captureLogs(t)
		if out := f.invoke(t, "POST", "/connections/codex", url.Values{"csrf": {token}}, cookie); out.StatusCode != 303 || out.Headers["Location"] != "/connections/codex" {
			t.Fatalf("start: status=%d headers=%v", out.StatusCode, out.Headers)
		}
		if len(cloud.starts) != 0 || f.recordCount("connection:codex/") != 0 {
			t.Fatal("the losing attempt was recorded or started")
		}
		logs.none("connection_start_noop")
		logs.none("connection_started")
		logs.none("management_operation_failed")
	})
}

func TestReadinessFailuresAreLoggedWithoutRawText(t *testing.T) {
	logs := captureLogs(t)
	f, cloud := connectionFixture(t)
	f.h.Settings = &settingsMemory{doc: reviewsettings.Empty()}
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{}, errors.New("raw readiness text")
	}
	cookie := f.login(t)
	if err := f.h.Connections.Start(context.Background(), "", f.now); err != nil {
		t.Fatal(err)
	}
	cloud.failStatus = true
	if w := f.request("GET", "/settings", nil, cookie); w.Code != 200 {
		t.Fatalf("settings status=%d", w.Code)
	}
	assertFields(t, logs.find("management_operation_failed", "repository_list_unavailable"), map[string]any{"level": "ERROR", "actor_id": 10})
	if w := f.request("GET", "/", nil, cookie); w.Code != 200 {
		t.Fatalf("home status=%d", w.Code)
	}
	assertFields(t, logs.find("management_operation_failed", "readiness_github"), map[string]any{"level": "ERROR", "actor_id": 10})
	assertFields(t, logs.find("management_operation_failed", "connection_describe_failed"), map[string]any{"level": "ERROR", "provider": "codex", "action": "readiness"})
	logs.excludes("raw readiness text", "AWS unavailable")
}

func TestGitHubTransportTimeoutIsUpstreamAndDistinguishable(t *testing.T) {
	f := newFixture(t)
	owner := f.login(t)
	token := csrf(t, f.request("GET", "/", nil, owner))
	logs := captureLogs(t)
	release := make(chan struct{})
	defer close(release)
	f.github = map[string]http.HandlerFunc{"/users/alice": func(http.ResponseWriter, *http.Request) { <-release }}
	f.h.GitHub.HTTP.Timeout = 50 * time.Millisecond
	w := f.request("POST", "/access/preview", url.Values{"csrf": {token}, "username": {"alice"}}, owner)
	if w.Code != 502 || !strings.Contains(w.Body.String(), "GitHub is unavailable") {
		t.Fatalf("status=%d", w.Code)
	}
	assertFields(t, logs.find("management_operation_failed", "github_transport"), map[string]any{"level": "ERROR", "operation": "access_lookup", "transport": "timeout", "detail": "GitHub is unavailable; retry shortly", "response_status": 502})
}

func TestSignInRejectionsAreDistinguishedWithoutSecrets(t *testing.T) {
	logs := captureLogs(t)
	f := newFixture(t)
	state, flow := f.start(t)
	if out := f.invoke(t, "GET", "/auth/callback?code=secret-code-value&state="+state, nil); out.StatusCode != 400 {
		t.Fatalf("unbound state status=%d", out.StatusCode)
	}
	assertFields(t, logs.find("management_request_rejected", "sign_in_state_mismatch"), map[string]any{"level": "WARN", "response_status": 400})
	if out := f.invoke(t, "GET", "/auth/callback?error=access_denied&state="+state, nil, flow); out.StatusCode != 400 {
		t.Fatalf("cancelled status=%d", out.StatusCode)
	}
	assertFields(t, logs.find("management_request_rejected", "sign_in_cancelled"), map[string]any{"level": "INFO", "github_error": "access_denied"})
	if out := f.invoke(t, "GET", "/auth/callback?code=secret-code-value&state="+state, nil, flow); out.StatusCode != 400 {
		t.Fatalf("replayed status=%d", out.StatusCode)
	}
	assertFields(t, logs.find("management_request_rejected", "sign_in_flow_missing"), map[string]any{"level": "INFO"})

	state, flow = f.start(t)
	f.now = f.now.Add(6 * time.Minute)
	if out := f.invoke(t, "GET", "/auth/callback?code=secret-code-value&state="+state, nil, flow); out.StatusCode != 400 {
		t.Fatalf("expired status=%d", out.StatusCode)
	}
	assertFields(t, logs.find("management_request_rejected", "sign_in_expired"), correlated())

	f.user = User{ID: 20, Login: "alice", Type: "User"}
	state, flow = f.start(t)
	if out := f.invoke(t, "GET", "/auth/callback?code=secret-code-value&state="+state, nil, flow); out.StatusCode != 403 {
		t.Fatalf("ungranted status=%d", out.StatusCode)
	}
	assertFields(t, logs.find("management_request_rejected", "access_not_granted"), map[string]any{"level": "INFO", "user_id": 20, "response_status": 403})
	if f.recordCount("session:") != 0 {
		t.Fatal("rejected sign-in created a session")
	}
	logs.excludes(state, flow.Value, "secret-code-value", f.config.ClientSecret)
}

func TestGrantConflictsAreLoggedWithSubject(t *testing.T) {
	f := newFixture(t)
	owner := f.login(t)
	token := csrf(t, f.request("GET", "/", nil, owner))
	logs := captureLogs(t)
	if w := f.request("POST", "/access/add", url.Values{"csrf": {token}, "username": {"alice"}, "id": {"99"}}, owner); w.Code != 409 {
		t.Fatalf("changed account status=%d", w.Code)
	}
	assertFields(t, logs.find("management_request_rejected", "account_changed"), map[string]any{"level": "INFO", "actor_id": 10, "subject_id": 20})
	add := url.Values{"csrf": {token}, "username": {"alice"}, "id": {"20"}}
	if w := f.request("POST", "/access/add", add, owner); w.Code != 303 {
		t.Fatalf("grant status=%d", w.Code)
	}
	assertFields(t, logs.find("management_access_granted", ""), map[string]any{"level": "INFO", "actor_id": 10, "subject_id": 20})
	if w := f.request("POST", "/access/add", add, owner); w.Code != 409 {
		t.Fatalf("duplicate grant status=%d", w.Code)
	}
	assertFields(t, logs.find("management_request_rejected", "grant_exists"), map[string]any{"level": "INFO", "subject_id": 20})
	logs.excludes(token, owner.Value)
}

// authoredDependencyError stands in for another package's MAR-authored error
// type (such as the GitHub readiness check's), which management cannot name.
type authoredDependencyError struct{ cause error }

func (e *authoredDependencyError) Error() string {
	return "GitHub App credentials could not be read; retry shortly"
}
func (e *authoredDependencyError) Unwrap() error    { return e.cause }
func (e *authoredDependencyError) AuthoredFailure() {}

func TestReadinessFailureLogsAuthoredDetailOnly(t *testing.T) {
	logs := captureLogs(t)
	f, _ := connectionFixture(t)
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{}, &authoredDependencyError{cause: &smithy.GenericAPIError{Code: "ThrottlingException", Message: "raw-ssm-message"}}
	}
	cookie := f.login(t)
	if w := f.request("GET", "/", nil, cookie); w.Code != 200 {
		t.Fatalf("home status=%d", w.Code)
	}
	assertFields(t, logs.find("management_operation_failed", "readiness_github"), map[string]any{"level": "ERROR", "detail": "GitHub App credentials could not be read; retry shortly", "error_code": "ThrottlingException"})
	logs.excludes("raw-ssm-message")
}

func TestSignInGitHubHTTPRejectionsAreUpstreamFailures(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		status     int
	}{
		{"user endpoint rejects the issued token", "/user", 401},
		{"token endpoint missing", "/login/oauth/access_token", 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			f := newFixture(t)
			f.github = map[string]http.HandlerFunc{tc.path: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-GitHub-Request-Id", "CAFE:9")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, "raw github body")
			}}
			state, flow := f.start(t)
			if out := f.invoke(t, "GET", "/auth/callback?code=secret-code-value&state="+state, nil, flow); out.StatusCode != 502 {
				t.Fatalf("callback status=%d", out.StatusCode)
			}
			if f.recordCount("session:") != 0 {
				t.Fatal("failed sign-in created a session")
			}
			r := logs.find("management_operation_failed", "github_sign_in_rejected")
			assertFields(t, r, correlated())
			assertFields(t, r, map[string]any{"level": "ERROR", "operation": "sign_in", "github_status": tc.status, "github_request_id": "CAFE:9", "response_status": 502})
			logs.none("management_request_rejected")
			logs.excludes("raw github body", "secret-code-value", state, f.config.ClientSecret)
		})
	}
}

func TestOAuthConfigurationRejectionsStayClientErrorsButLogError(t *testing.T) {
	logs := captureLogs(t)
	f := newFixture(t)
	f.github = map[string]http.HandlerFunc{"/login/oauth/access_token": func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"error":"incorrect_client_credentials","error_description":"raw github description"}`)
	}}
	state, flow := f.start(t)
	out := f.invoke(t, "GET", "/auth/callback?code=secret-code-value&state="+state, nil, flow)
	if out.StatusCode != 400 || !strings.Contains(out.Body, "not configured correctly") {
		t.Fatalf("exchange: %d %s", out.StatusCode, out.Body)
	}
	r := logs.find("management_operation_failed", "oauth_configuration_rejected")
	assertFields(t, r, correlated())
	assertFields(t, r, map[string]any{"level": "ERROR", "operation": "sign_in", "github_error": "incorrect_client_credentials", "response_status": 400})

	logs = captureLogs(t)
	state, flow = f.start(t)
	out = f.invoke(t, "GET", "/auth/callback?error=application_suspended&state="+state, nil, flow)
	if out.StatusCode != 400 || !strings.Contains(out.Body, "not configured correctly") {
		t.Fatalf("authorize: %d %s", out.StatusCode, out.Body)
	}
	assertFields(t, logs.find("management_operation_failed", "oauth_configuration_rejected"), map[string]any{"level": "ERROR", "operation": "sign_in", "github_error": "application_suspended", "response_status": 400})
	logs.none("management_request_rejected")
	if f.recordCount("session:") != 0 {
		t.Fatal("misconfigured sign-in created a session")
	}
	logs.excludes("raw github description", "secret-code-value", f.config.ClientSecret)
}

// githubCallDependencyError stands in for the GitHub readiness check's error
// type, which management cannot name, when a GitHub API call failed.
type githubCallDependencyError struct{ operation string }

func (e *githubCallDependencyError) Error() string {
	return "GitHub verification rejected (HTTP 503)"
}
func (e *githubCallDependencyError) AuthoredFailure() {}
func (e *githubCallDependencyError) GitHubCall() (string, int, string) {
	return e.operation, 503, "FEED:3"
}

func TestSettingsRepositoryAccessFailureStatusFollowsCause(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
		fields map[string]any
	}{
		{"GitHub call failed", &githubCallDependencyError{operation: "list_repositories"}, 502, map[string]any{"github_operation": "list_repositories", "github_status": 503, "github_request_id": "FEED:3"}},
		{"credentials unreadable", &authoredDependencyError{cause: &smithy.GenericAPIError{Code: "ThrottlingException", Message: "raw-ssm-message"}}, 503, map[string]any{"error_code": "ThrottlingException"}},
		{"not a GitHub call", &githubCallDependencyError{}, 503, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.h.Settings = &settingsMemory{doc: reviewsettings.Empty()}
			f.h.Readiness = func(context.Context) (InstallationStatus, error) { return InstallationStatus{}, tc.err }
			cookie := f.login(t)
			logs := captureLogs(t)
			if w := f.request("GET", "/settings?repository=42", nil, cookie); w.Code != tc.status {
				t.Fatalf("status=%d, want %d", w.Code, tc.status)
			}
			r := logs.find("management_operation_failed", "repository_access_unverified")
			assertFields(t, r, map[string]any{"level": "ERROR", "response_status": tc.status})
			assertFields(t, r, tc.fields)
			if tc.fields == nil {
				if _, ok := r["github_operation"]; ok {
					t.Fatalf("non-call failure logged a GitHub call: %v", r)
				}
			}
			logs.excludes("raw-ssm-message")
		})
	}
}

func TestClientOutcomesAreLoggedAsRejections(t *testing.T) {
	f := newFixture(t)
	logs := captureLogs(t)
	if w := f.request("PUT", "/", nil); w.Code != 405 {
		t.Fatalf("method status=%d", w.Code)
	}
	assertFields(t, logs.find("management_request_rejected", "method_not_allowed"), map[string]any{"level": "DEBUG", "response_status": 405})
	if w := f.request("GET", "/access", nil); w.Code != 401 {
		t.Fatalf("anonymous status=%d", w.Code)
	}
	assertFields(t, logs.find("management_request_rejected", "sign_in_required"), map[string]any{"level": "DEBUG", "response_status": 401})
	owner := f.login(t)
	token := csrf(t, f.request("GET", "/", nil, owner))
	logs.excludes("not-a-number", token)
	for _, tc := range []struct {
		method, path string
		form         url.Values
		status       int
		reason       string
		fields       map[string]any
	}{
		{"GET", "/missing", nil, 404, "page_not_found", nil},
		{"GET", "/connections/nonexistent", nil, 404, "page_not_found", nil},
		{"POST", "/access/preview", url.Values{"csrf": {token}, "username": {"owner"}}, 409, "grant_owner", map[string]any{"subject_id": 10}},
		{"POST", "/access/remove", url.Values{"csrf": {token}, "id": {"not-a-number"}}, 400, "grant_subject_invalid", nil},
		{"POST", "/access/remove", url.Values{"csrf": {token}, "id": {"10"}}, 400, "owner_not_removable", map[string]any{"subject_id": 10}},
	} {
		logs.buf.Reset()
		if w := f.request(tc.method, tc.path, tc.form, owner); w.Code != tc.status {
			t.Fatalf("%s %s status=%d, want %d", tc.method, tc.path, w.Code, tc.status)
		}
		r := logs.find("management_request_rejected", tc.reason)
		level := "INFO"
		if tc.reason == "page_not_found" || tc.reason == "form_invalid" {
			level = "DEBUG"
		}
		assertFields(t, r, map[string]any{"level": level, "actor_id": 10, "response_status": tc.status})
		assertFields(t, r, tc.fields)
		logs.excludes("not-a-number", token)
	}
}

func TestSettingsClientOutcomesAreLoggedAsRejections(t *testing.T) {
	f := newFixture(t)
	d := reviewsettings.Empty()
	d.Repositories["77"] = reviewsettings.Override{Name: "acme/gone"}
	store := &settingsMemory{doc: d}
	f.h.Settings = store
	status := InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}, Total: 1}
	f.h.Readiness = func(context.Context) (InstallationStatus, error) { return status, nil }
	owner := f.login(t)
	token := csrf(t, f.request("GET", "/settings", nil, owner))
	logs := captureLogs(t)
	for _, tc := range []struct {
		method, path string
		form         url.Values
		status       int
		reason       string
		fields       map[string]any
	}{
		{"GET", "/settings?repository=99", nil, 403, "repository_inaccessible", nil},
		{"POST", "/settings", url.Values{"reviewer_list_version": {"4"}, "csrf": {token}, "remove_inaccessible": {"42"}, "revision": {"0"}}, 403, "repository_accessible", map[string]any{"repository_id": 42}},
		{"POST", "/settings", url.Values{"reviewer_list_version": {"4"}, "csrf": {token}, "remove_inaccessible": {"55"}, "revision": {"0"}}, 403, "override_absent", nil},
		{"POST", "/settings", url.Values{"reviewer_list_version": {"4"}, "csrf": {token}, "revision": {"not-a-revision"}}, 400, "settings_revision_invalid", nil},
		{"POST", "/settings", url.Values{"reviewer_list_version": {"4"}, "csrf": {token}, "remove_inaccessible": {"77"}, "revision": {"9"}}, 409, "settings_revision_conflict", map[string]any{"repository_id": "77", "detail": "settings changed in another session; reload before saving"}},
		{"POST", "/settings", url.Values{"reviewer_list_version": {"4"}, "csrf": {token}, "revision": {"0"}, "reviewer_order": {"codex"}, "codex_provider": {"codex"}, "codex_label": {"Codex"}, "codex_model": {"--submitted-invalid"}, "codex_reasoning": {"low"}}, 400, "settings_invalid", map[string]any{"repository_id": 0, "field": "model"}},
	} {
		if w := f.request(tc.method, tc.path, tc.form, owner); w.Code != tc.status {
			t.Fatalf("%s %v status=%d, want %d", tc.path, tc.form, w.Code, tc.status)
		}
		r := logs.find("management_request_rejected", tc.reason)
		level := "INFO"
		if tc.reason == "page_not_found" || tc.reason == "form_invalid" {
			level = "DEBUG"
		}
		assertFields(t, r, map[string]any{"level": level, "actor_id": 10, "response_status": tc.status})
		assertFields(t, r, tc.fields)
	}
	if store.saves != 0 {
		t.Fatal("rejected settings request saved")
	}
	status.Incomplete = true
	if w := f.request("GET", "/settings?repository=99", nil, owner); w.Code != 503 {
		t.Fatalf("incomplete list status=%d", w.Code)
	}
	assertFields(t, logs.find("management_operation_failed", "repository_list_incomplete"), map[string]any{"level": "ERROR", "response_status": 503, "action": "load_repository"})
	logs.excludes("--submitted-invalid", "not-a-revision", token)
}

func TestStaleOrUnofferedConnectionStartRedirectsToCurrentAttempt(t *testing.T) {
	logs := captureLogs(t)
	f, cloud := connectionFixture(t)
	cookie := f.login(t)
	token := csrf(t, f.request("GET", "/connections/codex", nil, cookie))
	if w := f.request("POST", "/connections/codex", url.Values{"csrf": {token}}, cookie); w.Code != 303 {
		t.Fatalf("start status=%d", w.Code)
	}
	a := currentAttempt(t, f)
	// A second tab can submit an old form or the current attempt while it runs.
	for _, attempt := range []string{"", a.ID} {
		if w := f.request("POST", "/connections/codex", url.Values{"csrf": {token}, "attempt": {attempt}}, cookie); w.Code != 303 || w.Header().Get("Location") != "/connections/codex" {
			t.Fatalf("no-op start: %d %s", w.Code, w.Header().Get("Location"))
		}
		if currentAttempt(t, f).ID != a.ID || len(cloud.starts) != 1 {
			t.Fatal("no-op start replaced the current attempt or launched another execution")
		}
	}
	logs.find("connection_started", "")
	logs.none("connection_start_noop")
	logs.none("management_request_rejected")
}

// readinessState stands in for the GitHub readiness check's error type, which
// management cannot import: a MAR-authored failure with its readiness state.
type readinessState struct {
	reason, message, action string
	level                   slog.Level
}

func (e *readinessState) Error() string              { return e.message }
func (e *readinessState) AuthoredFailure()           {}
func (e *readinessState) ReadinessReason() string    { return e.reason }
func (e *readinessState) ReadinessLevel() slog.Level { return e.level }
func (e *readinessState) ReadinessAction() string    { return e.action }

// Each GitHub readiness state is logged at its own level with its readiness
// reason and request correlation; a state that needs an operator is already
// the check's Error, so the page's record is Info. Every page that shows a
// state names it and the step that unblocks it, never unauthored error text.
func TestReadinessStatesUseTheirLevelAndShowTheirAction(t *testing.T) {
	const installationSettings = "https://github.com/organizations/acme/settings/installations/2"
	for _, tc := range []struct {
		name, level, msg, readinessReason, detail, action, link string
		err                                                     error
	}{
		{name: "setup incomplete", level: "INFO", msg: "management_readiness_not_ready", readinessReason: "setup_incomplete", detail: "GitHub App setup is incomplete", action: "open the browser installation page",
			err: &readinessState{reason: "setup_incomplete", message: "GitHub App setup is incomplete", action: "Ask your AWS operator to open the browser installation page.", level: slog.LevelInfo}},
		{name: "permissions awaiting approval", level: "WARN", msg: "management_readiness_not_ready", readinessReason: "installation_permissions", detail: "GitHub App installation is missing checks:write approval", action: "approve any pending permission request", link: installationSettings,
			err: &readinessState{reason: "installation_permissions", message: "GitHub App installation is missing checks:write approval", action: "In the App's GitHub installation settings, approve any pending permission request.", level: slog.LevelWarn}},
		{name: "credentials unreadable", level: "INFO", msg: "management_readiness_not_ready", readinessReason: "credentials_unreadable", detail: "GitHub App credentials could not be read (ThrottlingException)", action: "check the management function's access",
			err: &readinessState{reason: "credentials_unreadable", message: "GitHub App credentials could not be read (ThrottlingException)", action: "Retry shortly; if it persists, ask your AWS operator to check the management function's access.", level: slog.LevelError}},
		{name: "suspended installation", level: "INFO", msg: "management_readiness_not_ready", readinessReason: "installation_unavailable", detail: "The GitHub App installation is suspended", action: "Unsuspend the App",
			err: &readinessState{reason: "installation_unavailable", message: "The GitHub App installation is suspended", action: "Unsuspend the App in GitHub.", level: slog.LevelError}},
		{name: "unauthored failure", level: "ERROR", msg: "management_operation_failed", action: "Retry shortly; if it persists, ask your AWS operator to inspect the management logs",
			err: errors.New("raw readiness text")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := connectionFixture(t)
			f.h.Settings = &settingsMemory{doc: reviewsettings.Empty()}
			// Like the production check, the fake writes an operator-level
			// state as its own Error before returning it.
			var state *readinessState
			operatorState := errors.As(tc.err, &state) && state.level >= slog.LevelError
			f.h.Readiness = func(ctx context.Context) (InstallationStatus, error) {
				if operatorState {
					slog.ErrorContext(ctx, "github_readiness_failed", "reason", tc.readinessReason)
				}
				return InstallationStatus{SettingsURL: tc.link}, tc.err
			}
			cookie := f.login(t)
			for _, page := range []struct{ path, reason, summary string }{
				{"/", "readiness_github", "GitHub access needs attention"},
				{"/settings", "repository_list_unavailable", "The GitHub repository list is unavailable"},
				{"/settings?repository=42", "repository_access_unverified", "GitHub repository access could not be verified"},
			} {
				logs := captureLogs(t)
				out := f.invoke(t, "GET", page.path, nil, cookie)
				body := html.UnescapeString(out.Body)
				if !strings.Contains(body, page.summary) || !strings.Contains(body, tc.detail) || !strings.Contains(body, tc.action) || strings.Contains(body, "raw readiness text") {
					t.Fatalf("%s page does not name the state and its action:\n%s", page.path, body)
				}
				if tc.link != "" && !strings.Contains(body, `href="`+tc.link+`"`) {
					t.Fatalf("%s page lacks the installation settings link", page.path)
				}
				var matched, failures []map[string]any
				for _, r := range logs.all() {
					if r["level"] == "ERROR" {
						failures = append(failures, r)
					}
					if r["reason"] == page.reason {
						matched = append(matched, r)
					}
				}
				if operatorState && (len(failures) != 1 || failures[0]["msg"] != "github_readiness_failed") {
					t.Fatalf("%s: want one readiness Error: %v", page.path, failures)
				}
				if len(matched) != 1 {
					t.Fatalf("%s: want one %s record:\n%s", page.path, page.reason, logs.buf.String())
				}
				assertFields(t, matched[0], correlated())
				assertFields(t, matched[0], map[string]any{"level": tc.level, "msg": tc.msg, "actor_id": 10})
				if tc.readinessReason != "" {
					assertFields(t, matched[0], map[string]any{"readiness_reason": tc.readinessReason, "detail": tc.detail})
				} else if _, ok := matched[0]["readiness_reason"]; ok {
					t.Fatalf("unauthored failure claimed a readiness state: %v", matched[0])
				}
				logs.excludes("raw readiness text")
			}
		})
	}
}

func TestProviderReadinessGradesTransientAndPermissionFailures(t *testing.T) {
	for _, tc := range []struct {
		name, code, message, level string
	}{
		{"temporary throttle", "ThrottlingException", "management_readiness_not_ready", "WARN"},
		{"permission denial", "AccessDeniedException", "management_operation_failed", "ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			cause := &smithy.GenericAPIError{Code: tc.code, Message: "PRIVATE_SDK_TEXT"}
			providerReadinessFailed(context.Background(), "codex", failAttempt("connection_describe_failed", "connection status could not be read", "attempt1234567890", cause))
			record := logs.find(tc.message, "connection_describe_failed")
			assertFields(t, record, map[string]any{"level": tc.level, "provider": "codex", "action": "readiness", "response_status": 200, "attempt_id": "attempt1234567890"})
			logs.excludes("PRIVATE_SDK_TEXT")
		})
	}
}

func TestLockedPageLogsSetupIncomplete(t *testing.T) {
	for _, path := range []string{"/", "/settings"} {
		t.Run(path, func(t *testing.T) {
			f := newFixture(t)
			f.h.Config = func(context.Context) (Config, error) { return Config{}, ErrMissing }
			logs := captureLogs(t)
			if out := f.invoke(t, "GET", path, nil); out.StatusCode != 503 || !strings.Contains(out.Body, "installation is locked") {
				t.Fatalf("locked page: %d", out.StatusCode)
			}
			r := logs.find("management_setup_incomplete", "config_missing")
			assertFields(t, r, correlated())
			assertFields(t, r, map[string]any{"level": "INFO", "response_status": 503})
			if path == "/" {
				r := logs.find("management_http_response", "")
				assertFields(t, r, correlated())
				assertFields(t, r, map[string]any{"level": "DEBUG", "route": "workspace", "method": "GET", "response_status": 503, "redirected": false})
			} else {
				logs.none("management_http_response")
			}
			logs.none("management_operation_failed")
		})
	}
}

type failingResponseWriter struct {
	*httptest.ResponseRecorder
	attempted bytes.Buffer
}

func (w *failingResponseWriter) Write(p []byte) (int, error) {
	_, _ = w.attempted.Write(p)
	return 0, errors.New("private response write failure")
}

func TestWorkspaceTemplateFailureLogsPageAndCause(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		page       any
		actor      any
		status     int
	}{
		{"workspace-sign-in", "/", "workspace-sign-in", nil, 200},
		{"workspace-shell", "/", "workspace-shell", 10, 200},
		{"failure page", "/missing", "general", 10, 404},
		{"bootstrap", "/", "bootstrap", nil, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.h.Bootstrap = tc.name == "bootstrap"
			r := httptest.NewRequest("GET", f.config.Origin+tc.path, nil)
			if tc.actor != nil {
				r.AddCookie(f.login(t))
			}
			r = r.WithContext(logctx.With(r.Context(), logctx.HTTPRequestID, testRequestID))
			w := &failingResponseWriter{ResponseRecorder: httptest.NewRecorder()}
			logs := captureLogs(t)
			f.h.ServeHTTP(w, r)
			if w.Code != tc.status || w.Result().Header.Get("Content-Type") != "text/html; charset=utf-8" || w.attempted.Len() == 0 {
				t.Fatalf("render response: status=%d headers=%v attempted bytes=%d", w.Code, w.Result().Header, w.attempted.Len())
			}
			record := logs.find("management_page_render_failed", "")
			assertFields(t, record, map[string]any{"level": "ERROR", "reason": "template_execution_failed", "page": tc.page, "response_status": tc.status, "http_request_id": testRequestID, "actor_id": tc.actor})
			if got := fmt.Sprint(record["error_types"]); got != "[*errors.errorString]" {
				t.Fatalf("render cause = %s", got)
			}
			logs.excludes("private response write failure")
		})
	}
}

// A verified installation whose repository list is not usable logs its own
// readiness reason at WARN, and the page names the state: no repository
// chosen, a list the check ran out of time to finish (reload), or one longer
// than the listed limit (reloading cannot finish it).
func TestRepositoryListReadinessStatesAreLoggedAndNamed(t *testing.T) {
	listed := []Repository{{ID: 42, Name: "acme/widget"}}
	for _, tc := range []struct {
		name, readinessReason, message, absent string
		status                                 InstallationStatus
	}{
		{"no repositories", "no_repositories", "Choose at least one repository for the GitHub App.", "", InstallationStatus{}},
		{"list incomplete", "list_incomplete", "1 repository loaded; reload to finish the list", "", InstallationStatus{Repositories: listed, Total: 2, Incomplete: true}},
		{"list truncated", "list_truncated", fmt.Sprintf("1500 repositories authorized; this page lists only the first %d", MaxListedRepositories), "reload", InstallationStatus{Repositories: make([]Repository, MaxListedRepositories), Total: 1500, Incomplete: true, Truncated: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := connectionFixture(t)
			f.h.Readiness = func(context.Context) (InstallationStatus, error) { return tc.status, nil }
			cookie := f.login(t)
			logs := captureLogs(t)
			out := f.invoke(t, "GET", "/", nil, cookie)
			body := html.UnescapeString(out.Body)
			if !strings.Contains(body, tc.message) || (tc.absent != "" && strings.Contains(body, tc.absent+" to finish")) {
				t.Fatalf("page does not name the state:\n%s", body)
			}
			var matched []map[string]any
			for _, r := range logs.all() {
				if r["msg"] == "management_readiness_not_ready" && r["readiness_reason"] == tc.readinessReason {
					matched = append(matched, r)
				}
			}
			if len(matched) != 1 {
				t.Fatalf("want one %s record:\n%s", tc.readinessReason, logs.buf.String())
			}
			assertFields(t, matched[0], correlated())
			assertFields(t, matched[0], map[string]any{"level": "WARN", "reason": "readiness_github", "repositories_total": tc.status.Total, "repositories_listed": len(tc.status.Repositories)})
		})
	}
}

// A repository beyond the listed limit can never be loaded by reloading, so
// the settings page names the limit and the GitHub-side fix instead of
// "retry", and logs it as a WARN state rather than an ERROR outage.
func TestSettingsForATruncatedRepositoryListNameTheLimit(t *testing.T) {
	f := newFixture(t)
	d := reviewsettings.Empty()
	d.Repositories["77"] = reviewsettings.Override{Name: "acme/beyond"}
	store := &settingsMemory{doc: d}
	f.h.Settings = store
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}, Total: 1500, Incomplete: true, Truncated: true}, nil
	}
	owner := f.login(t)
	page := f.request("GET", "/settings", nil, owner)
	if !strings.Contains(html.UnescapeString(page.Body.String()), fmt.Sprintf("can access more repositories than this page lists (%d)", MaxListedRepositories)) {
		t.Fatalf("settings page lacks the list limit notice:\n%s", page.Body.String())
	}
	token := csrf(t, page)
	for _, tc := range []struct {
		method, path, action string
		form                 url.Values
	}{
		{"GET", "/settings?repository=99", "load_repository", nil},
		{"POST", "/settings", "remove_override", url.Values{"reviewer_list_version": {"4"}, "csrf": {token}, "remove_inaccessible": {"77"}, "revision": {"0"}}},
	} {
		logs := captureLogs(t)
		w := f.request(tc.method, tc.path, tc.form, owner)
		body := html.UnescapeString(w.Body.String())
		if w.Code != 503 || !strings.Contains(body, fmt.Sprintf("more than %d repositories", MaxListedRepositories)) || strings.Contains(body, "Retry shortly") {
			t.Fatalf("%s %s: %d\n%s", tc.method, tc.path, w.Code, body)
		}
		assertFields(t, logs.find("management_readiness_not_ready", "repository_list_truncated"), map[string]any{"level": "WARN", "readiness_reason": "list_truncated", "response_status": 503, "action": tc.action, "max_listed_repositories": MaxListedRepositories})
		logs.none("management_operation_failed")
	}
	if store.saves != 0 {
		t.Fatal("settings were changed")
	}
}
