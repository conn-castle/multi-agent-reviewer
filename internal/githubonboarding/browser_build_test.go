package githubonboarding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/managementconfig"
)

type buildStore struct{ records map[string]SavedBuild }

type concurrentBuildStore struct {
	*buildStore
	winner InstallationBuild
}

func (s *concurrentBuildStore) SaveBuild(_ context.Context, _ *SavedBuild, next InstallationBuild) error {
	s.records[next.Phase] = SavedBuild{Build: &s.winner, Stored: s.winner.ID}
	return ErrBuildExists
}

func (s *buildStore) LoadBuild(_ context.Context, _, phase string) (SavedBuild, error) {
	saved, ok := s.records[phase]
	if !ok {
		return saved, managementconfig.ErrMissing
	}
	return saved, nil
}
func (s *buildStore) SaveBuild(_ context.Context, before *SavedBuild, next InstallationBuild) error {
	current, exists := s.records[next.Phase]
	if exists != (before != nil) || exists && before.Stored != current.Stored {
		return ErrBuildExists
	}
	s.records[next.Phase] = SavedBuild{Build: &next, Stored: next.ID}
	return nil
}

const testInstallMachine = "arn:aws:states:us-east-1:123456789012:stateMachine:MultiAgentReviewerInstaller"

type buildAPI struct {
	executions                     map[string]*sfn.DescribeExecutionOutput
	history                        []types.ExecutionListItem
	listError                      error
	names, inputs                  []string
	failResponse, beforeAcceptance bool
}

