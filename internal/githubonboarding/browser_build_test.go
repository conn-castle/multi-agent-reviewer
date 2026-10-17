package githubonboarding

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
)

type buildStore struct{ records map[string]management.Record }

func (s *buildStore) Get(_ context.Context, pk, sk string) (management.Record, error) {
	r, ok := s.records[pk+"/"+sk]
	if !ok {
		return r, management.ErrMissing
	}
	return r, nil
}
func (s *buildStore) Create(_ context.Context, pk, sk string, r management.Record) error {
	k := pk + "/" + sk
	if _, ok := s.records[k]; ok {
		return management.ErrExists
	}
	s.records[k] = r
	return nil
}
func (s *buildStore) Replace(_ context.Context, pk, sk string, before, after management.Record) error {
	k := pk + "/" + sk
	a, _ := json.Marshal(s.records[k])
	b, _ := json.Marshal(before)
	if string(a) != string(b) {
		return management.ErrExists
	}
	s.records[k] = after
	return nil
}

const testInstallMachine = "arn:aws:states:us-east-1:123456789012:stateMachine:MultiAgentReviewerInstaller"

type buildAPI struct {
	executions                     map[string]*sfn.DescribeExecutionOutput
	names                          []string
	failResponse, beforeAcceptance bool
}

func (b *buildAPI) StartExecution(_ context.Context, in *sfn.StartExecutionInput, _ ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
	name := aws.ToString(in.Name)
	b.names = append(b.names, name)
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
func (b *buildAPI) DescribeExecution(_ context.Context, in *sfn.DescribeExecutionInput, _ ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	if result := b.executions[aws.ToString(in.ExecutionArn)]; result != nil {
		return result, nil
	}
	return nil, &types.ExecutionDoesNotExist{}
}
func TestBrowserBuildLostStartResponseReusesAttemptAndFailedBuildGetsFreshRetry(t *testing.T) {
	ctx := context.Background()
	release := strings.Repeat("a", 64)
	store := &buildStore{records: map[string]management.Record{}}
	raw, _ := json.Marshal(testInstallMachine)
	p := &memoryParameters{values: map[string]string{SetupPrefix + "workflow": string(raw)}}
	api := &buildAPI{executions: map[string]*sfn.DescribeExecutionOutput{}, failResponse: true}
	if err := StartBrowserBuild(ctx, api, p, store, release, "github"); err == nil {
		t.Fatal("lost response reported success")
	}
	if len(api.executions) != 1 {
		t.Fatal("test did not accept the first execution")
	}
	if status, err := BrowserBuildStatus(ctx, api, p, store, release); err != nil || status != "RUNNING" {
		t.Fatalf("accepted work hidden after lost response: %s %v", status, err)
	}
	if err := StartBrowserBuild(ctx, api, p, store, release, "github"); err != nil {
		t.Fatal(err)
	}
	if len(api.names) != 1 || len(api.executions) != 1 {
		t.Fatal("retry duplicated accepted work")
	}
	for _, execution := range api.executions {
		execution.Status = types.ExecutionStatusFailed
	}
	if status, err := BrowserBuildStatus(ctx, api, p, store, release); err != nil || status != "FAILED" {
		t.Fatalf("pre-worker failure hidden: %s %v", status, err)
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
	store := &buildStore{records: map[string]management.Record{}}
	raw, _ := json.Marshal(testInstallMachine)
	p := &memoryParameters{values: map[string]string{SetupPrefix + "workflow": string(raw)}}
	api := &buildAPI{executions: map[string]*sfn.DescribeExecutionOutput{}, beforeAcceptance: true}
	if err := StartBrowserBuild(ctx, api, p, store, release, "complete"); err == nil {
		t.Fatal("undelivered request reported success")
	}
	key := buildKey(release) + "/complete"
	record := store.records[key]
	record.InstallationBuild.Requested = time.Now().Add(-time.Hour).Unix()
	store.records[key] = record
	if status, err := BrowserBuildStatus(ctx, api, p, store, release); err != nil || status != "START_UNCONFIRMED" {
		t.Fatalf("unconfirmed work hidden: %s %v", status, err)
	}
	if err := StartBrowserBuild(ctx, api, p, store, release, "complete"); err != nil {
		t.Fatal(err)
	}
	if len(api.names) != 2 || api.names[0] != api.names[1] || len(api.executions) != 1 {
		t.Fatal("retry failed to join the immutable named workflow")
	}
}

func TestBrowserBuildAllowsExistingWorkflowAndRejectsUnrelatedWorkflow(t *testing.T) {
	for _, name := range []string{"MultiAgentReviewerInstaller", "MarBrowserInstaller", "UnrelatedWorkflow"} {
		t.Run(name, func(t *testing.T) {
			machine := "arn:aws:states:us-east-1:123456789012:stateMachine:" + name
			raw, _ := json.Marshal(machine)
			p := &memoryParameters{values: map[string]string{SetupPrefix + "workflow": string(raw)}}
			api := &buildAPI{executions: map[string]*sfn.DescribeExecutionOutput{}}
			err := StartBrowserBuild(context.Background(), api, p, &buildStore{records: map[string]management.Record{}}, strings.Repeat("a", 64), "github")
			if name == "UnrelatedWorkflow" {
				if err == nil || len(api.names) != 0 {
					t.Fatalf("unrelated workflow accepted: %v", err)
				}
			} else if err != nil || len(api.names) != 1 {
				t.Fatalf("approved workflow could not start: %v", err)
			}
		})
	}
}
