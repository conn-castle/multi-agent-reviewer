package hosted

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/authhandoff"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

type fakeECS struct {
	onRun    func(*ecs.RunTaskInput)
	onStop   func(*ecs.StopTaskInput)
	run      *ecs.RunTaskOutput
	runErr   error
	status   string
	exitCode *int32
	taskArns []string
	stopped  []string
	stopErr  error
	stopCode ecstypes.TaskStopCode
	// describeErr fails every DescribeTasks call.
	describeErr error
	onDescribe  func(context.Context)
	// described counts DescribeTasks calls, so tests can order observation
	// against other callbacks.
	described int
}

func (f *fakeECS) RunTask(_ context.Context, in *ecs.RunTaskInput, _ ...func(*ecs.Options)) (*ecs.RunTaskOutput, error) {
	if f.onRun != nil {
		f.onRun(in)
	}
	if f.runErr != nil {
		return nil, f.runErr
	}
	return f.run, nil
}

func TestAuthenticateSuccess(t *testing.T) {
	for _, provider := range []string{reviewer.Codex, reviewer.Grok, reviewer.Antigravity, "already-authenticated"} {
		t.Run(provider, func(t *testing.T) {
			noCheckpoint := provider == "already-authenticated"
			if noCheckpoint {
				provider = reviewer.Codex
			}
			store := &hostedSSM{values: map[string]string{}}
			var output strings.Builder
			api := &fakeECS{status: "STOPPED", exitCode: aws.Int32(0), run: &ecs.RunTaskOutput{Tasks: []ecstypes.Task{{TaskArn: aws.String("arn:task")}}}}
			api.onRun = func(in *ecs.RunTaskInput) {
				var req struct {
					Provider   string `json:"provider"`
					AttemptID  string `json:"attempt_id"`
					HandoffID  string `json:"handoff_id"`
					Checkpoint string `json:"checkpoint_parameter"`
					Response   string `json:"response_parameter"`
				}
				if err := json.Unmarshal([]byte(aws.ToString(in.Overrides.ContainerOverrides[0].Environment[0].Value)), &req); err != nil {
					t.Fatal(err)
				}
				if noCheckpoint {
					return
				}
				h, err := authhandoff.New(store, authhandoff.Binding{Provider: req.Provider, AttemptID: req.AttemptID, HandoffID: req.HandoffID, CheckpointParameter: req.Checkpoint, ResponseParameter: req.Response})
				if err != nil {
					t.Fatal(err)
				}
				shape := "browser-device-approval"
				if provider == reviewer.Antigravity {
					shape = "authorization-code"
				}
				if err := h.Publish(context.Background(), authhandoff.Checkpoint{Type: "device_code", URL: "https://example.test/login", Code: "TEST-CODE", ResponseShape: shape}); err != nil {
					t.Fatal(err)
				}
			}
			outputs := testAuthOutputs()
			outputs.Auth[provider] = outputs.Auth[reviewer.Codex]
			err := Authenticate(context.Background(), AuthOptions{Provider: provider, Stdout: &output, ResponseReader: io.NopCloser(strings.NewReader("test-response\n"))}, Clients{Barrier: openAdmission{}, SFN: &fakeSFN{}, ECS: api, SSM: store}, outputs)
			if err != nil {
				t.Fatal(err)
			}
			if !noCheckpoint && (!strings.Contains(output.String(), "https://example.test/login") || !strings.Contains(output.String(), "TEST-CODE")) {
				t.Fatalf("missing login instructions: %s", output.String())
			}
			if len(store.values) != 0 {
				t.Fatal("handoff was not cleaned up")
			}
			if len(api.stopped) != 0 {
				t.Fatal("successful task was aborted")
			}
		})
	}
}

func (f *fakeECS) StopTask(_ context.Context, in *ecs.StopTaskInput, _ ...func(*ecs.Options)) (*ecs.StopTaskOutput, error) {
	if f.onStop != nil {
		f.onStop(in)
	}
	if f.stopErr != nil {
		return nil, f.stopErr
	}
	f.stopped = append(f.stopped, aws.ToString(in.Task))
	f.status = "STOPPED"
	return &ecs.StopTaskOutput{}, nil
}

func (f *fakeECS) ListTasks(context.Context, *ecs.ListTasksInput, ...func(*ecs.Options)) (*ecs.ListTasksOutput, error) {
	return &ecs.ListTasksOutput{TaskArns: f.taskArns}, nil
}