func (b *buildAPI) StartExecution(_ context.Context, in *sfn.StartExecutionInput, _ ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
	name := aws.ToString(in.Name)
	b.names = append(b.names, name)
	b.inputs = append(b.inputs, aws.ToString(in.Input))
	if b.beforeAcceptance {
		b.beforeAcceptance = false
		return nil, errors.New("request was not delivered")
	}
	id := strings.Replace(aws.ToString(in.StateMachineArn), ":stateMachine:", ":execution:", 1) + ":" + name
	existing := b.executions[id]
	if existing != nil && existing.Status != types.ExecutionStatusRunning {
		return nil, &types.ExecutionAlreadyExists{}
	}
	if existing == nil {
		b.executions[id] = &sfn.DescribeExecutionOutput{ExecutionArn: aws.String(id), StartDate: aws.Time(time.Now()), Status: types.ExecutionStatusRunning}
	}
	if b.failResponse {
		b.failResponse = false
		return nil, errors.New("response was lost after AWS accepted the execution")
	}
	return &sfn.StartExecutionOutput{ExecutionArn: aws.String(id)}, nil
}
func (b *buildAPI) ListExecutions(_ context.Context, in *sfn.ListExecutionsInput, _ ...func(*sfn.Options)) (*sfn.ListExecutionsOutput, error) {
	if b.listError != nil {
		return nil, b.listError
	}
	items := append([]types.ExecutionListItem{}, b.history...)
	for _, execution := range b.executions {
		items = append(items, types.ExecutionListItem{ExecutionArn: execution.ExecutionArn, StartDate: execution.StartDate, Status: execution.Status})
	}
	filtered := items[:0]
	for _, item := range items {
		if in.StatusFilter == "" || in.StatusFilter == item.Status {
			filtered = append(filtered, item)
		}
	}
	sort.Slice(filtered, func(i, j int) bool { return filtered[i].StartDate.After(*filtered[j].StartDate) })
	if len(filtered) > int(in.MaxResults) {
		filtered = filtered[:in.MaxResults]
	}
	return &sfn.ListExecutionsOutput{Executions: filtered}, nil
}
func (b *buildAPI) DescribeExecution(_ context.Context, in *sfn.DescribeExecutionInput, _ ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	if result := b.executions[aws.ToString(in.ExecutionArn)]; result != nil {
		return result, nil
	}
	return nil, &types.ExecutionDoesNotExist{}
}
func TestBrowserBuildLostStartResponseReusesAttemptAndFailedBuildGetsFreshRetry(t *testing.T) {
	ctx := context.Background()
	release := strings.Repeat("a", 64)
	store := &buildStore{records: map[string]SavedBuild{}}
	raw, _ := json.Marshal(testInstallMachine)
	p := &memoryParameters{values: map[string]string{SetupPrefix + "workflow": string(raw)}}
	api := &buildAPI{executions: map[string]*sfn.DescribeExecutionOutput{}, failResponse: true}
	logs := captureLogs(t)
	if err := StartBrowserBuild(ctx, api, p, store, release, "github"); err == nil {
		t.Fatal("lost response reported success")
	}
	if len(api.executions) != 1 {
		t.Fatal("test did not accept the first execution")
	}
	var accepted string
	for id := range api.executions {
		accepted = id
	}
	// The running execution's identity is reported with its state.
	if status, err := BrowserBuildStatus(ctx, api, p, store, release); err != nil || status != (BuildStatus{State: "RUNNING", Running: accepted, StartedAt: *api.executions[accepted].StartDate}) {
		t.Fatalf("accepted work hidden after lost response: %+v %v", status, err)
	}
	if err := StartBrowserBuild(ctx, api, p, store, release, "github"); err != nil {
		t.Fatal(err)
	}
	if len(api.names) != 1 || len(api.executions) != 1 {
		t.Fatal("retry duplicated accepted work")
	}
	api.executions[accepted].Status = types.ExecutionStatusSucceeded
	if err := StartBrowserBuild(ctx, api, p, store, release, "github"); err != nil {
		t.Fatal(err)
	}
	if len(api.names) != 1 || len(api.executions) != 1 {
		t.Fatal("completed work started again")
	}
	records := logRecords(t, logs, "browser_setup_workflow_started")
	if len(records) != 2 {
		t.Fatalf("want two reuse records, got %v", records)
	}
	for i, status := range []string{"RUNNING", "SUCCEEDED"} {
		if r := records[i]; r["level"] != "DEBUG" || r["phase"] != "github" || r["execution_arn"] != accepted || r["reused"] != true || r["workflow_status"] != status {
			t.Fatalf("wrong reuse record: %v", r)
		}
	}
	for _, execution := range api.executions {
		execution.Status = types.ExecutionStatusFailed
	}
	if status, err := BrowserBuildStatus(ctx, api, p, store, release); err != nil || status != (BuildStatus{State: "FAILED", Execution: accepted, StartedAt: *api.executions[accepted].StartDate}) {
		t.Fatalf("pre-worker failure hidden: %+v %v", status, err)
	}
	if err := StartBrowserBuild(ctx, api, p, store, release, "github"); err != nil {
		t.Fatal(err)
	}
	if len(api.names) != 2 || api.names[0] == api.names[1] || len(api.executions) != 2 {
		t.Fatal("failed workflow retry reused the old finished execution")
	}
}
func TestBrowserBuildRetriesUnacceptedRequestAfterShortProviderWindow(t *testing.T) {
	ctx := context.Background()
	release := strings.Repeat("a", 64)
	store := &buildStore{records: map[string]SavedBuild{}}
	raw, _ := json.Marshal(testInstallMachine)
	p := &memoryParameters{values: map[string]string{SetupPrefix + "workflow": string(raw)}}
	api := &buildAPI{executions: map[string]*sfn.DescribeExecutionOutput{}, beforeAcceptance: true}
	logs := captureLogs(t)
	if err := StartBrowserBuild(ctx, api, p, store, release, "complete"); err == nil {
		t.Fatal("undelivered request reported success")
	}
	saved := store.records["complete"].Build
	saved.Requested = time.Now().Add(-time.Hour).Unix()
	if status, err := BrowserBuildStatus(ctx, api, p, store, release); err != nil || status != (BuildStatus{State: "START_UNCONFIRMED"}) {
		t.Fatalf("unconfirmed work hidden: %+v %v", status, err)
	}
	if err := StartBrowserBuild(ctx, api, p, store, release, "complete"); err != nil {
		t.Fatal(err)
	}
	if len(api.names) != 2 || api.names[0] != api.names[1] || api.inputs[0] != api.inputs[1] || len(api.executions) != 1 {
		t.Fatal("retry failed to join the immutable named workflow")
	}
	records := logRecords(t, logs, "browser_setup_workflow_started")
	if len(records) != 1 {
		t.Fatalf("want one confirmed workflow start, got %v", records)
	}
	r := records[0]
	if _, hasStatus := r["workflow_status"]; hasStatus || r["level"] != "INFO" || r["phase"] != "complete" || r["execution_arn"] != saved.ID || r["reused"] != false {
		t.Fatalf("wrong fresh start record: %v", r)
	}
}

