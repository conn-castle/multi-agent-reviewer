package install

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sfntypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/statusqueue"
)

const testCluster = "arn:aws:ecs:us-east-1:123456789012:cluster/dedicated"
const testReview = "arn:aws:states:us-east-1:123456789012:stateMachine:ReviewMachine"
const testReporter = "arn:aws:lambda:us-east-1:123456789012:function:reporter"

// AWS boundary fake: pagination, transient observations, late discovery and
// failures are independent of installer loops. Every mutating call is recorded.
type interruptionCloud struct {
	*updateCloud
	t                                        *testing.T
	receipts                                 map[string][]byte
	nonces                                   []string
	receiptProbe                             func(string)
	resources                                []cfntypes.StackResourceSummary
	workflows                                map[string]*sfn.DescribeExecutionOutput
	tasks                                    map[string]*ecstypes.Task
	events                                   []string
	fail                                     string
	failSendAt                               int
	reportError                              string
	reportStatus                             int32
	describeFailures                         bool
	executionLag, taskLag                    map[string]int
	taskResponses                            map[string][]*ecs.DescribeTasksOutput
	taskExpiry                               map[string]int
	missingAfterStop                         bool
	listFailureAfter                         int
	taskScans                                int
	late                                     string // execution name that starts after the first scan
	scans                                    int
	resourcePages, executionPages, taskPages int
}