func (f *fakeECS) DescribeTasks(ctx context.Context, _ *ecs.DescribeTasksInput, _ ...func(*ecs.Options)) (*ecs.DescribeTasksOutput, error) {
	f.described++
	if f.onDescribe != nil {
		f.onDescribe(ctx)
	}
	if f.describeErr != nil {
		return nil, f.describeErr
	}
	code := f.exitCode
	status := f.status
	if status == "" {
		status = "RUNNING"
	}
	return &ecs.DescribeTasksOutput{Tasks: []ecstypes.Task{{
		LastStatus: aws.String(status),
		StopCode:   f.stopCode,
		Containers: []ecstypes.Container{{ExitCode: code}},
	}}}, nil
}

type hostedSSM struct {
	mu        sync.Mutex
	values    map[string]string
	deleteErr error
	getAll    string
}

func (f *hostedSSM) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getAll != "" {
		return &ssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{Value: aws.String(f.getAll)}}, nil
	}
	value, ok := f.values[aws.ToString(in.Name)]
	if !ok {
		return nil, &ssmtypes.ParameterNotFound{}
	}
	return &ssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{Value: aws.String(value)}}, nil
}

func (f *hostedSSM) PutParameter(_ context.Context, in *ssm.PutParameterInput, _ ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.values == nil {
		f.values = map[string]string{}
	}
	f.values[aws.ToString(in.Name)] = aws.ToString(in.Value)
	return &ssm.PutParameterOutput{}, nil
}

func (f *hostedSSM) DeleteParameter(_ context.Context, in *ssm.DeleteParameterInput, _ ...func(*ssm.Options)) (*ssm.DeleteParameterOutput, error) {
	if f.deleteErr != nil {
		return nil, f.deleteErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.values, aws.ToString(in.Name))
	return &ssm.DeleteParameterOutput{}, nil
}

func testAuthOutputs() Outputs {
	return Outputs{
		StateMachineArn:   "arn:aws:states:us-east-1:1:stateMachine:review",
		ClusterName:       "cluster",
		Bucket:            "mar-dev-bucket",
		AuthHandoffPrefix: "/p",
		LifecycleTable:    "lifecycle",
		Auth: map[string]AuthTask{
			reviewer.Codex: {TaskDefinition: "arn:td", Subnets: []string{"subnet-1"}, SecurityGroups: []string{"sg-1"}},
		},
	}
}

func TestTaskARNFromRunRejectsFailuresAndEmptyARN(t *testing.T) {
	if _, err := taskARNFromRun(&ecs.RunTaskOutput{Failures: []ecstypes.Failure{{Reason: aws.String("secret")}}}); err == nil {
		t.Fatal("nonempty Failures was accepted")
	}
	if _, err := taskARNFromRun(&ecs.RunTaskOutput{Tasks: []ecstypes.Task{{TaskArn: aws.String("")}}}); err == nil {
		t.Fatal("empty task ARN was accepted")
	}
	if _, err := taskARNFromRun(nil); err == nil {
		t.Fatal("nil run was accepted")
	}
}

func TestReadResponseLineDoesNotWaitForEOF(t *testing.T) {
	got, err := readResponseLine(strings.NewReader("one-line-code\nignored-second-line\n"), 4096)
	if err != nil || got != "one-line-code" {
		t.Fatalf("got=%q err=%v", got, err)
	}
}

func TestReadResponseLineRejectsOversizedLine(t *testing.T) {
	if _, err := readResponseLine(strings.NewReader(strings.Repeat("x", maxAuthResponseBytes+100_000)), maxAuthResponseBytes); err == nil {
		t.Fatal("oversized authorization response was accepted")
	}
}

func TestInspectAuthTaskTreatsMissingExitCodeAsFailure(t *testing.T) {
	state, err := inspectAuthTask(context.Background(), &fakeECS{status: "STOPPED"}, "cluster", "arn:task")
	if err != nil || !state.stopped || !state.failed {
		t.Fatalf("state=%+v err=%v", state, err)
	}
	zero := int32(0)
	state, err = inspectAuthTask(context.Background(), &fakeECS{status: "STOPPED", exitCode: &zero}, "cluster", "arn:task")
	if err != nil || !state.stopped || state.failed {
		t.Fatalf("zero exit state=%+v err=%v", state, err)
	}
}

