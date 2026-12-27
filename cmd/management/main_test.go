package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubonboarding"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
)

func env(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func TestStartupConfigurationFailuresHaveStableReasons(t *testing.T) {
	complete := map[string]string{"MAR_AUTH_TABLE": "auth", "MAR_LIFECYCLE_TABLE": "lifecycle", "MAR_REVIEW_MACHINE": "review", "MAR_CODEX_AUTH_MACHINE": "arn:aws:states:us-east-1:123456789012:stateMachine:codex"}
	for _, tc := range []struct {
		name, unset, reason, detail string
	}{
		{"auth table", "MAR_AUTH_TABLE", "auth_table_unset", "the management sign-in table is not configured"},
		{"codex machine", "MAR_CODEX_AUTH_MACHINE", "codex_machine_unset", "Codex connection workflow is not configured"},
		{"lifecycle table", "MAR_LIFECYCLE_TABLE", "lifecycle_table_unset", "MAR_LIFECYCLE_TABLE is required when the review workflow is configured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string]string{}
			for k, v := range complete {
				if k != tc.unset {
					values[k] = v
				}
			}
			_, err := newHandler(aws.Config{Region: "us-east-1"}, env(values))
			if err == nil {
				t.Fatal("missing configuration accepted")
			}
			var buf bytes.Buffer
			logStartupFailure(slog.New(slog.NewJSONHandler(&buf, nil)), err)
			var record map[string]any
			if json.Unmarshal(buf.Bytes(), &record) != nil {
				t.Fatalf("startup failure is not one JSON record: %q", buf.String())
			}
			if record["level"] != "ERROR" || record["msg"] != "management_startup_failed" || record["reason"] != tc.reason || record["detail"] != tc.detail {
				t.Fatalf("record=%v", record)
			}
		})
	}
	h, err := newHandler(aws.Config{Region: "us-east-1"}, env(complete))
	if err != nil || h.Connections == nil || h.Connections.Machine != complete["MAR_CODEX_AUTH_MACHINE"] || h.Settings == nil || h.Config == nil {
		t.Fatalf("complete configuration: %+v %v", h, err)
	}
}

func TestStartupFailureLogsCauseTypeNotText(t *testing.T) {
	var buf bytes.Buffer
	cause := errors.New("raw shared config text")
	logStartupFailure(slog.New(slog.NewJSONHandler(&buf, nil)), &startupError{reason: "aws_config_unavailable", message: "management AWS configuration could not be loaded", cause: cause})
	if strings.Contains(buf.String(), "raw shared config text") || !strings.Contains(buf.String(), `"reason":"aws_config_unavailable"`) || !strings.Contains(buf.String(), `"error_type":"*errors.errorString"`) {
		t.Fatalf("record=%s", buf.String())
	}
}