func newInterruptionCloud(t *testing.T) (*releaseCloud, *interruptionCloud) {
	t.Helper()
	old := releasePollInterval
	releasePollInterval = time.Millisecond
	t.Cleanup(func() { releasePollInterval = old })
	f := &interruptionCloud{updateCloud: newUpdateCloud(), t: t, workflows: map[string]*sfn.DescribeExecutionOutput{}, tasks: map[string]*ecstypes.Task{}, executionLag: map[string]int{}, taskLag: map[string]int{}, reportStatus: 200}
	f.receipts = map[string][]byte{}
	f.stack.Parameters = append(f.stack.Parameters, cfntypes.Parameter{ParameterKey: aws.String("ArtifactsBucket"), ParameterValue: aws.String("owned-artifacts")}, cfntypes.Parameter{ParameterKey: aws.String("ImageRepositoryName"), ParameterValue: aws.String("images")})
	f.stack.StackId = aws.String("arn:aws:cloudformation:us-east-1:123456789012:stack/MultiAgentReviewer/owned")
	for _, name := range []string{"ReviewMachine", "FixtureMachine", "CodexConnection", "ClaudeConnection", "AntigravityConnection", "GrokConnection"} {
		machine := "arn:aws:states:us-east-1:123456789012:stateMachine:" + name
		f.resources = append(f.resources, cfntypes.StackResourceSummary{LogicalResourceId: aws.String(name + "1234ABCD"), PhysicalResourceId: aws.String(machine), ResourceType: aws.String("AWS::StepFunctions::StateMachine"), ResourceStatus: cfntypes.ResourceStatusCreateComplete})
		f.addExecution(machine, "active", sfntypes.ExecutionStatusRunning, "")
	}
	f.resources = append(f.resources,
		cfntypes.StackResourceSummary{LogicalResourceId: aws.String("ReviewStatusQueue1234ABCD"), PhysicalResourceId: aws.String(testStatusQueue), ResourceType: aws.String("AWS::SQS::Queue"), ResourceStatus: cfntypes.ResourceStatusCreateComplete},
		cfntypes.StackResourceSummary{LogicalResourceId: aws.String("Cluster1234ABCD"), PhysicalResourceId: aws.String("dedicated"), ResourceType: aws.String("AWS::ECS::Cluster"), ResourceStatus: cfntypes.ResourceStatusCreateComplete},
		cfntypes.StackResourceSummary{LogicalResourceId: aws.String("ReviewStatus1234ABCD"), PhysicalResourceId: aws.String("reporter"), ResourceType: aws.String("AWS::Lambda::Function"), ResourceStatus: cfntypes.ResourceStatusCreateComplete},
		cfntypes.StackResourceSummary{LogicalResourceId: aws.String("UnrelatedLambda1234ABCD"), PhysicalResourceId: aws.String("other"), ResourceType: aws.String("AWS::Lambda::Function"), ResourceStatus: cfntypes.ResourceStatusCreateComplete})
	f.addExecution(testReview, "second-page", sfntypes.ExecutionStatusRunning, "")
	f.addExecution(testReview, "generic-abort", sfntypes.ExecutionStatusAborted, "OtherReason")
	f.addExecution(testReview, "old-release", sfntypes.ExecutionStatusAborted, "ReleaseInterrupted")
	f.workflows[strings.Replace(testReview, ":stateMachine:", ":execution:", 1)+":old-release"].Cause = aws.String(interruptionCause("older-release"))
	for _, item := range []struct{ name, desired, last string }{{"pending", "RUNNING", "PENDING"}, {"running", "RUNNING", "RUNNING"}, {"stopping", "STOPPED", "DEACTIVATING"}, {"finished", "STOPPED", "STOPPED"}} {
		id := strings.Replace(testCluster, ":cluster/", ":task/", 1) + "/" + item.name
		f.tasks[id] = &ecstypes.Task{TaskArn: aws.String(id), ClusterArn: aws.String(testCluster), DesiredStatus: aws.String(item.desired), LastStatus: aws.String(item.last)}
	}
	return &releaseCloud{updateAPI: f, resources: f, workflows: f, tasks: f, sender: f, receipts: f}, f
}
func (f *interruptionCloud) addExecution(machine, name string, status sfntypes.ExecutionStatus, marker string) {
	id := strings.Replace(machine, ":stateMachine:", ":execution:", 1) + ":" + name
	f.workflows[id] = &sfn.DescribeExecutionOutput{ExecutionArn: aws.String(id), StateMachineArn: aws.String(machine), Status: status, Error: aws.String(marker)}
}
func pageIndex(t *testing.T, token *string) int {
	if token == nil {
		return 0
	}
	n, err := strconv.Atoi(*token)
	if err != nil {
		t.Fatal(err)
	}
	return n
}
func (f *interruptionCloud) ListStackResources(_ context.Context, in *cloudformation.ListStackResourcesInput, _ ...func(*cloudformation.Options)) (*cloudformation.ListStackResourcesOutput, error) {
	f.events = append(f.events, "inventory")
	if f.fail == "inventory" {
		return nil, errors.New("service failure")
	}
	if aws.ToString(in.StackName) == "arn:aws:cloudformation:us-east-1:123456789012:stack/MarAssets/owned" {
		physical := "owned-artifacts"
		if f.fail == "bucket mismatch" {
			physical = "foreign-bucket"
		}
		return &cloudformation.ListStackResourcesOutput{StackResourceSummaries: []cfntypes.StackResourceSummary{{LogicalResourceId: aws.String("Artifacts1234ABCD"), PhysicalResourceId: aws.String(physical), ResourceType: aws.String("AWS::S3::Bucket"), ResourceStatus: cfntypes.ResourceStatusCreateComplete}}}, nil
	}
	if aws.ToString(in.StackName) != aws.ToString(f.stack.StackId) {
		f.t.Fatal("inventory was not scoped to physical stack identity")
	}
	start := pageIndex(f.t, in.NextToken)
	end := min(start+2, len(f.resources))
	f.resourcePages++
	out := &cloudformation.ListStackResourcesOutput{StackResourceSummaries: f.resources[start:end]}
	if end < len(f.resources) {
		out.NextToken = aws.String(strconv.Itoa(end))
	}
	return out, nil
}
func (f *interruptionCloud) ListExecutions(_ context.Context, in *sfn.ListExecutionsInput, _ ...func(*sfn.Options)) (*sfn.ListExecutionsOutput, error) {
	if f.fail == "list executions" {
		return nil, errors.New("service failure")
	}
	if aws.ToString(in.StateMachineArn) == testReview && in.StatusFilter == sfntypes.ExecutionStatusRunning && in.NextToken == nil {
		f.scans++
		if f.late != "" && f.scans == 2 {
			f.addExecution(testReview, f.late, sfntypes.ExecutionStatusRunning, "")
		}
	}
	var ids []string
	for id, w := range f.workflows {
		if aws.ToString(w.StateMachineArn) == aws.ToString(in.StateMachineArn) && w.Status == in.StatusFilter {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	start := pageIndex(f.t, in.NextToken)
	end := min(start+1, len(ids))
	f.executionPages++
	out := &sfn.ListExecutionsOutput{}
	for _, id := range ids[start:end] {
		w := f.workflows[id]
		out.Executions = append(out.Executions, sfntypes.ExecutionListItem{ExecutionArn: w.ExecutionArn, StateMachineArn: w.StateMachineArn, Status: w.Status})
	}
	if end < len(ids) {
		out.NextToken = aws.String(strconv.Itoa(end))
	}
	return out, nil
}
func (f *interruptionCloud) DescribeExecution(_ context.Context, in *sfn.DescribeExecutionInput, _ ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	if f.fail == "describe execution" {
		return nil, errors.New("service failure")
	}
	id := aws.ToString(in.ExecutionArn)
	w := f.workflows[id]
	if w == nil {
		f.t.Fatalf("foreign execution %s", id)
	}
	copy := *w
	if f.executionLag[id] > 0 {
		f.executionLag[id]--
		copy.Status = sfntypes.ExecutionStatusRunning
	}
	if f.fail == "execution never stops" {
		copy.Status = sfntypes.ExecutionStatusRunning
	}
	return &copy, nil
}
func (f *interruptionCloud) StopExecution(_ context.Context, in *sfn.StopExecutionInput, _ ...func(*sfn.Options)) (*sfn.StopExecutionOutput, error) {
	id := aws.ToString(in.ExecutionArn)
	f.events = append(f.events, "stop execution "+id)
	if f.fail == "stop execution" {
		return nil, errors.New("service failure")
	}
	if aws.ToString(in.Error) != "ReleaseInterrupted" || !strings.Contains(aws.ToString(in.Cause), "application update") {
		f.t.Fatal("missing release marker/cause")
	}
	w := f.workflows[id]
	w.Status = sfntypes.ExecutionStatusAborted
	w.Error = in.Error
	w.Cause = in.Cause
	f.executionLag[id] = 1
	return &sfn.StopExecutionOutput{}, nil
}
func (f *interruptionCloud) ListTasks(_ context.Context, in *ecs.ListTasksInput, _ ...func(*ecs.Options)) (*ecs.ListTasksOutput, error) {
	if f.fail == "list tasks" {
		return nil, errors.New("service failure")
	}
	if in.NextToken == nil {
		f.taskScans++
		f.events = append(f.events, "list tasks "+string(in.DesiredStatus))
		if f.listFailureAfter > 0 && f.taskScans > f.listFailureAfter {
			return nil, errors.New("reconciliation list failure")
		}
		if in.DesiredStatus == ecstypes.DesiredStatusStopped {
			for id, remaining := range f.taskExpiry {
				if remaining == 0 {
					delete(f.tasks, id)
					delete(f.taskExpiry, id)
				} else {
					f.taskExpiry[id]--
				}
			}
		}
	}
	if aws.ToString(in.Cluster) != testCluster {
		f.t.Fatal("foreign cluster")
	}
	if in.DesiredStatus != ecstypes.DesiredStatusRunning && in.DesiredStatus != ecstypes.DesiredStatusStopped {
		f.t.Fatal("pending desired status misses tasks")
	}
	var ids []string
	for id, task := range f.tasks {
		if aws.ToString(task.DesiredStatus) == string(in.DesiredStatus) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	start := pageIndex(f.t, in.NextToken)
	end := min(start+1, len(ids))
	f.taskPages++
	out := &ecs.ListTasksOutput{TaskArns: ids[start:end]}
	if end < len(ids) {
		out.NextToken = aws.String(strconv.Itoa(end))
	}
	return out, nil
}
func (f *interruptionCloud) DescribeTasks(_ context.Context, in *ecs.DescribeTasksInput, _ ...func(*ecs.Options)) (*ecs.DescribeTasksOutput, error) {
	if f.fail == "describe task" {
		return nil, errors.New("service failure")
	}
	if f.describeFailures {
		return &ecs.DescribeTasksOutput{Failures: []ecstypes.Failure{{Reason: aws.String("MISSING")}}}, nil
	}
	id := in.Tasks[0]
	if responses := f.taskResponses[id]; len(responses) > 0 {
		f.events = append(f.events, "scripted task observation "+id)
		if len(responses) > 1 {
			f.taskResponses[id] = responses[1:]
		}
		return responses[0], nil
	}
	task := f.tasks[id]
	if task == nil || aws.ToString(in.Cluster) != testCluster {
		f.t.Fatal("foreign task")
	}
	copy := *task
	if f.missingAfterStop && f.taskLag[id] > 0 {
		return &ecs.DescribeTasksOutput{Failures: []ecstypes.Failure{{Arn: aws.String(id), Reason: aws.String("MISSING")}}}, nil
	}
	if f.taskLag[id] > 0 {
		for _, other := range f.tasks {
			if aws.ToString(other.LastStatus) != "STOPPED" {
				f.t.Fatal("waited on a task before issuing all stop requests")
			}
		}
		f.taskLag[id]--
		copy.LastStatus = aws.String("STOPPING")
	}
	if f.fail == "task never stops" {
		copy.LastStatus = aws.String("RUNNING")
	}
	return &ecs.DescribeTasksOutput{Tasks: []ecstypes.Task{copy}}, nil
}
func (f *interruptionCloud) StopTask(_ context.Context, in *ecs.StopTaskInput, _ ...func(*ecs.Options)) (*ecs.StopTaskOutput, error) {
	id := aws.ToString(in.Task)
	f.events = append(f.events, "stop task "+id)
	if f.fail == "stop task" {
		return nil, errors.New("service failure")
	}
	if aws.ToString(in.Cluster) != testCluster || aws.ToString(in.Reason) != "ReleaseInterrupted" {
		f.t.Fatal("unsafe task stop")
	}
	for _, w := range f.workflows {
		if w.Status == sfntypes.ExecutionStatusRunning {
			f.t.Fatal("tasks stopped before workflows")
		}
	}
	f.tasks[id].LastStatus = aws.String("STOPPED")
	f.tasks[id].DesiredStatus = aws.String("STOPPED")
	f.taskLag[id] = 1
	return &ecs.StopTaskOutput{}, nil
}
func (f *interruptionCloud) ExecuteChangeSet(ctx context.Context, in *cloudformation.ExecuteChangeSetInput, opts ...func(*cloudformation.Options)) (*cloudformation.ExecuteChangeSetOutput, error) {
	f.events = append(f.events, "execute")
	if aws.ToString(f.stack.StackName) == "MultiAgentReviewer" {
		for id, w := range f.workflows {
			if w.Status == sfntypes.ExecutionStatusRunning || f.executionLag[id] > 0 {
				f.t.Fatal("executed before terminal workflow observation")
			}
		}
		for id, task := range f.tasks {
			if aws.ToString(task.LastStatus) != "STOPPED" || f.taskLag[id] > 0 {
				f.t.Fatal("executed before STOPPED task observation")
			}
		}
	}
	return f.updateCloud.ExecuteChangeSet(ctx, in, opts...)
}

const testStatusQueue = "https://sqs.us-east-1.amazonaws.com/123456789012/status.fifo"
const testStatusQueueARN = "arn:aws:sqs:us-east-1:123456789012:status.fifo"

func (f *interruptionCloud) DescribeStacks(ctx context.Context, in *cloudformation.DescribeStacksInput, opts ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error) {
	if aws.ToString(in.StackName) == "MarAssets" && aws.ToString(f.stack.StackName) != "MarAssets" {
		return &cloudformation.DescribeStacksOutput{Stacks: []cfntypes.Stack{{StackName: aws.String("MarAssets"), StackId: aws.String("arn:aws:cloudformation:us-east-1:123456789012:stack/MarAssets/owned"), StackStatus: cfntypes.StackStatusUpdateComplete, Tags: []cfntypes.Tag{{Key: aws.String("mar:managed-by"), Value: aws.String("mar")}, {Key: aws.String("mar:release-id"), Value: aws.String("new")}}, Outputs: []cfntypes.Output{{OutputKey: aws.String("Bucket"), OutputValue: aws.String("owned-artifacts")}, {OutputKey: aws.String("RepositoryName"), OutputValue: aws.String("images")}}}}}, nil
	}
	return f.updateCloud.DescribeStacks(ctx, in, opts...)
}
func (f *interruptionCloud) SendMessage(_ context.Context, in *sqs.SendMessageInput, _ ...func(*sqs.Options)) (*sqs.SendMessageOutput, error) {
	if releaseID(f.stack) != "new" || f.stack.StackStatus != cfntypes.StackStatusUpdateComplete {
		f.t.Fatal("report before positive update completion")
	}
	if aws.ToString(in.QueueUrl) != testStatusQueue || aws.ToString(in.MessageGroupId) != statusqueue.Group {
		f.t.Fatal("wrong owned reporting queue")
	}
	var e statusqueue.Envelope
	if json.Unmarshal([]byte(aws.ToString(in.MessageBody)), &e) != nil || e.Kind != "operator" {
		f.t.Fatal("bad queue envelope")
	}
	id := e.Event.ExecutionARN
	if f.workflows[id].Status != sfntypes.ExecutionStatusAborted || aws.ToString(f.workflows[id].Error) != "ReleaseInterrupted" || aws.ToString(f.workflows[id].Cause) != interruptionCause("new") {
		f.t.Fatal("reported unmarked or foreign-release execution")
	}
	f.nonces = append(f.nonces, e.RequestID)
	f.events = append(f.events, "report "+id)
	if f.fail == "invoke" || f.failSendAt == len(f.nonces) {
		return nil, errors.New("enqueue failed")
	}
	messageID := "message-" + e.RequestID
	_, digest := artifacts.HashBytes([]byte(aws.ToString(in.MessageBody)))
	r := statusqueue.Receipt{Version: 1, MessageID: messageID, RequestID: e.RequestID, Digest: digest, CompletedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	if f.reportError != "" || f.reportStatus != 200 {
		r.ErrorType = "ReportFailed.unknown"
	}
	raw, _ := json.Marshal(r)
	if f.fail == "receipt mismatch" {
		r.Digest = strings.Repeat("b", 64)
		raw, _ = json.Marshal(r)
	}
	if f.fail != "receipt missing" {
		f.receipts[statusqueue.ReceiptKey(testStatusQueueARN, messageID, e.RequestID)] = raw
	}
	return &sqs.SendMessageOutput{MessageId: aws.String(messageID)}, nil
}
func (f *interruptionCloud) HeadBucket(context.Context, string) error { return nil }
func (f *interruptionCloud) PutImmutable(context.Context, string, string, io.Reader, int64, string, string) error {
	return errors.New("unexpected write")
}
func (f *interruptionCloud) GetVerified(context.Context, string, string, io.Writer, int64, string) error {
	return errors.New("unexpected verified read")
}
func (f *interruptionCloud) ExactObjectExists(_ context.Context, bucket, key string) (bool, error) {
	if bucket != "owned-artifacts" {
		f.t.Fatal("wrong receipt bucket")
	}
	if f.receiptProbe != nil {
		f.receiptProbe(key)
	}
	_, ok := f.receipts[key]
	return ok, nil
}
func (f *interruptionCloud) GetExact(_ context.Context, bucket, key string, dest io.Writer, _ int64) (int64, string, error) {
	raw := f.receipts[key]
	_, err := dest.Write(raw)
	size, sum := artifacts.HashBytes(raw)
	return size, sum, err
}

func TestReleaseUpdateStopsOwnedWorkBeforeExecuteAndReportsAfter(t *testing.T) {
	c, f := newInterruptionCloud(t)
	f.late = "late"
	if _, err := ensureStack(context.Background(), c, updateInput(), "new", io.Discard); err != nil {
		t.Fatal(err)
	}
	if f.executions != 1 || f.scans < 4 || f.resourcePages < 10 || f.executionPages < 10 || f.taskPages < 4 {
		t.Fatalf("discovery/pagination incomplete: %+v", f)
	}
	execute := slices.Index(f.events, "execute")
	stopped, reported := 0, 0
	for i, event := range f.events {
		if strings.HasPrefix(event, "stop ") {
			stopped++
			if i > execute {
				t.Fatal("stop after execute")
			}
		}
		if strings.HasPrefix(event, "report ") {
			reported++
			if i < execute {
				t.Fatal("report before update")
			}
		}
	}
	if stopped != 11 || reported != 3 {
		t.Fatalf("want 8 workflow stops, 3 task stops, 3 reports: %v", f.events)
	}
}

func TestReleaseStopFailuresBlockExecution(t *testing.T) {
	for _, operation := range []string{"inventory", "list executions", "describe execution", "stop execution", "execution never stops", "list tasks", "describe task", "stop task", "task never stops", "describe failures"} {
		t.Run(operation, func(t *testing.T) {
			c, f := newInterruptionCloud(t)
			f.fail = operation
			f.describeFailures = operation == "describe failures"
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			_, err := ensureStack(ctx, c, updateInput(), "new", io.Discard)
			if err == nil || f.executions != 0 || releaseID(f.stack) != "old" {
				t.Fatalf("stop failure allowed update: %v", err)
			}
			for _, event := range f.events {
				if strings.HasPrefix(event, "report ") {
					t.Fatal("report before deployment")
				}
			}
		})
	}
}

func TestReleaseReconcilesExpiredStoppedTaskBeforeExecute(t *testing.T) {
	for _, recovery := range []string{"listing expires", "description expires during sweep", "description returns"} {
		t.Run(recovery, func(t *testing.T) {
			c, f := newInterruptionCloud(t)
			id := strings.Replace(testCluster, ":cluster/", ":task/", 1) + "/finished"
			missing := &ecs.DescribeTasksOutput{Failures: []ecstypes.Failure{{Arn: aws.String(id), Reason: aws.String("MISSING")}}}
			f.taskResponses = map[string][]*ecs.DescribeTasksOutput{id: {missing}}
			if recovery != "description returns" {
				// The stopped listing outlives DescribeTasks for three sweeps.
				f.taskExpiry = map[string]int{id: 3}
				if recovery == "description expires during sweep" {
					f.taskResponses[id] = []*ecs.DescribeTasksOutput{{Tasks: []ecstypes.Task{*f.tasks[id]}}, missing}
				}
			} else {
				f.taskResponses[id] = []*ecs.DescribeTasksOutput{missing, missing, {Tasks: []ecstypes.Task{*f.tasks[id]}}}
			}
			var out bytes.Buffer
			if _, err := ensureStack(context.Background(), c, updateInput(), "new", &out); err != nil {
				t.Fatal(err)
			}
			if f.executions != 1 || slices.Contains(f.events, "stop task "+id) || !strings.Contains(out.String(), "waiting for reconciliation, no update executed") {
				t.Fatalf("stale history was not safely reconciled: events=%v output=%s", f.events, &out)
			}
			if !strings.Contains(out.String(), "Quiet ECS sweeps do not prove Lambda inactivity") || !strings.Contains(out.String(), "retract an issued GitHub POST") {
				t.Fatal("release interruption overclaimed Lambda termination")
			}
			if recovery != "description returns" && (f.taskScans < 10 || !strings.Contains(out.String(), "disappeared from both desired-status listings")) {
				t.Fatalf("update skipped disappearance or two quiet sweeps: scans=%d output=%s", f.taskScans, &out)
			}
		})
	}
}

func TestReleaseMissingTasksRemainFailClosed(t *testing.T) {
	for _, scenario := range []string{"persistent stopped listing", "relist fails", "running listing", "missing after stop", "stopped listing becomes active", "active during confirmation", "wrong failure ARN", "other failure", "multiple failures", "task and failure", "empty response", "nil response", "wrong task cluster"} {
		t.Run(scenario, func(t *testing.T) {
			c, f := newInterruptionCloud(t)
			id := strings.Replace(testCluster, ":cluster/", ":task/", 1) + "/finished"
			response := &ecs.DescribeTasksOutput{Failures: []ecstypes.Failure{{Arn: aws.String(id), Reason: aws.String("MISSING")}}}
			switch scenario {
			case "relist fails":
				f.listFailureAfter = 2
			case "running listing":
				f.tasks[id].DesiredStatus = aws.String("RUNNING")
				f.tasks[id].LastStatus = aws.String("RUNNING")
			case "missing after stop":
				f.missingAfterStop = true
			case "wrong failure ARN":
				response.Failures[0].Arn = aws.String(id + "foreign")
			case "other failure":
				response.Failures[0].Reason = aws.String("ACCESS_DENIED")
			case "multiple failures":
				response.Failures = append(response.Failures, response.Failures[0])
			case "task and failure":
				response.Tasks = []ecstypes.Task{*f.tasks[id]}
			case "empty response":
				response = &ecs.DescribeTasksOutput{}
			case "nil response":
				response = nil
			case "wrong task cluster":
				copy := *f.tasks[id]
				copy.ClusterArn = aws.String(testCluster + "foreign")
				response = &ecs.DescribeTasksOutput{Tasks: []ecstypes.Task{copy}}
			}
			if scenario != "missing after stop" {
				f.taskResponses = map[string][]*ecs.DescribeTasksOutput{id: {response}}
			}
			if scenario == "stopped listing becomes active" {
				active := *f.tasks[id]
				active.LastStatus = aws.String("RUNNING")
				f.taskResponses[id] = []*ecs.DescribeTasksOutput{response, {Tasks: []ecstypes.Task{active}}, response}
			}
			if scenario == "active during confirmation" {
				active := *f.tasks[id]
				active.LastStatus = aws.String("RUNNING")
				f.taskResponses[id] = []*ecs.DescribeTasksOutput{{Tasks: []ecstypes.Task{*f.tasks[id]}}, {Tasks: []ecstypes.Task{active}}, response}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			var out bytes.Buffer
			_, err := ensureStack(ctx, c, updateInput(), "new", &out)
			if err == nil || f.executions != 0 || releaseID(f.stack) != "old" {
				t.Fatalf("unconfirmed task allowed release: err=%v events=%v", err, f.events)
			}
			var failure *Error
			wantReason := "release_task_unconfirmed"
			if scenario == "relist fails" {
				wantReason = "release_task_list_failed"
			}
			if !errors.As(err, &failure) || failure.Reason != wantReason {
				t.Fatalf("missing actionable release failure: %v", err)
			}
			for _, event := range f.events {
				if strings.HasPrefix(event, "report ") {
					t.Fatal("unconfirmed release posted interruption reports")
				}
			}
			if scenario == "persistent stopped listing" && (!strings.Contains(err.Error(), "MISSING") || !strings.Contains(err.Error(), "keep new starts paused and rerun") || f.taskScans <= 2) {
				t.Fatalf("missing history did not wait with actionable failure: %v", err)
			}
			if (scenario == "running listing" || scenario == "active during confirmation") && strings.Contains(out.String(), "waiting for reconciliation") {
				t.Fatal("active task received stale-history recovery")
			}
			if scenario == "stopped listing becomes active" && !slices.Contains(f.events, "stop task "+id) {
				t.Fatal("active task was not stopped before requiring confirmation")
			}
		})
	}
}

func TestReleaseInventoryRefusesIncompleteOrForeignResourcesBeforeStopping(t *testing.T) {
	for _, scenario := range []string{"missing", "missing queue", "foreign account", "foreign region", "foreign canary", "duplicate canary", "extra workflow", "extra cluster", "duplicate", "unowned stack", "wrong stack", "missing physical", "deleted resource"} {
		t.Run(scenario, func(t *testing.T) {
			c, f := newInterruptionCloud(t)
			switch scenario {
			case "missing":
				f.resources = f.resources[1:]
			case "missing queue":
				f.resources = slices.DeleteFunc(f.resources, func(r cfntypes.StackResourceSummary) bool { return aws.ToString(r.ResourceType) == "AWS::SQS::Queue" })
			case "foreign account":
				f.resources[0].PhysicalResourceId = aws.String(strings.Replace(testReview, "123456789012", "999999999999", 1))
			case "foreign region":
				f.resources[0].PhysicalResourceId = aws.String(strings.Replace(testReview, "us-east-1", "us-west-2", 1))
			case "foreign canary", "duplicate canary":
				r := f.resources[0]
				r.LogicalResourceId = aws.String("ResumeCanaryMachine1234ABCD")
				r.PhysicalResourceId = aws.String("arn:aws:states:us-east-1:123456789012:stateMachine:ResumeCanaryMachine")
				if scenario == "foreign canary" {
					r.PhysicalResourceId = aws.String(strings.Replace(aws.ToString(r.PhysicalResourceId), "123456789012", "999999999999", 1))
				} else {
					f.resources = append(f.resources, r)
				}
				f.resources = append(f.resources, r)
			case "extra workflow":
				r := f.resources[0]
				r.LogicalResourceId = aws.String("Unknown1234ABCD")
				f.resources = append(f.resources, r)
			case "extra cluster":
				r := f.resources[7]
				r.LogicalResourceId = aws.String("OtherCluster1234ABCD")
				f.resources = append(f.resources, r)
			case "duplicate":
				f.resources = append(f.resources, f.resources[0])
			case "unowned stack":
				f.stack.Tags[0].Value = aws.String("another-owner")
			case "wrong stack":
				f.stack.StackId = aws.String("arn:aws:cloudformation:us-east-1:123456789012:stack/Foreign/owned")
			case "missing physical":
				f.resources[0].PhysicalResourceId = nil
			case "deleted resource":
				f.resources[0].ResourceStatus = cfntypes.ResourceStatusDeleteComplete
			}
			_, err := ensureStack(context.Background(), c, updateInput(), "new", io.Discard)
			if err == nil || f.executions != 0 {
				t.Fatalf("invalid inventory accepted: %v", err)
			}
			if f.plan != nil && f.deletes != 1 {
				t.Fatal("inventory refusal left an executable update plan")
			}
			for _, event := range f.events {
				if strings.HasPrefix(event, "stop ") {
					t.Fatal("partial inventory used to stop work")
				}
			}
		})
	}
}

func TestReleaseNoopCreateAssetsAndEmptyPlanDoNotStopWork(t *testing.T) {
	for _, scenario := range []string{"exact release", "create", "assets", "empty plan", "unsafe plan"} {
		t.Run(scenario, func(t *testing.T) {
			c, f := newInterruptionCloud(t)
			input := updateInput()
			wantErr := false
			switch scenario {
			case "exact release":
				f.stack.Tags = updateTags(f.stack.Tags, "new")
			case "create":
				f.stack = nil
			case "assets":
				f.stack.StackName = aws.String("MarAssets")
				input.StackName = aws.String("MarAssets")
			case "empty plan":
				f.pages = [][]cfntypes.Change{{}}
				wantErr = true
			case "unsafe plan":
				f.pages = [][]cfntypes.Change{{resourceChange("Data", "AWS::S3::Bucket", cfntypes.ChangeActionRemove, cfntypes.ReplacementFalse)}}
				wantErr = true
			}
			_, err := ensureStack(context.Background(), c, input, "new", io.Discard)
			if (err != nil) != wantErr {
				t.Fatalf("unexpected result %v", err)
			}
			for _, event := range f.events {
				if strings.HasPrefix(event, "stop ") {
					t.Fatal("unexpected interruption")
				}
			}
			if scenario != "assets" && f.executions != 0 {
				t.Fatal("unexpected update")
			}
		})
	}
}

func TestReleaseReportFailureCanRecoverOnExactRerunWithoutStoppingNewWork(t *testing.T) {
	for _, scenario := range []string{"invoke", "handler", "status"} {
		t.Run(scenario, func(t *testing.T) {
			c, f := newInterruptionCloud(t)
			switch scenario {
			case "invoke":
				f.fail = "invoke"
			case "handler":
				f.reportError = "Unhandled"
			case "status":
				f.reportStatus = 202
			}
			_, err := ensureStack(context.Background(), c, updateInput(), "new", io.Discard)
			var typed *Error
			if !errors.As(err, &typed) || typed.Reason != "release_report_failed" || f.executions != 1 || releaseID(f.stack) != "new" {
				t.Fatalf("report failure hidden: %v", err)
			}
			// A new process has no in-memory stop list. Execution markers recover it.
			c.stoppedReviews = nil
			f.fail = ""
			f.reportError = ""
			f.reportStatus = 200
			previousNonces := append([]string(nil), f.nonces...)
			f.events = nil
			f.addExecution(testReview, "new-after-release", sfntypes.ExecutionStatusRunning, "")
			if _, err = ensureStack(context.Background(), c, updateInput(), "new", io.Discard); err != nil {
				t.Fatal(err)
			}
			for _, nonce := range f.nonces[len(previousNonces):] {
				if slices.Contains(previousNonces, nonce) {
					t.Fatal("repair rerun reused transport identity")
				}
			}
			reports := 0
			for _, event := range f.events {
				if strings.HasPrefix(event, "stop ") {
					t.Fatal("exact rerun stopped new work")
				}
				if strings.HasPrefix(event, "report ") {
					reports++
				}
			}
			if reports != 2 || f.executions != 1 {
				t.Fatalf("retry did not recover reports: %v", f.events)
			}
		})
	}
}

func TestReleaseRollbackAndUncertainExecuteNeverReportSuccess(t *testing.T) {
	for _, scenario := range []string{"rollback", "execute error"} {
		t.Run(scenario, func(t *testing.T) {
			c, f := newInterruptionCloud(t)
			f.rollback = scenario == "rollback"
			if scenario == "execute error" {
				f.executeErr = errors.New("lost response")
			}
			if _, err := ensureStack(context.Background(), c, updateInput(), "new", io.Discard); err == nil {
				t.Fatal("failed update accepted")
			}
			for _, event := range f.events {
				if strings.HasPrefix(event, "report ") {
					t.Fatal("report before successful deployment")
				}
			}
		})
	}
}

func TestReleaseUpdateAlsoStopsMuseConnectionWhenPresent(t *testing.T) {
	c, f := newInterruptionCloud(t)
	machine := "arn:aws:states:us-east-1:123456789012:stateMachine:MuseConnection"
	f.resources = append(f.resources, cfntypes.StackResourceSummary{LogicalResourceId: aws.String("MuseConnection1234ABCD"), PhysicalResourceId: aws.String(machine), ResourceType: aws.String("AWS::StepFunctions::StateMachine"), ResourceStatus: cfntypes.ResourceStatusCreateComplete})
	f.addExecution(machine, "active", sfntypes.ExecutionStatusRunning, "")
	if _, err := ensureStack(context.Background(), c, updateInput(), "new", io.Discard); err != nil {
		t.Fatal(err)
	}
	execution := strings.Replace(machine, ":stateMachine:", ":execution:", 1) + ":active"
	stopped := slices.Index(f.events, "stop execution "+execution)
	executed := slices.Index(f.events, "execute")
	if stopped < 0 || executed <= stopped {
		t.Fatalf("Muse login survived release: %v", f.events)
	}
}

func TestReleaseUpdateStopsAndReportsResumeCanaryWhenPresent(t *testing.T) {
	c, f := newInterruptionCloud(t)
	machine := "arn:aws:states:us-east-1:123456789012:stateMachine:ResumeCanaryMachine"
	f.resources = append(f.resources, cfntypes.StackResourceSummary{LogicalResourceId: aws.String("ResumeCanaryMachine1234ABCD"), PhysicalResourceId: aws.String(machine), ResourceType: aws.String("AWS::StepFunctions::StateMachine"), ResourceStatus: cfntypes.ResourceStatusCreateComplete})
	f.addExecution(machine, "active", sfntypes.ExecutionStatusRunning, "")
	if _, err := ensureStack(context.Background(), c, updateInput(), "new", io.Discard); err != nil {
		t.Fatal(err)
	}
	execution := strings.Replace(machine, ":stateMachine:", ":execution:", 1) + ":active"
	stopped := slices.Index(f.events, "stop execution "+execution)
	executed := slices.Index(f.events, "execute")
	reported := slices.Index(f.events, "report "+execution)
	if stopped < 0 || executed <= stopped || reported <= executed {
		t.Fatalf("resume canary was not stopped before the update and reported afterward: %v", f.events)
	}

	// An exact-release rerun must repair the canary Check even without an
	// in-memory list from the invocation that interrupted it.
	f.events = nil
	c.stoppedReviews = nil
	if _, err := ensureStack(context.Background(), c, updateInput(), "new", io.Discard); err != nil {
		t.Fatal(err)
	}
	if slices.Index(f.events, "report "+execution) < 0 {
		t.Fatalf("exact-release retry lost the canary interruption: %v", f.events)
	}
	for _, event := range f.events {
		if strings.HasPrefix(event, "stop ") || event == "execute" {
			t.Fatalf("exact-release retry stopped new work or reapplied the update: %v", f.events)
		}
	}
}

func TestReleaseStopsCatalogWorkflowWithoutReportingGitHubReview(t *testing.T) {
	c, f := newInterruptionCloud(t)
	machine := "arn:aws:states:us-east-1:123456789012:stateMachine:ModelCatalogMachine"
	f.resources = append(f.resources, cfntypes.StackResourceSummary{LogicalResourceId: aws.String("ModelCatalogMachine1234ABCD"), PhysicalResourceId: aws.String(machine), ResourceType: aws.String("AWS::StepFunctions::StateMachine"), ResourceStatus: cfntypes.ResourceStatusCreateComplete})
	f.addExecution(machine, "catalog-refresh", sfntypes.ExecutionStatusRunning, "")
	if err := c.interruptWork(context.Background(), f.stack, "next-release", io.Discard); err != nil {
		t.Fatal(err)
	}
	execution := strings.Replace(machine, ":stateMachine:", ":execution:", 1) + ":catalog-refresh"
	if f.workflows[execution].Status != sfntypes.ExecutionStatusAborted {
		t.Fatal("catalog discovery survived maintenance")
	}
	if c.stoppedReviews[execution] {
		t.Fatal("catalog treated as GitHub review")
	}
}

func TestInterruptionAcceptanceWithoutMatchingSuccessfulReceiptNeverReportsSuccess(t *testing.T) {
	for _, scenario := range []string{"receipt missing", "receipt mismatch", "bucket mismatch"} {
		t.Run(scenario, func(t *testing.T) {
			c, f := newInterruptionCloud(t)
			f.fail = scenario
			var out bytes.Buffer
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			_, err := ensureStack(ctx, c, updateInput(), "new", &out)
			if err == nil || f.executions != 1 {
				t.Fatalf("completion not established: %v", err)
			}
			if strings.Contains(out.String(), "Reported release interruption:") {
				t.Fatalf("enqueue acceptance reported as completion: %s", out.String())
			}
		})
	}
}

func TestReportingQueueMustBeOwnedFIFOInSameRegionAndAccount(t *testing.T) {
	for _, url := range []string{"http://sqs.us-east-1.amazonaws.com/123456789012/status.fifo", "https://sqs.us-west-2.amazonaws.com/123456789012/status.fifo", "https://sqs.us-east-1.amazonaws.com/999999999999/status.fifo", "https://sqs.us-east-1.amazonaws.com/123456789012/status", "https://evil.example/123456789012/status.fifo", "https://sqs.us-east-1.amazonaws.com/123456789012/status.fifo?redirect=1"} {
		t.Run(url, func(t *testing.T) {
			c, f := newInterruptionCloud(t)
			for i := range f.resources {
				if aws.ToString(f.resources[i].ResourceType) == "AWS::SQS::Queue" {
					f.resources[i].PhysicalResourceId = aws.String(url)
				}
			}
			_, err := c.inventory(context.Background(), f.stack)
			if err == nil {
				t.Fatal("foreign queue accepted")
			}
		})
	}
}

func TestInterruptionBatchEnqueuesBeforePollingAndDoesNotWaitOnFirstReceipt(t *testing.T) {
	c, f := newInterruptionCloud(t)
	var firstKey string
	var held []byte
	f.receiptProbe = func(key string) {
		if len(f.nonces) != 2 {
			t.Fatalf("receipt wait began before full repair batch enqueue: sends=%d", len(f.nonces))
		}
		if firstKey == "" {
			firstKey, held = key, f.receipts[key]
			delete(f.receipts, key)
		} else if key != firstKey {
			// The first report is delayed, while a later receipt is ready.
			// Reaching it must not depend on the first report completing.
			f.receipts[firstKey] = held
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var out bytes.Buffer
	if _, err := ensureStack(ctx, c, updateInput(), "new", &out); err != nil {
		t.Fatal(err)
	}
	if len(f.nonces) != 2 || strings.Count(out.String(), "Reported release interruption:") != 2 {
		t.Fatalf("batch not fully confirmed: sends=%d output=%s", len(f.nonces), &out)
	}
}

func TestPartialInterruptionEnqueueFailsWithoutClaimingCompletion(t *testing.T) {
	c, f := newInterruptionCloud(t)
	f.failSendAt = 2
	var out bytes.Buffer
	_, err := ensureStack(context.Background(), c, updateInput(), "new", &out)
	var failure *Error
	if !errors.As(err, &failure) || failure.Reason != "release_report_failed" || !strings.Contains(err.Error(), "keep starts paused") {
		t.Fatalf("partial enqueue did not fail with repair instructions: %v", err)
	}
	if len(f.nonces) != 2 || len(f.receipts) != 1 || strings.Contains(out.String(), "Reported release interruption:") {
		t.Fatalf("partial acceptance claimed completion: sends=%d receipts=%d output=%s", len(f.nonces), len(f.receipts), &out)
	}
	// Explicit exact-release repair may re-report already completed work;
	// it must neither reuse uncertain delivery identities nor stop new work.
	firstNonce := f.nonces[0]
	f.failSendAt = 0
	f.events = nil
	out.Reset()
	if _, err := ensureStack(context.Background(), c, updateInput(), "new", &out); err != nil {
		t.Fatal(err)
	}
	if f.executions != 1 || strings.Count(out.String(), "Reported release interruption:") != 2 {
		t.Fatalf("exact-release repair did not confirm the batch: executes=%d output=%s", f.executions, &out)
	}
	for _, event := range f.events {
		if strings.HasPrefix(event, "stop ") {
			t.Fatal("repair stopped new work")
		}
	}
	for _, nonce := range f.nonces[2:] {
		if nonce == firstNonce {
			t.Fatal("explicit repair reused an earlier transport identity")
		}
	}
}