func TestObserveAuthFailsWhenTaskStopsEarly(t *testing.T) {
	ssm := &hostedSSM{values: map[string]string{}}
	handoff, err := authhandoff.New(ssm, authhandoff.Binding{
		Provider:            "codex",
		AttemptID:           "codexattempt0001",
		HandoffID:           "0123456789abcdef0123456789abcdef",
		CheckpointParameter: "/p/checkpoint",
	})
	if err != nil {
		t.Fatal(err)
	}
	code := int32(1)
	err = observeAuth(context.Background(), handoff, AuthOptions{Stdout: io.Discard}, "arn:task", Clients{ECS: &fakeECS{status: "STOPPED", exitCode: &code}}, "cluster")
	if err == nil || !strings.Contains(err.Error(), "failed") {
		t.Fatalf("err=%v", err)
	}
}

func TestAuthenticateRejectsRunningAuthTask(t *testing.T) {
	err := Authenticate(context.Background(), AuthOptions{Provider: reviewer.Codex, Stdout: io.Discard}, Clients{
		Barrier: openAdmission{},
		SFN:     &fakeSFN{},
		ECS:     &fakeECS{taskArns: []string{"arn:running-auth"}},
		SSM:     &hostedSSM{values: map[string]string{}},
	}, testAuthOutputs())
	if err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("err=%v", err)
	}
}

func TestAuthenticateRejectsRunTaskFailures(t *testing.T) {
	err := Authenticate(context.Background(), AuthOptions{Provider: reviewer.Codex, Stdout: io.Discard}, Clients{
		Barrier: openAdmission{},
		SFN:     &fakeSFN{},
		ECS:     &fakeECS{run: &ecs.RunTaskOutput{Failures: []ecstypes.Failure{{Reason: aws.String("secret")}}}},
		SSM:     &hostedSSM{values: map[string]string{}},
	}, testAuthOutputs())
	if err == nil || !strings.Contains(err.Error(), "could not be started") {
		t.Fatalf("err=%v", err)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("leaked failure reason: %v", err)
	}
}

func TestAuthenticateDoesNotIgnoreCleanupFailure(t *testing.T) {
	ssm := &hostedSSM{
		getAll:    `{"kind":"checkpoint","provider":"other","attempt_id":"codexattempt0001","handoff_id":"0123456789abcdef0123456789abcdef","checkpoint":{"type":"device_code","url":"https://example.test","code":"ABCD","response_shape":"browser-device-approval"}}`,
		deleteErr: errors.New("access denied"),
	}
	err := Authenticate(context.Background(), AuthOptions{Provider: reviewer.Codex, Stdout: io.Discard}, Clients{
		Barrier: openAdmission{},
		SFN:     &fakeSFN{},
		ECS: &fakeECS{
			run:    &ecs.RunTaskOutput{Tasks: []ecstypes.Task{{TaskArn: aws.String("arn:task")}}},
			status: "RUNNING",
		},
		SSM: ssm,
	}, testAuthOutputs())
	if err == nil || !strings.Contains(err.Error(), "deleted") {
		t.Fatalf("cleanup failure was ignored: %v", err)
	}
	if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "ABCD") {
		t.Fatalf("leaked handoff: %v", err)
	}
	// The primary cause leads the authored detail and stays in the chain; the
	// cleanup failure is appended, not substituted.
	detail := reviewer.FailureMessage(err)
	if !strings.HasPrefix(detail, "authentication handoff is invalid; cleanup also failed: ") || !errors.Is(err, authhandoff.ErrInvalid) {
		t.Fatalf("detail=%q err=%v", detail, err)
	}
}