func TestBrowserBuildResumesAnApprovalCheckpointWithoutRepeatingCompletedWork(t *testing.T) {
	ctx := context.Background()
	release := strings.Repeat("a", 64)
	store := &buildStore{records: map[string]SavedBuild{}}
	p := &memoryParameters{values: map[string]string{}}
	api := &buildAPI{executions: map[string]*sfn.DescribeExecutionOutput{}}
	if err := WriteSetup(ctx, p, "workflow", testInstallMachine, true); err != nil {
		t.Fatal(err)
	}
	start := func() {
		t.Helper()
		if err := StartBrowserBuild(ctx, api, p, store, release, "github"); err != nil {
			t.Fatal(err)
		}
	}
	checkpoint := func(phase string) {
		t.Helper()
		id := store.records["github"].Build.ID
		if err := WriteSetup(ctx, p, "progress", BrowserProgress{Phase: phase, Execution: id, Release: release}, true); err != nil {
			t.Fatal(err)
		}
		api.executions[id].Status = types.ExecutionStatusSucceeded
	}
	start()
	for _, phase := range []ApprovalPending{AwaitingAppApproval, AwaitingRepositoryApproval} {
		checkpoint(string(phase))
		if phase == AwaitingAppApproval {
			request := strings.Repeat("b", 64)
			winnerID := strings.Replace(testInstallMachine, ":stateMachine:", ":execution:", 1) + ":github-" + request
			concurrent := &concurrentBuildStore{buildStore: store, winner: InstallationBuild{ID: winnerID, Request: request, Release: release, Phase: "github"}}
			if err := StartBrowserBuild(ctx, api, p, concurrent, release, "github"); err != nil {
				t.Fatal(err)
			}
			if api.executions[winnerID] == nil {
				t.Fatal("the losing submission did not start the winning execution")
			}
		} else {
			start()
		}
		start() // A repeat submission joins the running execution.
	}
	checkpoint("confirm_installation")
	start()
	if len(api.names) != 3 || len(api.executions) != 3 {
		t.Fatalf("wanted one execution per approval step: %v", api.names)
	}
}

func TestBrowserBuildAllowsOnlyTheInstallationWorkflow(t *testing.T) {
	for _, name := range []string{"MultiAgentReviewerInstaller", "MarBrowserInstaller", "UnrelatedWorkflow"} {
		t.Run(name, func(t *testing.T) {
			machine := "arn:aws:states:us-east-1:123456789012:stateMachine:" + name
			raw, _ := json.Marshal(machine)
			p := &memoryParameters{values: map[string]string{SetupPrefix + "workflow": string(raw)}}
			api := &buildAPI{executions: map[string]*sfn.DescribeExecutionOutput{}}
			err := StartBrowserBuild(context.Background(), api, p, &buildStore{records: map[string]SavedBuild{}}, strings.Repeat("a", 64), "github")
			if name != "MultiAgentReviewerInstaller" {
				if err == nil || len(api.names) != 0 {
					t.Fatalf("unrelated workflow accepted: %v", err)
				}
			} else if err != nil || len(api.names) != 1 {
				t.Fatalf("approved workflow could not start: %v", err)
			}
		})
	}
}