func TestStartupConnectsMuseWorkflow(t *testing.T) {
	const museMachine = "arn:aws:states:us-east-1:123456789012:stateMachine:muse"
	h, err := newHandler(aws.Config{Region: "us-east-1"}, env(map[string]string{
		"MAR_AUTH_TABLE":         "auth",
		"MAR_CODEX_AUTH_MACHINE": "arn:aws:states:us-east-1:123456789012:stateMachine:codex",
		"MAR_MUSE_AUTH_MACHINE":  museMachine,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if h.Connections.Machines["muse"] != museMachine {
		t.Fatal("Muse setup cannot reach the workflow supplied by the deployment")
	}
}

// fakeAWS answers the SSM, Step Functions and DynamoDB JSON APIs the
// installation page uses, from mutable installer state, and records every
// operation so a test can prove which ones a function mode performs.
type fakeAWS struct {
	mu         sync.Mutex
	parameters map[string]string
	status     string
	operations []string
}

func (f *fakeAWS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	target := r.Header.Get("X-Amz-Target")
	operation := target[strings.LastIndex(target, ".")+1:]
	f.operations = append(f.operations, operation)
	var input struct{ Name, StatusFilter string }
	body, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(body, &input)
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	switch operation {
	case "GetParameter":
		value, ok := f.parameters[input.Name]
		if !ok {
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `{"__type":"ParameterNotFound","message":"missing"}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Parameter": map[string]any{"Name": input.Name, "Value": value, "Type": "SecureString", "Version": 1}})
	case "ListExecutions":
		if input.StatusFilter != "" && input.StatusFilter != f.status {
			_, _ = io.WriteString(w, `{"executions":[]}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"executions": []any{map[string]any{
			"executionArn":    "arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewerInstaller:complete-1",
			"stateMachineArn": "arn:aws:states:us-east-1:123456789012:stateMachine:MultiAgentReviewerInstaller",
			"name":            "complete-1",
			"status":          f.status,
			"startDate":       float64(time.Now().Add(-time.Minute).Unix()),
		}}})
	case "GetItem":
		_, _ = io.WriteString(w, `{}`)
	default:
		w.WriteHeader(400)
		_, _ = io.WriteString(w, `{"__type":"UnexpectedOperation","message":"`+operation+`"}`)
	}
}

func (f *fakeAWS) set(key string, value any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, _ := json.Marshal(value)
	f.parameters[githubonboarding.SetupPrefix+key] = string(raw)
}

// The final AWS update replaces the bootstrap function with the full one
// before the installer reports completion. The installation page must keep
// following the real work across that replacement and only then confirm
// completion with the dashboard action.
func TestInstallationPageSurvivesFullFunctionReplacement(t *testing.T) {
	release := strings.Repeat("a", 64)
	token := strings.Repeat("s", 43)
	fake := &fakeAWS{parameters: map[string]string{}, status: "RUNNING"}
	fake.set("workflow", "arn:aws:states:us-east-1:123456789012:stateMachine:MultiAgentReviewerInstaller")
	fake.set("identity", githubonboarding.BrowserIdentity{Release: release})
	fake.set("attempt", githubonboarding.BrowserAttempt{Digest: githubonboarding.SetupDigest(token), Expires: time.Now().Add(time.Hour).Unix()})
	fake.set("selection", githubonboarding.Owner{ID: 42, Login: "example-org", Type: "Organization"})
	// The fake's running execution is complete-1; the GitHub run reported.
	const running = "arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewerInstaller:complete-1"
	fake.set("progress", githubonboarding.BrowserProgress{Phase: "confirm_installation", Execution: "arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewerInstaller:github-1", Release: release})
	fake.set("complete", release)
	server := httptest.NewServer(fake)
	defer server.Close()
	cfg := aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(server.URL), Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), RetryMaxAttempts: 1}
	bootstrap, err := newHandler(cfg, env(map[string]string{"MAR_AUTH_TABLE": "auth", "MAR_BOOTSTRAP": "1"}))
	if err != nil {
		t.Fatal(err)
	}
	full, err := newHandler(cfg, env(map[string]string{"MAR_AUTH_TABLE": "auth", "MAR_CODEX_AUTH_MACHINE": "arn:aws:states:us-east-1:123456789012:stateMachine:codex"}))
	if err != nil {
		t.Fatal(err)
	}
	get := func(h http.Handler, authorized bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "https://customer.example/setup", nil)
		if authorized {
			r.AddCookie(&http.Cookie{Name: "__Host-mar-setup", Value: token})
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	waiting := func(stage string, w *httptest.ResponseRecorder) {
		t.Helper()
		body := w.Body.String()
		if w.Code != 200 || !strings.Contains(body, "Finishing setup in AWS.") || !strings.Contains(body, `data-poll="true"`) || strings.Contains(body, "Continue to your workspace") || strings.Contains(body, "installation is ready") {
			t.Fatalf("%s: page did not keep following the final AWS work: %d %s", stage, w.Code, body)
		}
	}
	// Finish setup was confirmed; the bootstrap function follows the run.
	waiting("bootstrap", get(bootstrap, false))
	// Step Functions' running execution decides retries in both modes: the
	// run that reported a failure is still stopping, not a retry of it.
	for name, h := range map[string]http.Handler{"bootstrap": bootstrap, "full": full} {
		fake.set("progress", githubonboarding.BrowserProgress{Phase: "failed", Execution: running, Release: release})
		if body := get(h, true).Body.String(); !strings.Contains(body, "Setup needs attention") || strings.Contains(body, "Finishing setup in AWS.") {
			t.Fatalf("%s: a stopping run was presented as a retry: %s", name, body)
		}
		fake.set("progress", githubonboarding.BrowserProgress{Phase: "failed", Execution: "arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewerInstaller:complete-0", Release: release})
		waiting(name+", retry over an earlier failure", get(h, true))
	}
	// The replacement serves while the installer still reports completing.
	fake.set("progress", githubonboarding.BrowserProgress{Phase: "completing", Release: release})
	fake.mu.Lock()
	fake.operations = nil
	fake.mu.Unlock()
	waiting("full, anonymous", get(full, false))
	waiting("full, setup authorized", get(full, true))
	// Only AWS's completion report confirms it, and the action waits for the user.
	fake.set("progress", githubonboarding.BrowserProgress{Phase: "complete", Release: release})
	fake.status = "SUCCEEDED"
	complete := get(full, true)
	if body := complete.Body.String(); complete.Code != 200 || !strings.Contains(body, "Your AWS resources are ready.") || !strings.Contains(body, `href="/">Continue to your workspace →`) || strings.Contains(body, `data-poll="true"`) || complete.Header().Get("Location") != "" {
		t.Fatalf("full function did not confirm completion: %d %s", complete.Code, body)
	}
	// The full function never changes setup.
	post := httptest.NewRequest("POST", "https://customer.example/setup/owner", strings.NewReader(url.Values{"retry": {"yes"}}.Encode()))
	post.Header.Set("Origin", "https://customer.example")
	post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	post.AddCookie(&http.Cookie{Name: "__Host-mar-setup", Value: token})
	rejected := httptest.NewRecorder()
	full.ServeHTTP(rejected, post)
	if rejected.Code != 405 {
		t.Fatalf("full function accepted a setup change: %d", rejected.Code)
	}
	fake.mu.Lock()
	for _, operation := range fake.operations {
		if operation != "GetParameter" && operation != "ListExecutions" && operation != "DescribeExecution" && operation != "GetItem" {
			t.Errorf("full function performed %s", operation)
		}
	}
	// The full installation requires its browser setup records.
	delete(fake.parameters, githubonboarding.SetupPrefix+"progress")
	fake.mu.Unlock()
	if w := get(full, false); w.Code != 503 || !strings.Contains(w.Body.String(), "/multi-agent-reviewer/setup/progress") {
		t.Fatalf("missing progress: %d %s", w.Code, w.Body.String())
	}
	fake.set("progress", githubonboarding.BrowserProgress{Phase: "complete", Release: release})
	fake.mu.Lock()
	delete(fake.parameters, githubonboarding.SetupPrefix+"identity")
	fake.mu.Unlock()
	if w := get(full, false); w.Code != 503 || !strings.Contains(w.Body.String(), "/multi-agent-reviewer/setup/identity") {
		t.Fatalf("missing identity: %d %s", w.Code, w.Body.String())
	}
	fake.set("identity", githubonboarding.BrowserIdentity{Release: release})
	// The status script is also available from a saved onboarding link.
	state := strings.Repeat("c", 43)
	request, _ := json.Marshal(githubonboarding.Request{State: state, Owner: "example-org", OwnerID: 9, OwnerType: "Organization", Admin: "admin", AdminID: 77, AppName: "MAR example-org", LifecycleURL: "https://lifecycle.example", ManagementURL: "https://customer.example", WebhookURL: "https://webhook.example", ExpiresAt: time.Now().Add(time.Hour)})
	fake.mu.Lock()
	fake.parameters[githubonboarding.Prefix+state+"/request"] = string(request)
	fake.parameters[githubonboarding.Prefix+state+"/complete"] = "mar-test"
	fake.mu.Unlock()
	waitingPage := httptest.NewRecorder()
	full.ServeHTTP(waitingPage, httptest.NewRequest("GET", "https://customer.example/github/setup?state="+state+"&flow=browser", nil))
	if body := waitingPage.Body.String(); waitingPage.Code != 200 || !strings.Contains(body, `<script src="/setup/status.js" defer>`) || !strings.Contains(body, `data-poll="true"`) || !strings.Contains(body, `data-poll-url="/github/setup?state=`+state+`"`) {
		t.Fatalf("full function did not serve the browser credential wait page: %d %s", waitingPage.Code, body)
	}
	script := httptest.NewRecorder()
	full.ServeHTTP(script, httptest.NewRequest("GET", "https://customer.example/setup/status.js", nil))
	if script.Code != 200 || !strings.HasPrefix(script.Header().Get("Content-Type"), "text/javascript") || !strings.Contains(script.Body.String(), "X-MAR-Status") {
		t.Fatalf("full function did not serve the onboarding status script: %d %v", script.Code, script.Header())
	}
}

func TestInstallationCompletionOutlivesInstallerHistory(t *testing.T) {
	ctx := context.Background()
	complete := githubonboarding.BrowserProgress{Phase: "complete", Message: "Installation complete"}
	progress := func(value githubonboarding.BrowserProgress, err error) func(context.Context) (githubonboarding.BrowserProgress, error) {
		return func(context.Context) (githubonboarding.BrowserProgress, error) { return value, err }
	}
	status := func(state string, err error) func(context.Context) (githubonboarding.BuildStatus, error) {
		return func(context.Context) (githubonboarding.BuildStatus, error) {
			return githubonboarding.BuildStatus{State: state}, err
		}
	}
	unavailable := errors.New("service unavailable")
	for _, tc := range []struct {
		name     string
		progress githubonboarding.BrowserProgress
		readErr  error
		state    string
		stateErr error
		want     bool
		failed   bool
	}{
		{name: "setup progress is missing", readErr: management.ErrMissing, failed: true},
		{name: "succeeded with completed record", progress: complete, state: "SUCCEEDED", want: true},
		{name: "closed history expired", progress: complete, state: "", want: true},
		{name: "installer workflow removed", progress: complete, state: "WORKFLOW_MISSING", want: true},
		{name: "newer installer work running", progress: complete, state: "RUNNING"},
		{name: "newer start unconfirmed", progress: complete, state: "START_UNCONFIRMED"},
		{name: "newer installer attempt failed", progress: complete, state: "FAILED"},
		{name: "expired history before completion", progress: githubonboarding.BrowserProgress{Phase: "github"}, state: ""},
		{name: "progress unreadable", readErr: unavailable, failed: true},
		{name: "workflow status unreadable", progress: complete, stateErr: unavailable, failed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, message, err := installationComplete(ctx, progress(tc.progress, tc.readErr), status(tc.state, tc.stateErr))
			if errors.Is(tc.readErr, management.ErrMissing) && (!errors.Is(err, management.ErrInstallationProgressMissing) || !strings.Contains(err.Error(), "/multi-agent-reviewer/setup/progress")) {
				t.Fatalf("missing setup progress: complete=%v message=%q err=%v", got, message, err)
			}
			if got != tc.want || (err != nil) != tc.failed || message == "" && tc.progress.Message != "" {
				t.Fatalf("complete=%v message=%q err=%v", got, message, err)
			}
		})
	}
}