func TestObserveAuthHonorsCallerContext(t *testing.T) {
	ssm := &hostedSSM{values: map[string]string{}}
	handoff, err := authhandoff.New(ssm, authhandoff.Binding{
		Provider:            "codex",
		AttemptID:           "codexattempt0001",
		HandoffID:           "0123456789abcdef0123456789abcdef",
		CheckpointParameter: "/p/checkpoint",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err = observeAuth(ctx, handoff, AuthOptions{Stdout: io.Discard}, "arn:task", Clients{ECS: &fakeECS{status: "RUNNING"}}, "cluster")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v", err)
	}
}

func TestAuthenticateCancellationWhileAwaitingResponseStopsTask(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(logctx.New(&logs, "reviewer"))
	defer slog.SetDefault(old)
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	store := &hostedSSM{values: map[string]string{}}
	// A valid ARN for a long cluster name exceeds the 128-byte token screen.
	taskARN := "arn:aws:ecs:us-east-1:123456789012:task/" + strings.Repeat("c", 200) + "/0123456789abcdef0123456789abcdef"
	api := &fakeECS{status: "RUNNING", run: &ecs.RunTaskOutput{Tasks: []ecstypes.Task{{TaskArn: aws.String(taskARN)}}}}
	api.onStop = func(in *ecs.StopTaskInput) {
		var stops []map[string]any
		for _, line := range logctxtest.Lines(t, logs.Bytes()) {
			if line["msg"] == "stop_requested" {
				stops = append(stops, line)
			}
		}
		if aws.ToString(in.Reason) != "hosted authentication aborted" || len(stops) != 1 ||
			stops[0]["reason"] != "sign_in_ended" || stops[0]["target"] != "task" ||
			stops[0]["level"] != "WARN" || aws.ToString(in.Task) != taskARN || stops[0]["target_task_arn"] != taskARN ||
			stops[0]["output_saved"] != nil || stops[0]["provider"] != "antigravity" {
			t.Fatalf("StopTask called with %v, logs=%v", in, stops)
		}
	}
	api.onRun = func(in *ecs.RunTaskInput) {
		var req struct {
			Provider   string `json:"provider"`
			AttemptID  string `json:"attempt_id"`
			HandoffID  string `json:"handoff_id"`
			Checkpoint string `json:"checkpoint_parameter"`
			Response   string `json:"response_parameter"`
		}
		if err := json.Unmarshal([]byte(aws.ToString(in.Overrides.ContainerOverrides[0].Environment[0].Value)), &req); err != nil {
			t.Fatal(err)
		}
		h, err := authhandoff.New(store, authhandoff.Binding{Provider: req.Provider, AttemptID: req.AttemptID, HandoffID: req.HandoffID, CheckpointParameter: req.Checkpoint, ResponseParameter: req.Response})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Publish(context.Background(), authhandoff.Checkpoint{Type: "oauth_url", URL: "https://example.test/login", ResponseShape: "authorization-code"}); err != nil {
			t.Fatal(err)
		}
	}
	outputs := testAuthOutputs()
	outputs.Auth[reviewer.Antigravity] = outputs.Auth[reviewer.Codex]
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	// No input is ever written. Authentication must return on cancellation,
	// stop its running task, and remove the checkpoint without requiring EOF.
	err := Authenticate(ctx, AuthOptions{Provider: reviewer.Antigravity, Stdout: io.Discard, ResponseReader: reader}, Clients{Barrier: openAdmission{}, SFN: &fakeSFN{}, ECS: api, SSM: store}, outputs)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v", err)
	}
	if len(api.stopped) != 1 || api.stopped[0] != taskARN {
		t.Fatalf("task not stopped: %v", api.stopped)
	}
	if len(store.values) != 0 {
		t.Fatal("handoff not cleaned up")
	}
}

func TestAuthenticateStopsTaskWhenObservationFails(t *testing.T) {
	ecsAPI := &fakeECS{
		run:    &ecs.RunTaskOutput{Tasks: []ecstypes.Task{{TaskArn: aws.String("arn:task")}}},
		status: "RUNNING",
	}
	ssm := &hostedSSM{
		values: map[string]string{"/p/response": "leftover"},
		getAll: `{"kind":"checkpoint","provider":"other","attempt_id":"codexattempt0001","handoff_id":"0123456789abcdef0123456789abcdef","checkpoint":{"type":"device_code","url":"https://example.test","code":"ABCD","response_shape":"browser-device-approval"}}`,
	}
	err := Authenticate(context.Background(), AuthOptions{Provider: reviewer.Codex, Stdout: io.Discard}, Clients{
		Barrier: openAdmission{},
		SFN:     &fakeSFN{},
		ECS:     ecsAPI,
		SSM:     ssm,
	}, testAuthOutputs())
	if err == nil {
		t.Fatal("observation failure was ignored")
	}
	if len(ecsAPI.stopped) != 1 || ecsAPI.stopped[0] != "arn:task" {
		t.Fatalf("task was not stopped: %#v", ecsAPI.stopped)
	}
}