// Exercise the native workflow reader through HTTP with saved metadata that
// predates queued/manual work. The status page offers recovery based on
// workflow history and requires the operator to check the setup stack.
func TestBrowserRecoveryUsesNativeWorkflowHistory(t *testing.T) {
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	release := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, action string
		native       types.ExecutionStatus
		listErr      error
		steps        bool
		code         int
	}{
		{name: "queued bootstrap unseen by worker", native: types.ExecutionStatusRunning, action: "Do not start another execution", code: 200},
		{name: "manual renewal unseen by saved ARN", native: types.ExecutionStatusRunning, action: "Do not start another execution", code: 200},
		{name: "older active renewal despite newer completed work", native: types.ExecutionStatusRunning, action: "Do not start another execution", code: 200},
		{name: "failed bootstrap", native: types.ExecutionStatusFailed, action: "Check the setup stack in CloudFormation", steps: true, code: 200},
		{name: "successful workflow is not proof of stack success", native: types.ExecutionStatusSucceeded, action: "Check the setup stack in CloudFormation", steps: true, code: 200},
		{name: "removed workflow", listErr: &types.StateMachineDoesNotExist{}, action: "Retry installation", code: 200},
		{name: "history denied", listErr: errors.New("sensitive upstream history body"), action: "could not be checked", code: 503},
		{name: "unknown workflow state", native: types.ExecutionStatus("UNKNOWN"), action: "could not be checked", code: 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &connectSSM{values: map[string]string{}}
			prefix := strings.Replace(testInstallMachine, ":stateMachine:", ":execution:", 1) + ":"
			values := map[string]any{"workflow": testInstallMachine, "execution": prefix + "github-old", "progress": BrowserProgress{Phase: "connect_github", Release: release}, "attempt": BrowserAttempt{Expires: now.Unix()}}
			for key, value := range values {
				if err := WriteSetup(context.Background(), p, key, value, false); err != nil {
					t.Fatal(err)
				}
			}
			api := &buildAPI{executions: map[string]*sfn.DescribeExecutionOutput{prefix + "github-old": {ExecutionArn: aws.String(prefix + "github-old"), StartDate: aws.Time(now.Add(-time.Hour)), Status: types.ExecutionStatusSucceeded}}, listError: tc.listErr}
			if tc.native != "" {
				api.history = []types.ExecutionListItem{{ExecutionArn: aws.String(prefix + "manual-renewal"), StartDate: aws.Time(now.Add(-time.Minute)), Status: tc.native}}
			}
			if tc.name == "older active renewal despite newer completed work" {
				api.history[0].StartDate = aws.Time(now.Add(-2 * time.Hour))
			}
			store := &buildStore{records: map[string]SavedBuild{}}
			h := BrowserSetup{Parameters: p, Now: func() time.Time { return now }, Status: func(ctx context.Context) (BuildStatus, error) { return BrowserBuildStatus(ctx, api, p, store, release) }}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://customer.example/setup", nil))
			body := w.Body.String()
			if w.Code != tc.code || !strings.Contains(body, tc.action) || strings.Contains(body, "setup-link-renewal") != tc.steps {
				t.Fatalf("wrong recovery HTTP %d: %s", w.Code, body)
			}
			if tc.steps {
				_, after, _ := strings.Cut(body, `id="setup-status-title"`)
				status, _, _ := strings.Cut(after, "</section>")
				for _, condition := range []string{"CREATE_COMPLETE", "UPDATE_COMPLETE", "ROLLBACK_COMPLETE", "Retry installation"} {
					if !strings.Contains(status, condition) {
						t.Fatalf("status omits the immediate conditional recovery choice %q: %s", condition, status)
					}
				}
				if strings.Contains(status, "Renew access using the AWS steps below") {
					t.Fatal("workflow status produced unconditional renewal advice")
				}
			}
			if strings.Contains(body, "sensitive upstream") {
				t.Fatal("upstream error body exposed")
			}
		})
	}
}

