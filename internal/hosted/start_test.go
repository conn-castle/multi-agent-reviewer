package hosted

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

type fakeSFN struct {
	running int
	started int
	input   string
}

func (f *fakeSFN) ListExecutions(context.Context, *sfn.ListExecutionsInput, ...func(*sfn.Options)) (*sfn.ListExecutionsOutput, error) {
	out := &sfn.ListExecutionsOutput{}
	if f.running > 0 {
		out.Executions = []types.ExecutionListItem{{}}
	}
	return out, nil
}

func (f *fakeSFN) StartExecution(_ context.Context, params *sfn.StartExecutionInput, _ ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
	f.started++
	if params.Input != nil {
		f.input = *params.Input
	}
	arn := "arn:aws:states:us-east-1:1:execution:review:run"
	return &sfn.StartExecutionOutput{ExecutionArn: &arn}, nil
}

func (f *fakeSFN) DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	status := types.ExecutionStatusSucceeded
	return &sfn.DescribeExecutionOutput{Status: status}, nil
}

func TestStartRejectsOverlappingExecutions(t *testing.T) {
	sfnAPI := &fakeSFN{running: 1}
	_, err := Start(context.Background(), StartOptions{Repository: "acme/widget", PullNumber: 3, Bucket: "mar-dev-bucket"}, Clients{SFN: sfnAPI}, Outputs{StateMachineArn: "arn:aws:states:us-east-1:1:stateMachine:review", Bucket: "mar-dev-bucket"})
	if err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("overlap error=%v", err)
	}
	if sfnAPI.started != 0 {
		t.Fatal("overlapping execution was started")
	}
}

func TestStartRejectsRunningAuthenticationTask(t *testing.T) {
	sfnAPI := &fakeSFN{}
	ecsAPI := &fakeECS{taskArns: []string{"arn:aws:ecs:us-east-1:1:task/cluster/task"}}
	outputs := testAuthOutputs()
	_, err := Start(context.Background(), StartOptions{Repository: "acme/widget", PullNumber: 3, Bucket: "mar-dev-bucket"}, Clients{SFN: sfnAPI, ECS: ecsAPI}, outputs)
	if err == nil || !strings.Contains(err.Error(), "authentication is already running") {
		t.Fatalf("auth overlap error=%v", err)
	}
	if sfnAPI.started != 0 {
		t.Fatal("execution started during hosted authentication")
	}
}

func TestTaskDefinitionFamily(t *testing.T) {
	got, err := taskDefinitionFamily("arn:aws:ecs:us-east-1:1:task-definition/mar-auth:42")
	if err != nil || got != "mar-auth" {
		t.Fatalf("family=%q err=%v", got, err)
	}
}

func TestStartMintsAttemptIDsAndExposesWebhookContract(t *testing.T) {
	sfnAPI := &fakeSFN{}
	var buf strings.Builder
	arn, err := Start(context.Background(), StartOptions{
		Repository: "acme/widget",
		PullNumber: 9,
		Providers:  []string{reviewer.Codex, reviewer.Grok},
		Bucket:     "mar-dev-bucket",
		Stdout:     &buf,
	}, Clients{SFN: sfnAPI}, Outputs{StateMachineArn: "arn:aws:states:us-east-1:1:stateMachine:review", Bucket: "mar-dev-bucket"})
	if err != nil || arn == "" {
		t.Fatalf("Start=%q err=%v", arn, err)
	}
	if !strings.Contains(buf.String(), "future webhook request contract") {
		t.Fatalf("webhook contract missing: %s", buf.String())
	}
	var input ExecutionInput
	if err := json.Unmarshal([]byte(sfnAPI.input), &input); err != nil {
		t.Fatal(err)
	}
	if input.RunID == "" || len(input.Providers) != 2 {
		t.Fatalf("%+v", input)
	}
	if input.Providers[0].ProviderAttemptID == input.Providers[1].ProviderAttemptID {
		t.Fatal("attempt ids were reused")
	}
	if input.NormalizationAttemptID == "" {
		t.Fatal("normalization attempt id was not minted")
	}
	if input.Providers[0].ProviderAttemptID == input.NormalizationAttemptID {
		t.Fatal("normalization attempt id reused a provider attempt id")
	}
}

func TestNewExecutionInputFixtureOutcomes(t *testing.T) {
	input, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 1, Fixture: true, Bucket: "mar-dev-bucket"})
	if err != nil {
		t.Fatal(err)
	}
	foundFail := false
	foundUncommitted := false
	for _, item := range input.Providers {
		if item.Provider == reviewer.Claude && item.ProductOutcome == "native_failed" {
			foundFail = true
		}
		if item.ProductOutcome == "uncommitted" {
			foundUncommitted = true
		}
		if item.Provider != reviewer.Claude && item.ProductOutcome != "success" {
			t.Fatalf("default fixture provider %s outcome=%s", item.Provider, item.ProductOutcome)
		}
	}
	if !foundFail {
		t.Fatalf("default fixture omitted committed provider failure: %+v", input.Providers)
	}
	if foundUncommitted {
		t.Fatal("default fixture injected an uncommitted finalizer failure")
	}

	failInput, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 1, Fixture: true, ExpectFinalizerFailure: true, Bucket: "mar-dev-bucket"})
	if err != nil {
		t.Fatal(err)
	}
	foundUncommitted = false
	for _, item := range failInput.Providers {
		if item.Provider == reviewer.Grok && item.ProductOutcome == "uncommitted" {
			foundUncommitted = true
		}
	}
	if !foundUncommitted {
		t.Fatalf("finalizer-failure fixture omitted uncommitted grok: %+v", failInput.Providers)
	}
}

func TestWaitResultProvedFinalizerFailure(t *testing.T) {
	ok := WaitResult{Status: string(types.ExecutionStatusFailed), Error: "finalizer_failed"}
	if !ok.ProvedFinalizerFailure() {
		t.Fatal("expected finalizer failure was not recognized")
	}
	if (WaitResult{Status: string(types.ExecutionStatusFailed), Error: "States.QueryEvaluationError", Cause: "finalizer_failed"}).ProvedFinalizerFailure() {
		t.Fatal("query evaluation error was treated as finalizer-failure proof")
	}
	if (WaitResult{Status: string(types.ExecutionStatusSucceeded)}).ProvedFinalizerFailure() {
		t.Fatal("successful execution was treated as finalizer-failure proof")
	}
}

func TestStartUsesDiscardWriterWithoutPanic(t *testing.T) {
	_, err := Start(context.Background(), StartOptions{Repository: "acme/widget", PullNumber: 1, Bucket: "mar-dev-bucket", Stdout: io.Discard}, Clients{SFN: &fakeSFN{}}, Outputs{StateMachineArn: "arn:state", Bucket: "mar-dev-bucket"})
	if err != nil {
		t.Fatal(err)
	}
}