func TestObserveAuthCleansUpOnFailure(t *testing.T) {
	ssm := &hostedSSM{values: map[string]string{
		"/p/checkpoint": `{"kind":"checkpoint","provider":"other","attempt_id":"codexattempt0001","handoff_id":"0123456789abcdef0123456789abcdef","checkpoint":{"type":"device_code","url":"https://example.test","code":"ABCD","response_shape":"browser-device-approval"}}`,
		"/p/response":   "leftover",
	}}
	handoff, err := authhandoff.New(ssm, authhandoff.Binding{
		Provider:            "codex",
		AttemptID:           "codexattempt0001",
		HandoffID:           "0123456789abcdef0123456789abcdef",
		CheckpointParameter: "/p/checkpoint",
		ResponseParameter:   "/p/response",
	})
	if err != nil {
		t.Fatal(err)
	}
	observeErr := observeAuth(context.Background(), handoff, AuthOptions{Stdout: io.Discard}, "arn:task", Clients{ECS: &fakeECS{status: "RUNNING"}}, "cluster")
	if observeErr == nil {
		t.Fatal("wrong binding was accepted")
	}
	if err := handoff.Cleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(ssm.values) != 0 {
		t.Fatalf("leftover %#v", ssm.values)
	}
}

type recordingSSM struct {
	hostedSSM
	puts []*ssm.PutParameterInput
}

func (f *recordingSSM) PutParameter(ctx context.Context, in *ssm.PutParameterInput, opts ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	f.puts = append(f.puts, in)
	return f.hostedSSM.PutParameter(ctx, in, opts...)
}

func TestAuthenticateClaudeStoresOnlyAValidSetupToken(t *testing.T) {
	outputs := testAuthOutputs()
	outputs.ClaudeSetupTokenParameter = "/multi-agent-reviewer/claude/setup-token"
	valid := "sk-ant-oat01-" + strings.Repeat("a", 40)
	store := &recordingSSM{hostedSSM: hostedSSM{values: map[string]string{}}}
	if err := Authenticate(context.Background(), AuthOptions{Provider: reviewer.Claude, SetupToken: valid + "\n"}, Clients{SSM: store}, outputs); err != nil {
		t.Fatal(err)
	}
	if len(store.puts) != 1 {
		t.Fatalf("puts=%d", len(store.puts))
	}
	put := store.puts[0]
	if aws.ToString(put.Name) != outputs.ClaudeSetupTokenParameter || aws.ToString(put.Value) != valid || put.Type != ssmtypes.ParameterTypeSecureString || !aws.ToBool(put.Overwrite) {
		t.Fatalf("unexpected write: name=%s type=%s overwrite=%v", aws.ToString(put.Name), put.Type, aws.ToBool(put.Overwrite))
	}
	for _, token := range []string{"not-a-token", "sk-ant-oat01-short", "sk-ant-api03-" + strings.Repeat("a", 40), valid + "!"} {
		store := &recordingSSM{hostedSSM: hostedSSM{values: map[string]string{}}}
		err := Authenticate(context.Background(), AuthOptions{Provider: reviewer.Claude, SetupToken: token}, Clients{SSM: store}, outputs)
		if err == nil || err.Error() != "the Claude setup token is invalid" {
			t.Fatalf("token %q: err=%v", token, err)
		}
		if len(store.puts) != 0 {
			t.Fatalf("malformed token %q replaced the stored credential", token)
		}
	}
}

func TestAuthenticateClaudeStoreFailureExposesCodeNotSDKText(t *testing.T) {
	outputs := testAuthOutputs()
	outputs.ClaudeSetupTokenParameter = "/multi-agent-reviewer/claude/setup-token"
	denied := &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "sensitive SDK text"}
	err := Authenticate(context.Background(), AuthOptions{Provider: reviewer.Claude, SetupToken: "sk-ant-oat01-" + strings.Repeat("a", 40)}, Clients{SSM: &failingPutSSM{err: denied}}, outputs)
	detail, ok := artifacts.ServiceDetails(err)
	if !ok || detail.Operation != "PutParameter" || detail.Code != "AccessDeniedException" || !errors.Is(err, denied) {
		t.Fatalf("detail=%+v err=%v", detail, err)
	}
	if !strings.HasPrefix(err.Error(), "the Claude setup token could not be stored: ") || !strings.Contains(err.Error(), "code=AccessDeniedException") || strings.Contains(err.Error(), "sensitive SDK text") {
		t.Fatalf("err=%v", err)
	}
}

type failingPutSSM struct {
	hostedSSM
	err error
}