func TestUnconfirmedBrowserStartReconcilesSameExecutionThroughHTTP(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	release := strings.Repeat("a", 64)
	token := strings.Repeat("s", 43)
	p := &connectSSM{values: map[string]string{managementconfig.OutputsParameter: `{"url":"https://customer.example"}`}}
	for key, value := range map[string]any{"workflow": testInstallMachine, "identity": BrowserIdentity{Release: release, Admin: managementconfig.User{ID: 77, Login: "admin", Type: "User"}}, "selection": Owner{ID: 42, Login: "org", Type: "Organization"}, "progress": BrowserProgress{Phase: "connecting_github", Release: release}, "attempt": BrowserAttempt{Digest: SetupDigest(token), Expires: now.Add(time.Hour).Unix()}} {
		if err := WriteSetup(ctx, p, key, value, false); err != nil {
			t.Fatal(err)
		}
	}
	api := &buildAPI{executions: map[string]*sfn.DescribeExecutionOutput{}, beforeAcceptance: true}
	store := &buildStore{records: map[string]SavedBuild{}}
	start := func(ctx context.Context) error { return StartBrowserBuild(ctx, api, p, store, release, "github") }
	if err := start(ctx); err == nil {
		t.Fatal("test did not leave an unconfirmed request")
	}
	h := BrowserSetup{Parameters: p, Now: func() time.Time { return now }, Start: start, Status: func(ctx context.Context) (BuildStatus, error) { return BrowserBuildStatus(ctx, api, p, store, release) }}
	const requestID = "setup-retry-request"
	get := httptest.NewRequest("GET", "https://customer.example/setup", nil)
	get = get.WithContext(logctx.With(get.Context(), logctx.HTTPRequestID, requestID))
	get.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
	view := httptest.NewRecorder()
	h.ServeHTTP(view, get)
	if view.Code != 200 || !strings.Contains(view.Body.String(), "Reconcile GitHub setup") || strings.Contains(view.Body.String(), "Installation work stopped") || !strings.Contains(view.Body.String(), "Support reference: "+requestID) {
		t.Fatalf("unconfirmed request lacks safe reconciliation: %s", view.Body.String())
	}
	logs := captureLogs(t)
	for _, want := range []struct{ result, reason string }{
		{"requested", ""},
		{"skipped", "workflow_running"},
	} {
		logs.Reset()
		post := httptest.NewRequest("POST", "https://customer.example/setup/owner", strings.NewReader("retry=yes"))
		post = post.WithContext(logctx.With(post.Context(), logctx.HTTPRequestID, requestID))
		post.Header.Set("Origin", "https://customer.example")
		post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		post.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
		result := httptest.NewRecorder()
		h.ServeHTTP(result, post)
		if result.Code != 303 || result.Header().Get("Location") != "/setup" || len(api.executions) != 1 || len(api.names) != 2 || api.names[0] != api.names[1] || api.inputs[0] != api.inputs[1] {
			t.Fatalf("%s reconciliation changed the redirect or immutable execution: HTTP %d, names %v", want.result, result.Code, api.names)
		}
		r := onlyRecord(t, logs, "browser_setup_resume_requested", token)
		if r["level"] != "INFO" || r["http_request_id"] != requestID || r["phase"] != "connecting_github" || r["result"] != want.result {
			t.Fatalf("wrong resume record: %v", r)
		}
		reason, hasReason := r["reason"]
		if hasReason != (want.reason != "") || hasReason && reason != want.reason {
			t.Fatalf("wrong resume reason: %v", r)
		}
	}
}

