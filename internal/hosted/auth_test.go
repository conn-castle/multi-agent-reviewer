package hosted

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"

	"github.com/conn-castle/multi-agent-reviewer/internal/authhandoff"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

type fakeECS struct {
	onRun    func(*ecs.RunTaskInput)
	run      *ecs.RunTaskOutput
	runErr   error
	status   string
	exitCode *int32
	taskArns []string
	stopped  []string
	stopErr  error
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
			err := Authenticate(context.Background(), AuthOptions{Provider: provider, Stdout: &output, ResponseReader: io.NopCloser(strings.NewReader("test-response\n"))}, Clients{SFN: &fakeSFN{}, ECS: api, SSM: store}, outputs)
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

func (f *fakeECS) DescribeTasks(context.Context, *ecs.DescribeTasksInput, ...func(*ecs.Options)) (*ecs.DescribeTasksOutput, error) {
	code := f.exitCode
	status := f.status
	if status == "" {
		status = "RUNNING"
	}
	return &ecs.DescribeTasksOutput{Tasks: []ecstypes.Task{{
		LastStatus: aws.String(status),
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
	stopped, failed, err := inspectAuthTask(context.Background(), &fakeECS{status: "STOPPED"}, "cluster", "arn:task")
	if err != nil || !stopped || !failed {
		t.Fatalf("stopped=%v failed=%v err=%v", stopped, failed, err)
	}
	zero := int32(0)
	stopped, failed, err = inspectAuthTask(context.Background(), &fakeECS{status: "STOPPED", exitCode: &zero}, "cluster", "arn:task")
	if err != nil || !stopped || failed {
		t.Fatalf("zero exit stopped=%v failed=%v err=%v", stopped, failed, err)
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
		SFN: &fakeSFN{},
		ECS: &fakeECS{taskArns: []string{"arn:running-auth"}},
		SSM: &hostedSSM{values: map[string]string{}},
	}, testAuthOutputs())
	if err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("err=%v", err)
	}
}

func TestAuthenticateRejectsRunTaskFailures(t *testing.T) {
	err := Authenticate(context.Background(), AuthOptions{Provider: reviewer.Codex, Stdout: io.Discard}, Clients{
		SFN: &fakeSFN{},
		ECS: &fakeECS{run: &ecs.RunTaskOutput{Failures: []ecstypes.Failure{{Reason: aws.String("secret")}}}},
		SSM: &hostedSSM{values: map[string]string{}},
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
		SFN: &fakeSFN{},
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
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	store := &hostedSSM{values: map[string]string{}}
	api := &fakeECS{status: "RUNNING", run: &ecs.RunTaskOutput{Tasks: []ecstypes.Task{{TaskArn: aws.String("arn:task")}}}}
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
	err := Authenticate(ctx, AuthOptions{Provider: reviewer.Antigravity, Stdout: io.Discard, ResponseReader: reader}, Clients{SFN: &fakeSFN{}, ECS: api, SSM: store}, outputs)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v", err)
	}
	if len(api.stopped) != 1 || api.stopped[0] != "arn:task" {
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
		SFN: &fakeSFN{},
		ECS: ecsAPI,
		SSM: ssm,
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