func (f *failingPutSSM) PutParameter(context.Context, *ssm.PutParameterInput, ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	return nil, f.err
}

func TestAuthenticateReportsAttemptAndTaskBeforeObserving(t *testing.T) {
	var attempt, task string
	api := &fakeECS{status: "STOPPED", exitCode: aws.Int32(0), run: &ecs.RunTaskOutput{Tasks: []ecstypes.Task{{TaskArn: aws.String("arn:aws:ecs:us-east-1:1:task/cluster/abc")}}}}
	var sentAttempt string
	api.onRun = func(in *ecs.RunTaskInput) {
		var req struct {
			AttemptID string `json:"attempt_id"`
		}
		if err := json.Unmarshal([]byte(aws.ToString(in.Overrides.ContainerOverrides[0].Environment[0].Value)), &req); err != nil {
			t.Fatal(err)
		}
		sentAttempt = req.AttemptID
	}
	calls := 0
	err := Authenticate(context.Background(), AuthOptions{Provider: reviewer.Codex, Stdout: io.Discard, Progress: func(attemptID, taskARN string) {
		calls++
		attempt, task = attemptID, taskARN
		if api.described != 0 {
			t.Error("progress was reported after observation began")
		}
	}}, Clients{Barrier: openAdmission{}, ECS: api, SSM: &hostedSSM{values: map[string]string{}}}, testAuthOutputs())
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || attempt == "" || attempt != sentAttempt || task != "arn:aws:ecs:us-east-1:1:task/cluster/abc" {
		t.Fatalf("calls=%d attempt=%q sent=%q task=%q", calls, attempt, sentAttempt, task)
	}
}

func TestAuthenticateTaskFailureNamesExitAndStopCode(t *testing.T) {
	for _, test := range []struct {
		name     string
		exitCode *int32
		stopCode ecstypes.TaskStopCode
		want     string
	}{
		{"native exit", aws.Int32(1), ecstypes.TaskStopCodeEssentialContainerExited, "hosted auth task failed (exit code 1, stop code EssentialContainerExited)"},
		{"never started", nil, ecstypes.TaskStopCodeTaskFailedToStart, "hosted auth task failed (exit code unavailable, stop code TaskFailedToStart)"},
		{"unknown stop code", aws.Int32(137), ecstypes.TaskStopCode("free text from AWS"), "hosted auth task failed (exit code 137, stop code unavailable)"},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := &fakeECS{status: "STOPPED", exitCode: test.exitCode, stopCode: test.stopCode, run: &ecs.RunTaskOutput{Tasks: []ecstypes.Task{{TaskArn: aws.String("arn:task")}}}}
			err := Authenticate(context.Background(), AuthOptions{Provider: reviewer.Codex, Stdout: io.Discard}, Clients{Barrier: openAdmission{}, ECS: api, SSM: &hostedSSM{values: map[string]string{}}}, testAuthOutputs())
			if err == nil || err.Error() != test.want {
				t.Fatalf("err=%v want %q", err, test.want)
			}
		})
	}
}

func TestAuthenticateRunTaskFailureExposesCodeNotSDKText(t *testing.T) {
	throttled := &smithy.GenericAPIError{Code: "ThrottlingException", Message: "sensitive SDK text"}
	err := Authenticate(context.Background(), AuthOptions{Provider: reviewer.Codex, Stdout: io.Discard}, Clients{
		Barrier: openAdmission{},
		ECS:     &fakeECS{runErr: throttled},
		SSM:     &hostedSSM{values: map[string]string{}},
	}, testAuthOutputs())
	detail, ok := artifacts.ServiceDetails(err)
	if !ok || detail.Service != "ECS" || detail.Operation != "RunTask" || detail.Code != "ThrottlingException" || !errors.Is(err, throttled) {
		t.Fatalf("detail=%+v err=%v", detail, err)
	}
	if !strings.HasPrefix(err.Error(), "hosted auth task could not be started: ") || strings.Contains(err.Error(), "sensitive SDK text") {
		t.Fatalf("err=%v", err)
	}
	// The whole authored line, not only the storage diagnosis, reaches logs.
	if detail := reviewer.FailureMessage(err); detail != err.Error() || !strings.Contains(detail, "code=ThrottlingException") {
		t.Fatalf("detail=%q", detail)
	}
}