// Finish setup's estimate is measured from AWS's start of the running
// execution: a reload keeps it, a retry starts over, and it is never shown for
// a stopped or completed run.
func TestFinishSetupEstimateFollowsTheRunningExecution(t *testing.T) {
	now := time.Date(2026, 10, 23, 13, 0, 0, 0, time.UTC)
	release, token := strings.Repeat("a", 64), strings.Repeat("s", 43)
	prefix := strings.Replace(testInstallMachine, ":stateMachine:", ":execution:", 1) + ":"
	p := &connectSSM{values: map[string]string{managementconfig.OutputsParameter: `{"url":"https://customer.example"}`}}
	for key, value := range map[string]any{
		"workflow":  testInstallMachine,
		"identity":  BrowserIdentity{Admin: managementconfig.User{ID: 77, Login: "admin", Type: "User"}, Release: release},
		"attempt":   BrowserAttempt{Digest: SetupDigest(token), Expires: now.Add(24 * time.Hour).Unix()},
		"selection": Owner{ID: 42, Login: "example-org", Type: "Organization"},
		"complete":  release,
		"progress":  BrowserProgress{Phase: "failed", Execution: prefix + "complete-1", Release: release, Message: "Installation stopped."},
	} {
		if err := WriteSetup(context.Background(), p, key, value, true); err != nil {
			t.Fatal(err)
		}
	}
	api := &buildAPI{executions: map[string]*sfn.DescribeExecutionOutput{
		prefix + "complete-1": {ExecutionArn: aws.String(prefix + "complete-1"), StartDate: aws.Time(now.Add(-time.Hour)), Status: types.ExecutionStatusFailed},
	}}
	store := &buildStore{records: map[string]SavedBuild{}}
	clock := now
	h := BrowserSetup{Parameters: p, Now: func() time.Time { return clock }, Status: func(ctx context.Context) (BuildStatus, error) { return BrowserBuildStatus(ctx, api, p, store, release) }}
	get := func() string {
		r := httptest.NewRequest(http.MethodGet, "https://customer.example/setup", nil)
		r.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("setup page HTTP %d: %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	if body := get(); !strings.Contains(body, "Setup needs attention") || strings.Contains(body, `id="finish-estimate"`) {
		t.Fatalf("stopped Finish setup showed an estimate: %s", body)
	}
	retryStart := now.Add(-2 * time.Minute)
	api.executions[prefix+"complete-2"] = &sfn.DescribeExecutionOutput{ExecutionArn: aws.String(prefix + "complete-2"), StartDate: aws.Time(retryStart), Status: types.ExecutionStatusRunning}
	estimate := func(body string) string {
		_, after, found := strings.Cut(body, `<div class="journey-wait" id="finish-estimate"`)
		if !found || !strings.Contains(body, "Finishing setup in AWS.") {
			t.Fatalf("running Finish setup has no estimate: %s", body)
		}
		block, _, _ := strings.Cut(after, "</div></div>")
		return block
	}
	block := estimate(get())
	for _, want := range []string{fmt.Sprintf(`data-started="%d"`, retryStart.UnixMilli()), fmt.Sprintf(`data-server-time="%d"`, now.UnixMilli()), `data-measured="540"`, "Usually about 9–14 minutes", "Time estimate only"} {
		if !strings.Contains(block, want) {
			t.Fatalf("retry estimate lacks %q (not from the retry's AWS start?): %s", want, block)
		}
	}
	// A later reload past the 810-second budget keeps the same start and says
	// so, without claiming completion.
	clock = retryStart.Add(811 * time.Second)
	block = estimate(get())
	if !strings.Contains(block, fmt.Sprintf(`data-started="%d"`, retryStart.UnixMilli())) || !strings.Contains(block, "Taking longer than estimated · Still checking AWS") || strings.Contains(block, "Usually about") {
		t.Fatalf("overrun estimate after reload: %s", block)
	}
	api.executions[prefix+"complete-2"].Status = types.ExecutionStatusSucceeded
	if err := WriteSetup(context.Background(), p, "progress", BrowserProgress{Phase: "complete", Execution: prefix + "complete-2", Release: release}, true); err != nil {
		t.Fatal(err)
	}
	if body := get(); !strings.Contains(body, "Your AWS resources are ready.") || strings.Contains(body, `id="finish-estimate"`) || strings.Contains(body, "spinner") {
		t.Fatalf("completed setup kept an estimate: %s", body)
	}
}

func setupInstallation(t *testing.T, api *buildAPI, values map[string]any) (Installation, *connectSSM, *buildStore) {
	t.Helper()
	p, store := &connectSSM{values: map[string]string{}}, &buildStore{records: map[string]SavedBuild{}}
	for key, value := range values {
		if err := WriteSetup(context.Background(), p, key, value, true); err != nil {
			t.Fatal(err)
		}
	}
	return Installation{Parameters: p, Workflow: api, Builds: store}, p, store
}

func TestInstallationCompletionOutlivesInstallerHistory(t *testing.T) {
	release := strings.Repeat("a", 64)
	execution := strings.Replace(testInstallMachine, ":stateMachine:", ":execution:", 1) + ":complete-1"
	unavailable := errors.New("service unavailable")
	for _, tc := range []struct {
		name, phase string
		status      types.ExecutionStatus
		listError   error
		unconfirmed bool
		want        bool
		err         error
	}{
		{name: "setup progress is missing", err: ErrInstallationProgressMissing},
		{name: "succeeded with completed record", phase: "complete", status: types.ExecutionStatusSucceeded, want: true},
		{name: "closed history expired", phase: "complete", want: true},
		{name: "installer workflow removed", phase: "complete", listError: &types.StateMachineDoesNotExist{}, want: true},
		{name: "newer installer work running", phase: "complete", status: types.ExecutionStatusRunning},
		{name: "newer start unconfirmed", phase: "complete", unconfirmed: true},
		{name: "newer installer attempt failed", phase: "complete", status: types.ExecutionStatusFailed},
		{name: "expired history before completion", phase: "github"},
		{name: "workflow status unreadable", phase: "complete", listError: unavailable, err: unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &buildAPI{executions: map[string]*sfn.DescribeExecutionOutput{}, listError: tc.listError}
			if tc.status != "" {
				api.history = []types.ExecutionListItem{{ExecutionArn: aws.String(execution), StartDate: aws.Time(time.Now()), Status: tc.status}}
			}
			values := map[string]any{"workflow": testInstallMachine, "identity": BrowserIdentity{Release: release}}
			if tc.phase != "" {
				values["progress"] = BrowserProgress{Phase: tc.phase, Message: "Progress message"}
			}
			installation, _, store := setupInstallation(t, api, values)
			if tc.unconfirmed {
				store.records["complete"] = SavedBuild{Build: &InstallationBuild{ID: execution, Release: release, Phase: "complete", Requested: time.Now().Unix()}}
			}
			got, message, err := installation.Complete(context.Background())
			if got != tc.want || !errors.Is(err, tc.err) || err == nil && message != "Progress message" {
				t.Fatalf("complete=%v message=%q err=%v", got, message, err)
			}
		})
	}
}

func TestFinishRequiresTheApprovedOwnerAndConnectedRelease(t *testing.T) {
	release := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, connected string
		owner           int64
		starts          int
	}{
		{"approved", release, 77, 1},
		{"another owner", release, 78, 0},
		{"another release connected", strings.Repeat("b", 64), 77, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &buildAPI{executions: map[string]*sfn.DescribeExecutionOutput{}}
			installation, p, _ := setupInstallation(t, api, map[string]any{"workflow": testInstallMachine, "identity": BrowserIdentity{Release: release, Admin: managementconfig.User{ID: 77}}, "github-connected": tc.connected})
			p.values[managementconfig.OutputsParameter] = `{"url":"https://customer.example"}`
			p.values[managementconfig.ConfigParameter] = fmt.Sprintf(`{"client_id":"id","client_secret":"secret","owner":{"id":%d,"login":"admin","type":"User"},"generation":%q}`, tc.owner, strings.Repeat("g", 43))
			err := installation.Finish(context.Background())
			if (err == nil) != (tc.starts == 1) || len(api.names) != tc.starts || (p.values[SetupPrefix+"complete"] != "") != (tc.starts == 1) {
				t.Fatalf("err=%v starts=%v confirmation=%q", err, api.names, p.values[SetupPrefix+"complete"])
			}
		})
	}
}