func TestAuthenticateDescribeFailureExposesCodeAndStopsTask(t *testing.T) {
	throttled := &smithy.GenericAPIError{Code: "ThrottlingException", Message: "sensitive SDK text"}
	api := &fakeECS{describeErr: throttled, run: &ecs.RunTaskOutput{Tasks: []ecstypes.Task{{TaskArn: aws.String("arn:task")}}}}
	err := Authenticate(context.Background(), AuthOptions{Provider: reviewer.Codex, Stdout: io.Discard}, Clients{Barrier: openAdmission{}, ECS: api, SSM: &hostedSSM{values: map[string]string{}}}, testAuthOutputs())
	detail, ok := artifacts.ServiceDetails(err)
	if !ok || detail.Service != "ECS" || detail.Operation != "DescribeTasks" || detail.Code != "ThrottlingException" || !errors.Is(err, throttled) {
		t.Fatalf("detail=%+v err=%v", detail, err)
	}
	if !strings.HasPrefix(err.Error(), "hosted auth task could not be described: ") || strings.Contains(err.Error(), "sensitive SDK text") {
		t.Fatalf("err=%v", err)
	}
	if len(api.stopped) != 1 || api.stopped[0] != "arn:task" {
		t.Fatalf("unobservable task was not stopped: %v", api.stopped)
	}
}

// A DescribeTasks call cut short by the auth deadline or an interrupt is
// reported as that end, not as an ECS service failure.
func TestAuthenticateReportsDeadlineDuringDescribeAsDeadline(t *testing.T) {
	for name, tc := range map[string]struct {
		ctx       func() (context.Context, context.CancelFunc)
		interrupt bool
		detail    string
		is        error
	}{
		"deadline": {
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), time.Second)
			},
			detail: "hosted authentication did not complete within 15m0s",
			is:     context.DeadlineExceeded,
		},
		"interrupt": {
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithCancel(context.Background())
			},
			detail:    "hosted authentication was interrupted",
			is:        context.Canceled,
			interrupt: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := tc.ctx()
			defer cancel()
			// The SDK surfaces a cancelled request as a transport error.
			api := &fakeECS{describeErr: errors.New("request canceled"), run: &ecs.RunTaskOutput{Tasks: []ecstypes.Task{{TaskArn: aws.String("arn:task")}}}}
			api.onDescribe = func(ctx context.Context) {
				if tc.interrupt {
					cancel()
				}
				<-ctx.Done()
			}
			err := Authenticate(ctx, AuthOptions{Provider: reviewer.Codex, Stdout: io.Discard}, Clients{Barrier: openAdmission{}, ECS: api, SSM: &hostedSSM{values: map[string]string{}}}, testAuthOutputs())
			if !errors.Is(err, tc.is) || reviewer.FailureMessage(err) != tc.detail {
				t.Fatalf("detail=%q err=%v", reviewer.FailureMessage(err), err)
			}
			if len(api.stopped) != 1 {
				t.Fatalf("task not stopped: %v", api.stopped)
			}
		})
	}
}

func TestStopAuthTaskLogsOnlyAnActionAndScreensTargetIdentity(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(logctx.New(&logs, "reviewer"))
	defer slog.SetDefault(old)
	const unsafeARN = "PRIVATE free-form task text"
	const taskARN = "arn:aws:ecs:us-east-1:123456789012:task/review/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	ctx := logctx.With(context.Background(), logctx.TaskARN, taskARN)
	api := &fakeECS{status: "STOPPED"}
	if err := stopAuthTask(ctx, api, "review", unsafeARN); err != nil || len(api.stopped) != 0 || logs.Len() != 0 {
		t.Fatalf("stopped task produced an action or Warning: %v, %v, %s", err, api.stopped, logs.String())
	}
	api.status = "RUNNING"
	if err := stopAuthTask(ctx, api, "review", unsafeARN); err != nil || len(api.stopped) != 1 || api.stopped[0] != unsafeARN {
		t.Fatalf("screening changed the stop request: %v, %v", err, api.stopped)
	}
	lines := logctxtest.Lines(t, logs.Bytes())
	if len(lines) != 1 || lines[0]["msg"] != "stop_requested" || lines[0]["reason"] != "sign_in_ended" ||
		lines[0]["task_arn"] != taskARN || lines[0]["target_task_arn"] != nil || strings.Contains(logs.String(), unsafeARN) {
		t.Fatalf("unsafe task identity was logged: %s", logs.String())
	}
}
