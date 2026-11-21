package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/cfn"
	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dt "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

const (
	reviewClusterName = "MultiAgentReviewer-local"
	authDefinition    = "arn:aws:ecs:us-east-1:111122223333:task-definition/MultiAgentReviewerCodexAuthTask:3"
)

func executionNamed(name string) string {
	return "arn:aws:states:us-east-1:111122223333:execution:ReviewMachine49B6703C-local:" + name
}
func taskNamed(name string) string {
	return "arn:aws:ecs:us-east-1:111122223333:task/" + reviewClusterName + "/" + name
}

type fakeExecution struct {
	status  string
	redrive int32
	gone    bool // Step Functions has nothing by this ARN
}
type fakeTask struct {
	cluster, group, startedBy, definition, desired, last string
}

// fakeAWS answers the Step Functions, ECS, SSM and S3 calls the lifecycle
// makes, from its current state.
type fakeAWS struct {
	t          *testing.T
	mu         sync.Mutex
	executions map[string]*fakeExecution
	tasks      map[string]*fakeTask
	added      []string // listing order
	page       int
	deny       map[string]bool // operation → AccessDenied on every call
	denyFirst  map[string]bool // operation → AccessDenied on its first call only
	missing    map[string]bool // DescribeTasks reports these MISSING
	omit       map[string]bool // DescribeTasks leaves these out
	unlisted   map[string]bool // ListTasks no longer shows these; DescribeTasks still does
	reason     map[string]string
	before     func(operation string, call int) // runs under the lock before each call
	calls      map[string]int
	stops      []string // tasks StopTask was asked to stop, refused ones included
	reasons    map[string]string
	batches    []int
	parameter  string
	startFails int    // StartExecution and RunTask answer HTTP 500 this many times
	launch     string // the task RunTask reports launching
}

func newFakeAWS(t *testing.T) *fakeAWS {
	return &fakeAWS{t: t, executions: map[string]*fakeExecution{}, tasks: map[string]*fakeTask{}, page: 100, deny: map[string]bool{}, denyFirst: map[string]bool{}, missing: map[string]bool{}, omit: map[string]bool{}, unlisted: map[string]bool{}, reason: map[string]string{}, calls: map[string]int{}, reasons: map[string]string{}}
}

func (f *fakeAWS) task(arn string, t fakeTask) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t.cluster == "" {
		t.cluster = reviewClusterName
	}
	if _, ok := f.tasks[arn]; !ok {
		f.added = append(f.added, arn)
	}
	f.tasks[arn] = &t
}
func (f *fakeAWS) forget(arn string) {
	delete(f.tasks, arn)
}
func (f *fakeAWS) count(operation string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[operation]
}

func (f *fakeAWS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	target := r.Header.Get("X-Amz-Target")
	operation := target[strings.LastIndex(target, ".")+1:]
	if target == "" && r.Method == http.MethodGet {
		operation = "GetObject"
	}
	f.calls[operation]++
	w.Header().Set("x-amzn-RequestId", fmt.Sprintf("%s-%d", operation, f.calls[operation]))
	if f.before != nil {
		f.before(operation, f.calls[operation])
	}
	var in struct {
		ExecutionArn  string   `json:"executionArn"`
		Cluster       string   `json:"cluster"`
		DesiredStatus string   `json:"desiredStatus"`
		NextToken     string   `json:"nextToken"`
		Tasks         []string `json:"tasks"`
		Task          string   `json:"task"`
		Reason        string   `json:"reason"`
		Machine       string   `json:"stateMachineArn"`
		Name          string   `json:"name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	if operation == "StopTask" {
		f.stops = append(f.stops, in.Task)
	}
	fail := func(code string) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		w.WriteHeader(400)
		fmt.Fprintf(w, `{"__type":%q,"message":"synthetic"}`, code)
	}
	if f.deny[operation] || (f.denyFirst[operation] && f.calls[operation] == 1) {
		fail("AccessDeniedException")
		return
	}
	switch operation {
	case "DescribeExecution":
		x := f.executions[in.ExecutionArn]
		if x == nil || x.gone {
			fail("ExecutionDoesNotExist")
			return
		}
		fmt.Fprintf(w, `{"executionArn":%q,"status":%q,"redriveCount":%d}`, in.ExecutionArn, x.status, x.redrive)
	case "ListTasks":
		var arns []string
		for _, arn := range f.added {
			if t := f.tasks[arn]; t != nil && t.cluster == in.Cluster && t.desired == in.DesiredStatus && !f.unlisted[arn] {
				arns = append(arns, arn)
			}
		}
		start, _ := strconv.Atoi(in.NextToken)
		end := min(start+f.page, len(arns))
		out := map[string]any{"taskArns": arns[start:end]}
		if end < len(arns) {
			out["nextToken"] = strconv.Itoa(end)
		}
		_ = json.NewEncoder(w).Encode(out)
	case "DescribeTasks":
		f.batches = append(f.batches, len(in.Tasks))
		described, failures := []any{}, []any{}
		for _, arn := range in.Tasks {
			t := f.tasks[arn]
			switch {
			case f.omit[arn]:
			case f.reason[arn] != "":
				failures = append(failures, map[string]string{"arn": arn, "reason": f.reason[arn]})
			case f.missing[arn] || t == nil || t.cluster != in.Cluster:
				failures = append(failures, map[string]string{"arn": arn, "reason": "MISSING"})
			default:
				described = append(described, map[string]string{"taskArn": arn, "group": t.group, "startedBy": t.startedBy, "taskDefinitionArn": t.definition, "clusterArn": "arn:aws:ecs:us-east-1:111122223333:cluster/" + t.cluster, "desiredStatus": t.desired, "lastStatus": t.last})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"tasks": described, "failures": failures})
	case "StopTask":
		f.reasons[in.Task] = in.Reason
		if t := f.tasks[in.Task]; t != nil {
			t.desired = "STOPPED"
		}
		fmt.Fprintf(w, `{"task":{"taskArn":%q,"desiredStatus":"STOPPED"}}`, in.Task)
	case "StartExecution":
		// The accepted execution is not shown by DescribeExecution yet.
		if f.startFails > 0 {
			f.startFails--
			w.WriteHeader(500)
			fmt.Fprint(w, `{"__type":"InternalServerError","message":"synthetic"}`)
			return
		}
		fmt.Fprintf(w, `{"executionArn":%q,"startDate":1}`, executionARNForTest(in.Machine, in.Name))
	case "RunTask":
		if f.startFails > 0 {
			f.startFails--
			w.WriteHeader(500)
			fmt.Fprint(w, `{"__type":"ServerException","message":"synthetic"}`)
			return
		}
		fmt.Fprintf(w, `{"tasks":[{"taskArn":%q,"lastStatus":"PROVISIONING"}],"failures":[]}`, f.launch)
	case "GetParameter":
		_ = json.NewEncoder(w).Encode(map[string]any{"Parameter": map[string]string{"Name": "/multi-agent-reviewer/hosted/outputs", "Value": f.parameter}})
	case "GetObject":
		// The schema receipt as the SQL task stores it.
		w.Header().Set("x-amz-server-side-encryption", "aws:kms")
		w.Header().Set("x-amz-server-side-encryption-aws-kms-key-id", "arn:aws:kms:us-east-1:111122223333:key/lifecycle")
		w.Header().Set("x-amz-meta-sha256", "44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a")
		fmt.Fprint(w, `{}`)
	default:
		f.t.Errorf("unexpected AWS call %s", operation)
		fail("UnknownOperationException")
	}
}

type closeRig struct {
	store Store
	fake  *fakeAWS
	a     *AWS
	ctx   context.Context
}

func newCloseRig(t *testing.T) *closeRig {
	t.Helper()
	store, _ := localStore(t)
	fake := newFakeAWS(t)
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	cfg := syntheticConfig(server.URL)
	t.Setenv("MAR_LIFECYCLE_CLUSTER", reviewClusterName)
	a := &AWS{Store: store, Config: cfg, Cache: Cache{Account: "111122223333"}, SFN: sfn.NewFromConfig(cfg), ECS: ecs.NewFromConfig(cfg), SSM: ssm.NewFromConfig(cfg)}
	return &closeRig{store: store, fake: fake, a: a, ctx: context.Background()}
}

// workflow registers an execution whose launch reply was received, with the
// given status in Step Functions.
func (r *closeRig) workflow(t *testing.T, execution, state, status string) maintenance.Writer {
	t.Helper()
	w := maintenance.Writer{ID: maintenance.ExecutionWriterID(execution), Kind: "sfn", Native: execution, Request: `{"name":"x"}`, LaunchState: state}
	if e := r.store.Barrier().Register(r.ctx, w, true); e != nil {
		t.Fatal(e)
	}
	if status != "" {
		r.fake.executions[execution] = &fakeExecution{status: status}
	}
	return w
}

// put writes one item to the lifecycle table as it is stored, independently of
// the code under test.
func (r *closeRig) put(t *testing.T, text, numbers map[string]string) {
	t.Helper()
	item := map[string]dt.AttributeValue{}
	for k, v := range text {
		item[k] = &dt.AttributeValueMemberS{Value: v}
	}
	for k, v := range numbers {
		item[k] = &dt.AttributeValueMemberN{Value: v}
	}
	if _, e := r.store.API.TransactWriteItems(r.ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []dt.TransactWriteItem{{Put: &dt.Put{TableName: aws.String(r.store.Table), Item: item}}}}); e != nil {
		t.Fatal(e)
	}
}

// setTime stands for time passing: it sets a registration's time attribute.
func (r *closeRig) setTime(t *testing.T, id, attribute string, at time.Time) {
	t.Helper()
	if _, e := r.store.API.TransactWriteItems(r.ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []dt.TransactWriteItem{{Update: &dt.Update{TableName: aws.String(r.store.Table), Key: maintenance.Key("writer/" + id), UpdateExpression: aws.String("SET #a=:at"), ExpressionAttributeNames: map[string]string{"#a": attribute}, ExpressionAttributeValues: map[string]dt.AttributeValue{":at": &dt.AttributeValueMemberN{Value: strconv.FormatInt(at.Unix(), 10)}}}}}}); e != nil {
		t.Fatal(e)
	}
}
func (r *closeRig) open(t *testing.T, id string) bool {
	t.Helper()
	_, open, e := r.store.Barrier().Writer(r.ctx, id)
	if e != nil {
		t.Fatal(e)
	}
	return open
}

// The 2026-11-17 incident: a review whose workflow ended days ago, with no
// task left in the cluster, kept every update paused because its retained
// proof had a hole. It is closed from AWS's answer, whatever old receipts the
// table holds, without reading execution history.
func TestEndedWorkflowWithNoTaskIsClosed(t *testing.T) {
	for _, c := range []struct {
		name          string
		oldReceipts   bool
		event         bool
		executionGone bool
	}{
		{name: "pause"},
		{name: "pause with old receipts", oldReceipts: true},
		{name: "end event", event: true},
		{name: "end event with old receipts", oldReceipts: true, event: true},
		{name: "past Step Functions retention", executionGone: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newCloseRig(t)
			execution := executionNamed("x98hptb4xpuqykam")
			// The registration exactly as v0.1.0-alpha.47's launcher left it
			// once StartExecution answered; its ID is "sfn-" and the SHA-256
			// of the execution ARN.
			const id = "sfn-1b7ab626bb0c27bdb8ed7bebfbdca9525cf597bfcc813674b1a2c607f02343ad"
			r.put(t, map[string]string{"pk": "lifecycle-writer", "sk": "writer/" + id, "kind": "sfn", "native": execution, "pin": "c89a148be40e6752261e3038609a4b68de22fa3bfdaf32f884edffb8480b9bbe", "token": "", "definition": "", "task_arn": "", "launch_owner": strings.Repeat("0f", 24), "launch_state": "launched", "launch_request": `{"Input":"{}","Name":"x98hptb4xpuqykam","StateMachineArn":"arn:aws:states:us-east-1:111122223333:stateMachine:ReviewMachine49B6703C-local","TraceHeader":null}`, "rejection_code": "", "launch_request_id": "0b7f6c1e-2f0a-4d55-9d0e-5c1f2b6d8a10", "launch_response": `{"ExecutionArn":"` + execution + `","StartDate":"2026-11-17T03:04:00Z","ResultMetadata":{}}`}, map[string]string{"started": "1763348640", "not_before": "0"})
			w := maintenance.Writer{ID: id}
			r.fake.executions[execution] = &fakeExecution{status: "SUCCEEDED", gone: c.executionGone}
			r.fake.deny["GetExecutionHistory"] = true
			// Another review's task is running in the same cluster.
			r.fake.task(taskNamed("other"), fakeTask{group: executionNamed("other"), desired: "RUNNING", last: "RUNNING"})
			if c.oldReceipts {
				// What v0.1.0-alpha.47 stored for this review, under its keys
				// ("native/" and the SHA-256 of the JSON-quoted ARN): an
				// execution receipt with an attempt whose task list ECS never
				// returned, and the stopped task of its retry.
				r.put(t, map[string]string{"pk": "lifecycle", "sk": "native/aab4f166121da9816bb1752d6472766a6461cf4fd793d4974d03faa197d9cc46", "data": `{"ARN":"` + execution + `","Cluster":"","Definition":"","StartedBy":"","Status":"SUCCEEDED","Group":"","Attempts":[{"ID":197,"Count":1,"NoTasks":false,"Tasks":null},{"ID":200,"Count":1,"NoTasks":false,"Tasks":["` + taskNamed("retry") + `"]}],"CoverageVersion":1,"Input":"{}","Tasks":["` + taskNamed("retry") + `"],"Scheduled":2,"Succeeded":true}`}, nil)
				r.put(t, map[string]string{"pk": "lifecycle", "sk": "native/f57f795db977751c0238992ad986691920e48b6a1835bad37d1fad1a22ccf431", "data": `{"ARN":"` + taskNamed("retry") + `","Cluster":"arn:aws:ecs:us-east-1:111122223333:cluster/MultiAgentReviewer-local","Definition":"","StartedBy":"","Status":"STOPPED","Group":"` + execution + `","Attempts":null,"CoverageVersion":0,"Input":"","Tasks":null,"Scheduled":0,"Succeeded":true}`}, nil)
			}
			if c.event {
				end := events.CloudWatchEvent{Source: "aws.states", Detail: mustJSON(map[string]any{"executionArn": execution, "status": "SUCCEEDED", "redriveCount": 0})}
				if e := r.a.NativeEvent(r.ctx, end); e != nil {
					t.Fatal(e)
				}
			} else if done, _, e := r.a.Drain(r.ctx); e != nil || !done {
				t.Fatalf("Pause did not complete: done=%v error=%v", done, e)
			}
			if r.open(t, w.ID) {
				t.Fatal("the ended review's registration is still open")
			}
			if n := r.fake.count("GetExecutionHistory") + r.fake.count("StopTask"); n != 0 {
				t.Fatalf("closing read execution history or stopped a task (%d calls)", n)
			}
			// From now on a task of the closed review cannot write.
			t.Setenv("MAR_LIFECYCLE_PARENT", execution)
			if e := r.store.Barrier().AuthorizeWrite(r.ctx); e == nil {
				t.Fatal("a task of the closed review may still write")
			}
		})
	}
}

// A running workflow, or one pending a redrive, keeps its registration and
// its tasks: nothing is listed or stopped and Pause just waits.
func TestRunningWorkflowIsLeftAlone(t *testing.T) {
	for _, status := range []string{"RUNNING", "PENDING_REDRIVE"} {
		t.Run(status, func(t *testing.T) {
			r := newCloseRig(t)
			execution := executionNamed("running")
			w := r.workflow(t, execution, "launched", status)
			r.fake.task(taskNamed("review"), fakeTask{group: execution, desired: "RUNNING", last: "RUNNING"})
			done, untracked, e := r.a.Drain(r.ctx)
			if e != nil || done || untracked || !r.open(t, w.ID) {
				t.Fatalf("Drain=%v,%v,%v; open=%v", done, untracked, e, r.open(t, w.ID))
			}
			if r.fake.count("ListTasks")+r.fake.count("StopTask") != 0 {
				t.Fatal("a running workflow's cluster was listed or its task stopped")
			}
		})
	}
}

// A task left running by an ended workflow is stopped once, and its
// registration stays open until ECS reports it STOPPED. A task already
// stopping is not stopped again. Tasks of other workflows, tasks without a
// Group and tasks in another cluster are never stopped and do not keep the
// registration open.
func TestLeftoverTaskOfEndedWorkflowIsStoppedAndAwaited(t *testing.T) {
	r := newCloseRig(t)
	stream := &stopLogStream{}
	old := slog.Default()
	slog.SetDefault(logctx.New(stream, "update"))
	defer slog.SetDefault(old)
	execution := executionNamed("ended")
	w := r.workflow(t, execution, "launched", "FAILED")
	leftover, stopping := taskNamed("leftover"), taskNamed("stopping")
	r.fake.task(leftover, fakeTask{group: execution, desired: "RUNNING", last: "RUNNING"})
	r.fake.task(stopping, fakeTask{group: execution, desired: "STOPPED", last: "DEPROVISIONING"})
	r.fake.task(taskNamed("done"), fakeTask{group: execution, desired: "STOPPED", last: "STOPPED"})
	bystanders := []string{taskNamed("other-review"), taskNamed("no-group"), "arn:aws:ecs:us-east-1:111122223333:task/OtherCluster/same-group"}
	r.fake.task(bystanders[0], fakeTask{group: executionNamed("other"), desired: "RUNNING", last: "RUNNING"})
	r.fake.task(bystanders[1], fakeTask{desired: "RUNNING", last: "RUNNING"})
	r.fake.task(bystanders[2], fakeTask{cluster: "OtherCluster", group: execution, desired: "RUNNING", last: "RUNNING"})

	r.fake.before = func(operation string, _ int) {
		if operation == "StopTask" && stream.stops.Load() != 1 {
			t.Error("StopTask was called before its Warning")
		}
	}
	for pass := 1; pass <= 2; pass++ {
		done, untracked, e := r.a.Drain(r.ctx)
		if e != nil || done || untracked || !r.open(t, w.ID) {
			t.Fatalf("pass %d: Drain=%v,%v,%v; open=%v", pass, done, untracked, e, r.open(t, w.ID))
		}
		if strings.Join(r.fake.stops, ",") != leftover {
			t.Fatalf("pass %d: stopped %v, want only %s once", pass, r.fake.stops, leftover)
		}
	}
	if r.fake.reasons[leftover] != "MAR: workflow ended has ended" {
		t.Fatalf("stop reason %q does not name the ended workflow", r.fake.reasons[leftover])
	}
	r.fake.task(leftover, fakeTask{group: execution, desired: "STOPPED", last: "STOPPED"})
	r.fake.task(stopping, fakeTask{group: execution, desired: "STOPPED", last: "STOPPED"})
	if done, _, e := r.a.Drain(r.ctx); e != nil || !done || r.open(t, w.ID) {
		t.Fatalf("Pause did not complete once ECS reported the tasks stopped: done=%v error=%v", done, e)
	}
	if len(r.fake.stops) != 1 {
		t.Fatalf("stopped %v; bystanders must never be stopped", r.fake.stops)
	}
	var stops []map[string]any
	for _, line := range logctxtest.Lines(t, stream.Bytes()) {
		if line["msg"] == "stop_requested" {
			stops = append(stops, line)
		}
	}
	if len(stops) != 1 || stops[0]["reason"] != "workflow_ended" || stops[0]["target"] != "task" ||
		stops[0]["level"] != "WARN" || stops[0]["target_task_arn"] != leftover || stops[0]["output_saved"] != nil {
		t.Fatalf("unexpected stop logs: %v", stops)
	}
	logbudgettest.Check(t, logbudget.StopRequest, stream.Bytes())
}

type stopLogStream struct {
	bytes.Buffer
	stops atomic.Int32
}

func (w *stopLogStream) Write(p []byte) (int, error) {
	n, err := w.Buffer.Write(p)
	if bytes.Contains(p, []byte(`"msg":"stop_requested"`)) {
		w.stops.Add(1)
	}
	return n, err
}

// The status is read again immediately before stopping; a workflow that is
// running again, pending a redrive or redriven since the first read has its
// tasks left alone.
func TestNothingIsStoppedWhenTheWorkflowChangesBeforeTheStop(t *testing.T) {
	for _, c := range []struct {
		name    string
		status  string
		redrive int32
	}{
		{"running again", "RUNNING", 0},
		{"pending redrive", "PENDING_REDRIVE", 0},
		{"redriven and ended again", "FAILED", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			stream := &stopLogStream{}
			old := slog.Default()
			slog.SetDefault(logctx.New(stream, "update"))
			defer slog.SetDefault(old)
			r := newCloseRig(t)
			execution := executionNamed("redriven")
			w := r.workflow(t, execution, "launched", "FAILED")
			r.fake.task(taskNamed("task"), fakeTask{group: execution, desired: "RUNNING", last: "RUNNING"})
			r.fake.before = func(operation string, call int) {
				if operation == "DescribeExecution" && call == 2 {
					r.fake.executions[execution] = &fakeExecution{status: c.status, redrive: c.redrive}
				}
			}
			done, _, e := r.a.Drain(r.ctx)
			if e != nil || done || !r.open(t, w.ID) || len(r.fake.stops) != 0 || r.fake.count("DescribeExecution") != 2 || stream.stops.Load() != 0 {
				t.Fatalf("Drain=%v,%v; stops=%v reads=%d", done, e, r.fake.stops, r.fake.count("DescribeExecution"))
			}
		})
	}
}

// A task that ECS reports MISSING is gone only if a second listing no longer
// shows it.
func TestMissingTasksInTheInventory(t *testing.T) {
	gone, late := taskNamed("gone"), taskNamed("late")
	for _, c := range []struct {
		name    string
		setup   func(*closeRig, string)
		done    bool
		problem string // in the error, if any
	}{
		{name: "missing and no longer listed", setup: func(r *closeRig, _ string) {
			r.fake.missing[gone] = true
			r.fake.before = func(operation string, call int) {
				if operation == "DescribeTasks" {
					r.fake.forget(gone)
				}
			}
		}, done: true},
		{name: "missing but still listed", setup: func(r *closeRig, _ string) { r.fake.missing[gone] = true }, problem: "ECS lists but cannot describe " + gone},
		{name: "this workflow's task first seen in the second listing", setup: func(r *closeRig, execution string) {
			r.fake.missing[gone] = true
			r.fake.before = func(operation string, call int) {
				if operation == "DescribeTasks" && call == 1 {
					r.fake.forget(gone)
					r.fake.added = append(r.fake.added, late)
					r.fake.tasks[late] = &fakeTask{cluster: reviewClusterName, group: execution, desired: "STOPPED", last: "STOPPED"}
				}
			}
		}},
		{name: "another workflow's task first seen in the second listing", setup: func(r *closeRig, _ string) {
			r.fake.missing[gone] = true
			r.fake.before = func(operation string, call int) {
				if operation == "DescribeTasks" && call == 1 {
					r.fake.forget(gone)
					r.fake.added = append(r.fake.added, late)
					r.fake.tasks[late] = &fakeTask{cluster: reviewClusterName, group: executionNamed("other"), desired: "RUNNING", last: "RUNNING"}
				}
			}
		}, done: true},
		{name: "omitted without a failure", setup: func(r *closeRig, _ string) { r.fake.omit[gone] = true }, problem: "ECS did not describe " + gone},
		{name: "another failure reason", setup: func(r *closeRig, _ string) { r.fake.reason[gone] = "UNAVAILABLE" }, problem: "ECS reported UNAVAILABLE for " + gone},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newCloseRig(t)
			execution := executionNamed("ended")
			w := r.workflow(t, execution, "launched", "SUCCEEDED")
			r.fake.task(gone, fakeTask{group: executionNamed("unknown"), desired: "STOPPED", last: "STOPPED"})
			c.setup(r, execution)
			done, _, e := r.a.Drain(r.ctx)
			if done != c.done || r.open(t, w.ID) == c.done || (e != nil) != (c.problem != "") {
				t.Fatalf("Drain=%v,%v; open=%v", done, e, r.open(t, w.ID))
			}
			if c.problem != "" {
				shown := SafeDiagnostic(e)
				for _, want := range []string{execution, c.problem, "ecs:DescribeTasks"} {
					if !strings.Contains(shown, want) {
						t.Fatalf("%q does not mention %q", shown, want)
					}
				}
			}
			if len(r.fake.stops) != 0 {
				t.Fatalf("stopped %v", r.fake.stops)
			}
			if c.name == "this workflow's task first seen in the second listing" {
				// The next pass sees it in its first listing, stopped.
				if done, _, e := r.a.Drain(r.ctx); e != nil || !done {
					t.Fatalf("next pass: Drain=%v,%v", done, e)
				}
			}
		})
	}
}

// Both listings are paginated and tasks are described at most 100 at a time.
func TestInventoryPaginatesAndDescribesInBatches(t *testing.T) {
	r := newCloseRig(t)
	execution := executionNamed("ended")
	w := r.workflow(t, execution, "launched", "SUCCEEDED")
	for i := range 230 {
		r.fake.task(taskNamed(fmt.Sprintf("other-%03d", i)), fakeTask{group: executionNamed("other"), desired: "RUNNING", last: "RUNNING"})
	}
	leftover := taskNamed("leftover")
	r.fake.task(leftover, fakeTask{group: execution, desired: "RUNNING", last: "RUNNING"})
	for i := range 120 {
		r.fake.task(taskNamed(fmt.Sprintf("stopped-%03d", i)), fakeTask{group: executionNamed("old"), desired: "STOPPED", last: "STOPPED"})
	}
	done, _, e := r.a.Drain(r.ctx)
	if e != nil || done || !r.open(t, w.ID) || strings.Join(r.fake.stops, ",") != leftover {
		t.Fatalf("Drain=%v,%v; stops=%v", done, e, r.fake.stops)
	}
	described := 0
	for _, n := range r.fake.batches {
		if n > 100 {
			t.Fatalf("described %d tasks in one call", n)
		}
		described += n
	}
	if described != 351 || r.fake.count("ListTasks") != 5 {
		t.Fatalf("described %d tasks in %d listings; want all 351 across 3+2 pages", described, r.fake.count("ListTasks"))
	}
}

// ExecutionDoesNotExist means not running for a registration whose launch is
// confirmed. For one whose launch reply was lost, Step Functions' answer cannot
// tell a launch that never happened from one that ended, so the registration
// stays open and Pause fails naming it.
func TestExecutionThatStepFunctionsDoesNotHave(t *testing.T) {
	for _, state := range []string{"launched", "pending", "uncertain"} {
		t.Run(state, func(t *testing.T) {
			r := newCloseRig(t)
			execution := executionNamed("absent")
			w := r.workflow(t, execution, state, "")
			done, _, e := r.a.Drain(r.ctx)
			if state == "launched" {
				if e != nil || !done || r.open(t, w.ID) {
					t.Fatalf("Drain=%v,%v", done, e)
				}
				return
			}
			shown := SafeDiagnostic(e)
			if done || !r.open(t, w.ID) || !strings.Contains(shown, "Step Functions reports no execution "+execution) || !strings.Contains(shown, "reply to its launch was lost") || !strings.Contains(shown, w.ID) {
				t.Fatalf("Drain=%v, %q", done, shown)
			}
			if r.fake.count("ListTasks") != 0 {
				t.Fatal("an unconfirmed launch was settled from the cluster")
			}
		})
	}
}

// A failed AWS read or stop is an explicit error for the registration it
// belongs to, shown with the AWS code and what to check; every other
// registration is still settled.
func TestAWSFailureIsReportedForItsRegistrationOnly(t *testing.T) {
	for _, c := range []struct {
		operation string
		check     []string
	}{
		{"DescribeExecution", []string{"could not read the status of workflow", "states:DescribeExecution"}},
		{"GetParameter", []string{"could not find the review cluster", "/multi-agent-reviewer/hosted/outputs", "ssm:GetParameter"}},
		{"ListTasks", []string{"ecs:ListTasks"}},
		{"DescribeTasks", []string{"ecs:DescribeTasks"}},
		{"StopTask", []string{"could not stop task", "ecs:StopTask"}},
	} {
		t.Run(c.operation, func(t *testing.T) {
			r := newCloseRig(t)
			if c.operation == "GetParameter" {
				t.Setenv("MAR_LIFECYCLE_CLUSTER", "")
				r.fake.parameter = `{"clusterName":"` + reviewClusterName + `"}`
			}
			// Writers are settled in ID order; the failing call is the first.
			names := []string{"one", "two"}
			sort.Slice(names, func(i, j int) bool {
				return maintenance.ExecutionWriterID(executionNamed(names[i])) < maintenance.ExecutionWriterID(executionNamed(names[j]))
			})
			failing, healthy := executionNamed(names[0]), executionNamed(names[1])
			bad := r.workflow(t, failing, "launched", "FAILED")
			good := r.workflow(t, healthy, "launched", "SUCCEEDED")
			r.fake.task(taskNamed("other"), fakeTask{group: executionNamed("other"), desired: "RUNNING", last: "RUNNING"})
			if c.operation == "StopTask" {
				// Every stop is attempted even after one is refused.
				r.fake.task(taskNamed("a"), fakeTask{group: failing, desired: "RUNNING", last: "RUNNING"})
				r.fake.task(taskNamed("b"), fakeTask{group: failing, desired: "RUNNING", last: "RUNNING"})
			}
			r.fake.denyFirst[c.operation] = true
			done, _, e := r.a.Drain(r.ctx)
			if done || e == nil || !r.open(t, bad.ID) || r.open(t, good.ID) {
				t.Fatalf("Drain=%v,%v; failing open=%v, healthy open=%v", done, e, r.open(t, bad.ID), r.open(t, good.ID))
			}
			shown := SafeDiagnostic(e)
			for _, want := range append([]string{failing, "AWS AccessDeniedException", "Start the update again"}, c.check...) {
				if !strings.Contains(shown, want) {
					t.Fatalf("%q does not mention %q", shown, want)
				}
			}
			if strings.Contains(shown, healthy) {
				t.Fatalf("%q blames the healthy workflow", shown)
			}
			if c.operation == "StopTask" && len(r.fake.stops) != 2 {
				t.Fatalf("stops attempted: %v; want both", r.fake.stops)
			}
		})
	}
}

// A directly launched task (a provider sign-in) is legitimate work while it
// runs: it is waited for, never stopped.
func TestDirectlyLaunchedTask(t *testing.T) {
	token := strings.Repeat("7", 64)
	auth := taskNamed("auth")
	for _, c := range []struct {
		name, kind, state, arn string
		task                   *fakeTask
		missing                bool
		done                   bool
		problem                string
	}{
		{name: "running", kind: "ecs-request", state: "launched", arn: auth, task: &fakeTask{desired: "RUNNING", last: "RUNNING"}},
		{name: "stopped", kind: "ecs-request", state: "launched", arn: auth, task: &fakeTask{desired: "STOPPED", last: "STOPPED"}, done: true},
		{name: "forgotten by ECS", kind: "ecs-request", state: "launched", arn: auth, done: true},
		{name: "missing but still listed", kind: "ecs-request", state: "launched", arn: auth, task: &fakeTask{desired: "STOPPED", last: "STOPPED"}, missing: true, problem: "ECS lists but cannot describe " + auth},
		{name: "known ARN, reply lost, running", kind: "ecs-request", state: "pending", arn: auth, task: &fakeTask{desired: "RUNNING", last: "RUNNING"}},
		{name: "known ARN, reply lost, stopped", kind: "ecs-request", state: "uncertain", arn: auth, task: &fakeTask{desired: "STOPPED", last: "STOPPED"}, done: true},
		{name: "known ARN, reply lost, forgotten by ECS", kind: "ecs-request", state: "pending", arn: auth, done: true},
		{name: "known ARN, reply uncertain, forgotten by ECS", kind: "ecs-request", state: "uncertain", arn: auth, done: true},
		{name: "found by token running", kind: "ecs-request", state: "uncertain", task: &fakeTask{desired: "RUNNING", last: "RUNNING"}},
		{name: "found by token stopped", kind: "ecs-request", state: "uncertain", task: &fakeTask{desired: "STOPPED", last: "STOPPED"}, done: true},
		{name: "not found by token", kind: "ecs-request", state: "uncertain", problem: "ECS shows no task launched by registration"},
		{name: "earlier release's task registration stopped", kind: "ecs", task: &fakeTask{desired: "STOPPED", last: "STOPPED"}, done: true},
		{name: "earlier release's task registration running", kind: "ecs", task: &fakeTask{desired: "RUNNING", last: "RUNNING"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newCloseRig(t)
			w := maintenance.Writer{ID: "ecs-auth", Kind: c.kind, Native: reviewClusterName, Token: token, Definition: authDefinition, TaskARN: c.arn, Request: `{"clientToken":"x"}`, LaunchState: c.state}
			if c.kind == "ecs" {
				w = maintenance.Writer{ID: "ecs-auth", Kind: "ecs", Native: auth}
			}
			if e := r.store.Barrier().Register(r.ctx, w, true); e != nil {
				t.Fatal(e)
			}
			if c.task != nil {
				c.task.startedBy, c.task.definition = token[:36], authDefinition
				r.fake.task(auth, *c.task)
			}
			r.fake.missing[auth] = c.missing
			// Another sign-in, with another token, is running.
			r.fake.task(taskNamed("other-auth"), fakeTask{startedBy: strings.Repeat("8", 36), definition: authDefinition, desired: "RUNNING", last: "RUNNING"})
			done, _, e := r.a.Drain(r.ctx)
			if done != c.done || r.open(t, w.ID) == c.done || (e != nil) != (c.problem != "") || len(r.fake.stops) != 0 {
				t.Fatalf("Drain=%v,%v; open=%v stops=%v", done, e, r.open(t, w.ID), r.fake.stops)
			}
			if c.problem != "" && (!strings.Contains(SafeDiagnostic(e), c.problem) || !strings.Contains(SafeDiagnostic(e), w.ID)) {
				t.Fatalf("%q does not mention %q", SafeDiagnostic(e), c.problem)
			}
			if c.name == "found by token stopped" {
				// A re-entered launch returns the identity found.
				if row := readWriter(t, r.store, w.ID); row["task_arn"] != auth {
					t.Fatalf("task identity not recorded: %+v", row)
				}
			}
		})
	}
}

// A task's STOPPED event settles the registration it belongs to and no other,
// counting its own task as stopped while DescribeTasks still lags.
func TestTaskStoppedEventSettlesOnlyItsRegistration(t *testing.T) {
	r := newCloseRig(t)
	execution, other := executionNamed("ended"), executionNamed("also-ended")
	w := r.workflow(t, execution, "launched", "SUCCEEDED")
	untouched := r.workflow(t, other, "launched", "SUCCEEDED")
	finalizer := taskNamed("finalizer")
	// ECS still describes the task as running when its STOPPED event arrives.
	r.fake.task(finalizer, fakeTask{group: execution, desired: "RUNNING", last: "RUNNING"})
	token := strings.Repeat("9", 64)
	auth := maintenance.Writer{ID: "ecs-auth", Kind: "ecs-request", Native: reviewClusterName, Token: token, Definition: authDefinition, Request: `{"clientToken":"x"}`, LaunchState: "uncertain"}
	if e := r.store.Barrier().Register(r.ctx, auth, true); e != nil {
		t.Fatal(e)
	}
	stopped := events.CloudWatchEvent{Source: "aws.ecs", Detail: mustJSON(map[string]any{"taskArn": finalizer, "group": execution, "clusterArn": "arn:aws:ecs:us-east-1:111122223333:cluster/" + reviewClusterName, "lastStatus": "STOPPED", "desiredStatus": "STOPPED"})}
	if e := r.a.NativeEvent(r.ctx, stopped); e != nil {
		t.Fatal(e)
	}
	if r.open(t, w.ID) || !r.open(t, untouched.ID) || !r.open(t, auth.ID) || len(r.fake.stops) != 0 {
		t.Fatalf("open: own=%v other=%v auth=%v; stops=%v", r.open(t, w.ID), r.open(t, untouched.ID), r.open(t, auth.ID), r.fake.stops)
	}
	// A sign-in task's STOPPED event settles the sign-in registration, which
	// lost its launch reply, from the task the event names.
	signIn := taskNamed("sign-in")
	stopped = events.CloudWatchEvent{Source: "aws.ecs", Detail: mustJSON(map[string]any{"taskArn": signIn, "startedBy": token[:36], "taskDefinitionArn": authDefinition, "clusterArn": "arn:aws:ecs:us-east-1:111122223333:cluster/" + reviewClusterName, "lastStatus": "STOPPED", "containers": []any{map[string]int{"exitCode": 0}}})}
	if e := r.a.NativeEvent(r.ctx, stopped); e != nil {
		t.Fatal(e)
	}
	if r.open(t, auth.ID) || !r.open(t, untouched.ID) || readWriter(t, r.store, auth.ID)["task_arn"] != signIn {
		t.Fatalf("sign-in open=%v other open=%v", r.open(t, auth.ID), r.open(t, untouched.ID))
	}
}

// A Step Functions end event asks Step Functions: a read that still shows the
// execution running at the event's redrive count is lagging and the event is
// retried; a read showing a later redrive makes the event stale.
func TestWorkflowEndEvent(t *testing.T) {
	for _, c := range []struct {
		name    string
		status  string
		redrive int32
		fails   bool
	}{
		{"lagging read", "RUNNING", 1, true},
		{"stale event, running", "RUNNING", 2, false},
		{"stale event, ended again", "FAILED", 2, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newCloseRig(t)
			execution := executionNamed("redriven")
			w := r.workflow(t, execution, "launched", c.status)
			r.fake.executions[execution].redrive = c.redrive
			end := events.CloudWatchEvent{Source: "aws.states", Detail: mustJSON(map[string]any{"executionArn": execution, "status": "FAILED", "redriveCount": 1})}
			e := r.a.NativeEvent(r.ctx, end)
			if (e != nil) != c.fails || !r.open(t, w.ID) || r.fake.count("ListTasks") != 0 {
				t.Fatalf("NativeEvent=%v; open=%v listings=%d", e, r.open(t, w.ID), r.fake.count("ListTasks"))
			}
		})
	}
}

// Events for work that has no registration change nothing and ask AWS
// nothing.
func TestUnrelatedEventsDoNothing(t *testing.T) {
	r := newCloseRig(t)
	w := r.workflow(t, executionNamed("ended"), "launched", "SUCCEEDED")
	for _, event := range []events.CloudWatchEvent{
		{Source: "aws.states", Detail: mustJSON(map[string]any{"executionArn": executionNamed("unregistered"), "status": "SUCCEEDED"})},
		{Source: "aws.ecs", Detail: mustJSON(map[string]any{"taskArn": taskNamed("family"), "group": "family:MultiAgentReviewerReviewTask", "lastStatus": "STOPPED"})},
		{Source: "aws.ecs", Detail: mustJSON(map[string]any{"taskArn": taskNamed("unregistered"), "group": executionNamed("unregistered"), "lastStatus": "STOPPED"})},
	} {
		if e := r.a.NativeEvent(r.ctx, event); e != nil {
			t.Fatal(e)
		}
	}
	if !r.open(t, w.ID) || len(r.fake.calls) != 0 {
		t.Fatalf("open=%v; AWS calls %v", r.open(t, w.ID), r.fake.calls)
	}
}

// Schema provisioning launches its SQL task with a launch token in StartedBy.
// The task's STOPPED event keeps its identity and result, which provisioning
// reads when the launch reply was lost and ECS has forgotten the task.
func TestStoppedSQLTaskReceiptServesProvisioning(t *testing.T) {
	r := newCloseRig(t)
	before, _ := r.store.Read(r.ctx)
	after := before
	after.Binding.Setup = true
	if e := r.store.Save(r.ctx, before, after); e != nil {
		t.Fatal(e)
	}
	server := httptest.NewServer(r.fake)
	defer server.Close()
	r.a.Cache = Cache{API: s3.NewFromConfig(syntheticConfig(server.URL), func(o *s3.Options) { o.UsePathStyle = true }), Bucket: "lifecycle-cache", Account: "111122223333", KeyARN: "arn:aws:kms:us-east-1:111122223333:key/lifecycle"}
	sql := SQLTask{Cluster: reviewClusterName, Definition: "arn:aws:ecs:us-east-1:111122223333:task-definition/MultiAgentReviewerLifecycleSQL:2"}
	event := cfn.Event{RequestType: cfn.RequestCreate, StackID: before.Binding.AppStack, RequestID: "schema-lost-reply", ResourceProperties: map[string]interface{}{"SQLTask": string(mustJSON(sql))}}
	key := "provision/" + fingerprint(event.StackID+event.RequestID)
	// The launch was sent and its reply lost: no task identity is recorded.
	pending := provisionTask{Request: event.RequestID, Stack: event.StackID, Token: fingerprint(event.StackID + event.RequestID), Task: sql, Receipt: "initialization/" + fingerprint(event.StackID+event.RequestID) + ".json"}
	if e := r.store.Record(r.ctx, key, pending, nil); e != nil {
		t.Fatal(e)
	}
	task := taskNamed("schema")
	stopped := events.CloudWatchEvent{Source: "aws.ecs", Detail: mustJSON(map[string]any{"taskArn": task, "group": event.StackID, "startedBy": pending.Token[:36], "taskDefinitionArn": sql.Definition, "clusterArn": clusterARN("us-east-1", "111122223333", reviewClusterName), "lastStatus": "STOPPED", "containers": []any{map[string]int{"exitCode": 0}}})}
	if e := r.a.NativeEvent(r.ctx, stopped); e != nil {
		t.Fatal(e)
	}
	_, out, e := r.a.SchemaProvision(r.ctx, event)
	if e != nil || out["SchemaReceipt"] != pending.Receipt {
		t.Fatalf("provisioning did not read the stopped task's receipt: %v %v", out, e)
	}
	if n := r.fake.count("ListTasks") + r.fake.count("DescribeTasks"); n != 0 {
		t.Fatalf("provisioning asked ECS %d times for a task it has forgotten", n)
	}
}

// The status is read again before each stop: once a redrive shows, no further
// task is stopped.
func TestEveryStopRereadsTheWorkflowStatus(t *testing.T) {
	r := newCloseRig(t)
	execution := executionNamed("ended")
	w := r.workflow(t, execution, "launched", "FAILED")
	first, second := taskNamed("first"), taskNamed("second")
	r.fake.task(first, fakeTask{group: execution, desired: "RUNNING", last: "RUNNING"})
	r.fake.task(second, fakeTask{group: execution, desired: "RUNNING", last: "RUNNING"})
	r.fake.before = func(operation string, call int) {
		if operation == "StopTask" {
			// Redriven right after the first stop.
			r.fake.executions[execution] = &fakeExecution{status: "RUNNING", redrive: 1}
		}
	}
	done, _, e := r.a.Drain(r.ctx)
	if e != nil || done || !r.open(t, w.ID) || strings.Join(r.fake.stops, ",") != first {
		t.Fatalf("Drain=%v,%v; stops=%v, want only %s", done, e, r.fake.stops, first)
	}
}

// Only SUCCEEDED, FAILED, TIMED_OUT and ABORTED count as ended; a status MAR
// does not know is an error for that registration.
func TestUnknownWorkflowStatusIsAnError(t *testing.T) {
	for _, status := range []string{"", "WAITING"} {
		t.Run("status "+status, func(t *testing.T) {
			r := newCloseRig(t)
			execution := executionNamed("odd")
			w := r.workflow(t, execution, "launched", "")
			r.fake.executions[execution] = &fakeExecution{status: status}
			done, _, e := r.a.Drain(r.ctx)
			shown := SafeDiagnostic(e)
			if done || !r.open(t, w.ID) || !strings.Contains(shown, execution) || !strings.Contains(shown, "does not know as running or ended") || r.fake.count("ListTasks") != 0 {
				t.Fatalf("Drain=%v, %q", done, shown)
			}
		})
	}
}

// A STOPPED event's own task counts as stopped only in the registration's
// cluster, and needs no description from ECS there.
func TestStoppedEventsOwnTask(t *testing.T) {
	review := "arn:aws:ecs:us-east-1:111122223333:cluster/" + reviewClusterName
	elsewhere := "arn:aws:ecs:us-east-1:111122223333:cluster/OtherCluster"
	for _, c := range []struct {
		name, cluster string
		missing       bool
		closed        bool
	}{
		{name: "described as running", cluster: review, closed: true},
		{name: "listed but described MISSING", cluster: review, missing: true, closed: true},
		{name: "event from another cluster", cluster: elsewhere},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newCloseRig(t)
			execution := executionNamed("ended")
			w := r.workflow(t, execution, "launched", "SUCCEEDED")
			finalizer := taskNamed("finalizer")
			r.fake.task(finalizer, fakeTask{group: execution, desired: "RUNNING", last: "RUNNING"})
			r.fake.missing[finalizer] = c.missing
			stopped := events.CloudWatchEvent{Source: "aws.ecs", Detail: mustJSON(map[string]any{"taskArn": finalizer, "group": execution, "clusterArn": c.cluster, "lastStatus": "STOPPED"})}
			e := r.a.NativeEvent(r.ctx, stopped)
			if e != nil || r.open(t, w.ID) == c.closed {
				t.Fatalf("NativeEvent=%v; open=%v", e, r.open(t, w.ID))
			}
			if c.closed && (len(r.fake.stops) != 0 || r.fake.count("DescribeTasks") != 0) {
				t.Fatalf("the event's own task was described or stopped: stops=%v describes=%d", r.fake.stops, r.fake.count("DescribeTasks"))
			}
		})
	}
	t.Run("sign-in event from another cluster", func(t *testing.T) {
		r := newCloseRig(t)
		token := strings.Repeat("9", 64)
		auth := maintenance.Writer{ID: "ecs-auth", Kind: "ecs-request", Native: reviewClusterName, Token: token, Definition: authDefinition, Request: `{"clientToken":"x"}`, LaunchState: "uncertain"}
		if e := r.store.Barrier().Register(r.ctx, auth, true); e != nil {
			t.Fatal(e)
		}
		foreign := "arn:aws:ecs:us-east-1:111122223333:task/OtherCluster/sign-in"
		stopped := events.CloudWatchEvent{Source: "aws.ecs", Detail: mustJSON(map[string]any{"taskArn": foreign, "startedBy": token[:36], "taskDefinitionArn": authDefinition, "clusterArn": elsewhere, "lastStatus": "STOPPED"})}
		if e := r.a.NativeEvent(r.ctx, stopped); e == nil || !r.open(t, auth.ID) || readWriter(t, r.store, auth.ID)["task_arn"] != "" {
			t.Fatalf("a task in another cluster settled the sign-in: error=%v open=%v", e, r.open(t, auth.ID))
		}
	})
}

// countingAPI counts the lifecycle rows that queries read, filtered or not.
type countingAPI struct {
	maintenance.API
	rows *int
}

func (c countingAPI) Query(ctx context.Context, in *dynamodb.QueryInput, options ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	out, e := c.API.Query(ctx, in, options...)
	if out != nil {
		*c.rows += int(out.ScannedCount)
	}
	return out, e
}

// A sign-in task's STOPPED event reads only directly launched registrations,
// not every retained workflow registration.
func TestSignInEventReadsOnlyTaskRegistrations(t *testing.T) {
	r := newCloseRig(t)
	for i := range 20 {
		w := r.workflow(t, executionNamed(fmt.Sprintf("old-%02d", i)), "launched", "")
		if e := r.store.Barrier().Finish(r.ctx, w.ID); e != nil {
			t.Fatal(e)
		}
	}
	token := strings.Repeat("9", 64)
	auth := maintenance.Writer{ID: "ecs-auth", Kind: "ecs-request", Native: reviewClusterName, Token: token, Definition: authDefinition, Request: `{"clientToken":"x"}`, LaunchState: "launched", TaskARN: taskNamed("sign-in")}
	if e := r.store.Barrier().Register(r.ctx, auth, true); e != nil {
		t.Fatal(e)
	}
	rows := 0
	r.a.Store = Store{API: countingAPI{API: r.store.API, rows: &rows}, Table: r.store.Table}
	stopped := events.CloudWatchEvent{Source: "aws.ecs", Detail: mustJSON(map[string]any{"taskArn": taskNamed("sign-in"), "startedBy": token[:36], "taskDefinitionArn": authDefinition, "clusterArn": "arn:aws:ecs:us-east-1:111122223333:cluster/" + reviewClusterName, "lastStatus": "STOPPED"})}
	if e := r.a.NativeEvent(r.ctx, stopped); e != nil || r.open(t, auth.ID) {
		t.Fatalf("NativeEvent=%v; open=%v", e, r.open(t, auth.ID))
	}
	if rows != 1 {
		t.Fatalf("the event read %d registration rows, want only the sign-in's", rows)
	}
}

// A schema task receipt exactly as v0.1.0-alpha.47 stored it is read by
// provisioning when the launch reply was lost and ECS has forgotten the task.
func TestProvisioningReadsAnEarlierReleasesSQLTaskReceipt(t *testing.T) {
	r := newCloseRig(t)
	before, _ := r.store.Read(r.ctx)
	after := before
	after.Binding.Setup = true
	if e := r.store.Save(r.ctx, before, after); e != nil {
		t.Fatal(e)
	}
	server := httptest.NewServer(r.fake)
	defer server.Close()
	r.a.Cache = Cache{API: s3.NewFromConfig(syntheticConfig(server.URL), func(o *s3.Options) { o.UsePathStyle = true }), Bucket: "lifecycle-cache", Account: "111122223333", KeyARN: "arn:aws:kms:us-east-1:111122223333:key/lifecycle"}
	sql := SQLTask{Cluster: reviewClusterName, Definition: "arn:aws:ecs:us-east-1:111122223333:task-definition/MultiAgentReviewerLifecycleSQL:2"}
	event := cfn.Event{RequestType: cfn.RequestCreate, StackID: before.Binding.AppStack, RequestID: "schema-earlier-release", ResourceProperties: map[string]interface{}{"SQLTask": string(mustJSON(sql))}}
	token := strings.Repeat("5", 64)
	pending := provisionTask{Request: event.RequestID, Stack: event.StackID, Token: token, Task: sql, Receipt: "initialization/earlier.json"}
	if e := r.store.Record(r.ctx, "provision/"+fingerprint(event.StackID+event.RequestID), pending, nil); e != nil {
		t.Fatal(e)
	}
	task := taskNamed("schema")
	receipt := `{"ARN":"` + task + `","Cluster":"arn:aws:ecs:us-east-1:111122223333:cluster/MultiAgentReviewer-local","Definition":"` + sql.Definition + `","StartedBy":"` + token[:36] + `","Status":"STOPPED","Group":"app","Attempts":null,"CoverageVersion":0,"Input":"","Tasks":null,"Scheduled":0,"Succeeded":true}`
	// Keys: the SHA-256 of the JSON-encoded task ARN, and of the JSON-encoded
	// cluster, definition and launch token joined by NUL.
	r.put(t, map[string]string{"pk": "lifecycle", "sk": "native/b639112bf34de1ee9641b5cc05a80e2c97b1d8a88338ffc91863fcfb5db4ea01", "data": receipt}, nil)
	r.put(t, map[string]string{"pk": "lifecycle", "sk": "native-token/a65bd308a837aa66c242a755483b5e5232d43acb59922522f4e59c45bff6b5d2", "data": receipt}, nil)
	_, out, e := r.a.SchemaProvision(r.ctx, event)
	if e != nil || out["SchemaReceipt"] != pending.Receipt {
		t.Fatalf("provisioning did not read the earlier release's receipt: %v %v", out, e)
	}
	if n := r.fake.count("ListTasks") + r.fake.count("DescribeTasks"); n != 0 {
		t.Fatalf("provisioning asked ECS %d times for a task it has forgotten", n)
	}
}

// A redrive can start while the cluster is read, before ECS lists its first
// task: the status is read again before the registration is finished.
func TestFinishingRereadsTheWorkflowStatus(t *testing.T) {
	r := newCloseRig(t)
	execution := executionNamed("ended")
	w := r.workflow(t, execution, "launched", "FAILED")
	r.fake.before = func(operation string, call int) {
		if operation == "ListTasks" && call == 1 {
			r.fake.executions[execution] = &fakeExecution{status: "RUNNING", redrive: 1}
		}
	}
	done, _, e := r.a.Drain(r.ctx)
	if e != nil || done || !r.open(t, w.ID) {
		t.Fatalf("Drain=%v,%v; a workflow redriven during the cluster read was finished", done, e)
	}
}

// An end event of a later run than Step Functions reports yet means the read
// lags: nothing is stopped or finished, and the event is delivered again.
func TestEndEventOfALaterRunThanTheRead(t *testing.T) {
	r := newCloseRig(t)
	execution := executionNamed("redriven")
	w := r.workflow(t, execution, "launched", "FAILED")
	leftover := taskNamed("leftover")
	r.fake.task(leftover, fakeTask{group: execution, desired: "RUNNING", last: "RUNNING"})
	ended := events.CloudWatchEvent{Source: "aws.states", Detail: mustJSON(map[string]any{"executionArn": execution, "status": "FAILED", "redriveCount": 1})}
	e := r.a.NativeEvent(r.ctx, ended)
	if e == nil || !strings.Contains(e.Error(), "earlier run") || !r.open(t, w.ID) || len(r.fake.stops) != 0 {
		t.Fatalf("NativeEvent=%v; open=%v stops=%v", e, r.open(t, w.ID), r.fake.stops)
	}
}

// For five minutes after AWS accepted a launch, MAR does not believe AWS
// reporting no such execution or task: the registration stays open, with no
// error (also on an end event) and nothing stopped. After that, or with no
// start time, the absence closes it.
func TestRecentLaunchThatAWSDoesNotShowYet(t *testing.T) {
	young, old := time.Now().Add(-4*time.Minute).Unix(), time.Now().Add(-6*time.Minute).Unix()
	token := strings.Repeat("7", 64)
	signIn := taskNamed("sign-in")
	for _, c := range []struct {
		name     string
		writer   maintenance.Writer
		started  int64
		launched int64
		open     bool
	}{
		{name: "workflow, recent", writer: maintenance.Writer{Kind: "sfn", Native: executionNamed("new")}, started: young, open: true},
		{name: "workflow, older than the bound", writer: maintenance.Writer{Kind: "sfn", Native: executionNamed("new")}, started: old},
		{name: "workflow, no start time", writer: maintenance.Writer{Kind: "sfn", Native: executionNamed("new")}},
		{name: "workflow registered long ago, accepted recently", writer: maintenance.Writer{Kind: "sfn", Native: executionNamed("new")}, started: old, launched: young, open: true},
		{name: "sign-in by ARN, recent", writer: maintenance.Writer{Kind: "ecs-request", TaskARN: signIn}, started: young, open: true},
		{name: "sign-in by ARN, older than the bound", writer: maintenance.Writer{Kind: "ecs-request", TaskARN: signIn}, started: old},
		{name: "sign-in by ARN, no start time", writer: maintenance.Writer{Kind: "ecs-request", TaskARN: signIn}},
		{name: "sign-in by token, recent", writer: maintenance.Writer{Kind: "ecs-request"}, started: young, open: true},
		{name: "sign-in by token, older than the bound", writer: maintenance.Writer{Kind: "ecs-request"}, started: old},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newCloseRig(t)
			w := c.writer
			w.ID, w.LaunchState, w.Started, w.LaunchedAt, w.Request = "ecs-auth", "launched", c.started, c.launched, `{"clientToken":"x"}`
			if w.Kind == "sfn" {
				w.ID = maintenance.ExecutionWriterID(w.Native)
			} else {
				w.Native, w.Token, w.Definition = reviewClusterName, token, authDefinition
			}
			if e := r.store.Barrier().Register(r.ctx, w, true); e != nil {
				t.Fatal(e)
			}
			done, _, e := r.a.Drain(r.ctx)
			if e != nil || done != !c.open || r.open(t, w.ID) != c.open || len(r.fake.stops) != 0 {
				t.Fatalf("Drain=%v,%v; open=%v stops=%v", done, e, r.open(t, w.ID), r.fake.stops)
			}
		})
	}
	t.Run("workflow end event, recent", func(t *testing.T) {
		r := newCloseRig(t)
		execution := executionNamed("new")
		w := maintenance.Writer{ID: maintenance.ExecutionWriterID(execution), Kind: "sfn", Native: execution, Request: `{"name":"x"}`, LaunchState: "launched", Started: young}
		if e := r.store.Barrier().Register(r.ctx, w, true); e != nil {
			t.Fatal(e)
		}
		ended := events.CloudWatchEvent{Source: "aws.states", Detail: mustJSON(map[string]any{"executionArn": execution, "status": "SUCCEEDED", "redriveCount": 0})}
		if e := r.a.NativeEvent(r.ctx, ended); e != nil || !r.open(t, w.ID) {
			t.Fatalf("NativeEvent=%v; open=%v", e, r.open(t, w.ID))
		}
	})
	t.Run("sign-in launched again long after it was registered, ARN recorded at entry", func(t *testing.T) {
		r := newCloseRig(t)
		w := maintenance.Writer{ID: "ecs-auth", Kind: "ecs-request", Native: reviewClusterName, Token: token, Definition: authDefinition, Request: `{"clientToken":"x"}`, LaunchState: "uncertain", Started: time.Now().Add(-50 * time.Minute).Unix()}
		if e := r.store.Barrier().Register(r.ctx, w, true); e != nil {
			t.Fatal(e)
		}
		// The task records its own ARN at entry, once ECS describes it as this
		// launch's task; ECS's reads then lag again and show no such task.
		r.fake.task(signIn, fakeTask{startedBy: token[:36], definition: authDefinition, desired: "RUNNING", last: "RUNNING"})
		if e := r.store.Barrier().AuthorizeTask(r.ctx, r.a.ECS, "", w.ID, signIn); e != nil {
			t.Fatal(e)
		}
		r.fake.mu.Lock()
		r.fake.forget(signIn)
		r.fake.mu.Unlock()
		done, _, e := r.a.Drain(r.ctx)
		if e != nil || done || !r.open(t, w.ID) {
			t.Fatalf("Drain=%v,%v; open=%v", done, e, r.open(t, w.ID))
		}
	})
	t.Run("lost launch reply stays an error", func(t *testing.T) {
		r := newCloseRig(t)
		execution := executionNamed("new")
		w := maintenance.Writer{ID: maintenance.ExecutionWriterID(execution), Kind: "sfn", Native: execution, Request: `{"name":"x"}`, LaunchState: "uncertain", Started: young}
		if e := r.store.Barrier().Register(r.ctx, w, true); e != nil {
			t.Fatal(e)
		}
		if _, _, e := r.a.Drain(r.ctx); e == nil || !strings.Contains(SafeDiagnostic(e), "reply to its launch was lost") || !r.open(t, w.ID) {
			t.Fatalf("Drain error=%v", e)
		}
	})
}

// Once AWS shows a recent launch, the rule applies as usual: a running
// workflow or task is left alone, and an ended workflow with no task in the
// cluster is finished whatever its age.
func TestRecentLaunchOnceAWSShowsIt(t *testing.T) {
	recent := time.Now().Unix()
	t.Run("workflow", func(t *testing.T) {
		r := newCloseRig(t)
		execution := executionNamed("new")
		w := maintenance.Writer{ID: maintenance.ExecutionWriterID(execution), Kind: "sfn", Native: execution, Request: `{"name":"x"}`, LaunchState: "launched", Started: recent}
		if e := r.store.Barrier().Register(r.ctx, w, true); e != nil {
			t.Fatal(e)
		}
		for _, status := range []string{"", "RUNNING", "SUCCEEDED"} {
			r.fake.mu.Lock()
			if status != "" {
				r.fake.executions[execution] = &fakeExecution{status: status}
			}
			r.fake.mu.Unlock()
			done, _, e := r.a.Drain(r.ctx)
			if closed := status == "SUCCEEDED"; e != nil || done != closed || r.open(t, w.ID) == closed {
				t.Fatalf("status %q: Drain=%v,%v; open=%v", status, done, e, r.open(t, w.ID))
			}
		}
	})
	t.Run("sign-in task", func(t *testing.T) {
		r := newCloseRig(t)
		token := strings.Repeat("7", 64)
		signIn := taskNamed("sign-in")
		w := maintenance.Writer{ID: "ecs-auth", Kind: "ecs-request", Native: reviewClusterName, Token: token, Definition: authDefinition, TaskARN: signIn, Request: `{"clientToken":"x"}`, LaunchState: "launched", Started: recent}
		if e := r.store.Barrier().Register(r.ctx, w, true); e != nil {
			t.Fatal(e)
		}
		for _, last := range []string{"", "RUNNING", "STOPPED"} {
			if last != "" {
				r.fake.task(signIn, fakeTask{startedBy: token[:36], definition: authDefinition, desired: last, last: last})
			}
			done, _, e := r.a.Drain(r.ctx)
			if closed := last == "STOPPED"; e != nil || done != closed || r.open(t, w.ID) == closed || len(r.fake.stops) != 0 {
				t.Fatalf("task %q: Drain=%v,%v; open=%v stops=%v", last, done, e, r.open(t, w.ID), r.fake.stops)
			}
		}
	})
}

// The five minutes in which an absence is not believed run from when AWS
// accepted the launch, not from when it was registered: a launch whose reply
// was lost and that is sent again later is not closed while Step Functions
// does not show it yet.
func TestRecentLaunchCountsFromItsAcceptance(t *testing.T) {
	r := newCloseRig(t)
	machine := "arn:aws:states:us-east-1:111122223333:stateMachine:ReviewMachine49B6703C-local"
	request := &sfn.StartExecutionInput{StateMachineArn: aws.String(machine), Name: aws.String("resent"), Input: aws.String(`{"exact":"request"}`)}
	r.fake.startFails = 1
	if _, e := r.store.Barrier().StartExecution(r.ctx, r.a.SFN, request); e == nil || !strings.Contains(e.Error(), "unconfirmed") {
		t.Fatalf("a lost reply was not left unconfirmed: %v", e)
	}
	id := maintenance.ExecutionWriterID(executionARNForTest(machine, "resent"))
	// The launch was registered ten minutes before it is sent again.
	r.setTime(t, id, "started", time.Now().Add(-10*time.Minute))
	if _, e := r.store.Barrier().StartExecution(r.ctx, r.a.SFN, request); e != nil {
		t.Fatalf("the exact request was not sent again: %v", e)
	}
	done, _, e := r.a.Drain(r.ctx)
	if e != nil || done || !r.open(t, id) || r.fake.count("ListTasks") != 0 {
		t.Fatalf("Drain=%v,%v; a launch AWS accepted just now was closed: open=%v", done, e, r.open(t, id))
	}
}

// A sign-in task's STOPPED event keeps the task's identity even when the
// cluster cannot be read, so that a later Pause settles the registration
// after ECS has forgotten the task.
func TestSignInEventKeepsTheTaskIdentity(t *testing.T) {
	r := newCloseRig(t)
	token := strings.Repeat("7", 64)
	auth := maintenance.Writer{ID: "ecs-auth", Kind: "ecs-request", Native: reviewClusterName, Token: token, Definition: authDefinition, Request: `{"clientToken":"x"}`, LaunchState: "uncertain"}
	if e := r.store.Barrier().Register(r.ctx, auth, true); e != nil {
		t.Fatal(e)
	}
	signIn := taskNamed("sign-in")
	r.fake.task(signIn, fakeTask{startedBy: token[:36], definition: authDefinition, desired: "STOPPED", last: "STOPPED"})
	r.fake.deny["ListTasks"] = true
	stopped := events.CloudWatchEvent{Source: "aws.ecs", Detail: mustJSON(map[string]any{"taskArn": signIn, "startedBy": token[:36], "taskDefinitionArn": authDefinition, "clusterArn": "arn:aws:ecs:us-east-1:111122223333:cluster/" + reviewClusterName, "lastStatus": "STOPPED"})}
	if e := r.a.NativeEvent(r.ctx, stopped); e == nil || !r.open(t, auth.ID) {
		t.Fatalf("NativeEvent=%v with the cluster unreadable", e)
	}
	// ECS keeps a stopped task for at least an hour before it forgets it.
	r.fake.mu.Lock()
	r.fake.deny["ListTasks"] = false
	r.fake.forget(signIn)
	r.fake.mu.Unlock()
	r.setTime(t, auth.ID, "launched_at", time.Now().Add(-time.Hour))
	done, _, e := r.a.Drain(r.ctx)
	if e != nil || !done || r.open(t, auth.ID) || readWriter(t, r.store, auth.ID)["task_arn"] != signIn {
		t.Fatalf("Drain=%v,%v; open=%v task_arn=%q", done, e, r.open(t, auth.ID), readWriter(t, r.store, auth.ID)["task_arn"])
	}
}

// A sign-in task that Pause found by its launch token while it ran keeps its
// identity: once it has stopped and left ECS's listings, ECS can still
// describe it by ARN, and the registration is finished instead of being taken
// for a launch whose reply was lost.
func TestTaskFoundByTokenWhileRunningKeepsItsIdentity(t *testing.T) {
	r := newCloseRig(t)
	token := strings.Repeat("7", 64)
	auth := maintenance.Writer{ID: "ecs-auth", Kind: "ecs-request", Native: reviewClusterName, Token: token, Definition: authDefinition, Request: `{"clientToken":"x"}`, LaunchState: "pending"}
	if e := r.store.Barrier().Register(r.ctx, auth, true); e != nil {
		t.Fatal(e)
	}
	signIn := taskNamed("sign-in")
	r.fake.task(signIn, fakeTask{startedBy: token[:36], definition: authDefinition, desired: "RUNNING", last: "PENDING"})
	if done, _, e := r.a.Drain(r.ctx); e != nil || done || !r.open(t, auth.ID) {
		t.Fatalf("Drain=%v,%v while the task runs", done, e)
	}
	// It stops; its STOPPED event is lost, and the listings no longer show it.
	r.fake.task(signIn, fakeTask{startedBy: token[:36], definition: authDefinition, desired: "STOPPED", last: "STOPPED"})
	r.fake.mu.Lock()
	r.fake.unlisted[signIn] = true
	r.fake.mu.Unlock()
	done, _, e := r.a.Drain(r.ctx)
	if e != nil || !done || r.open(t, auth.ID) {
		t.Fatalf("Drain=%v,%v; open=%v", done, e, r.open(t, auth.ID))
	}
}

// A sign-in task that ECS first shows on the second listing, taken because a
// task of the first listing could no longer be described, keeps its identity
// once that listing describes every task: the registration stays open for
// that pass, and a later pass settles it by ARN after the task has left the
// listings.
func TestSoleTaskFoundOnASecondListingKeepsItsIdentity(t *testing.T) {
	r := newCloseRig(t)
	token := strings.Repeat("7", 64)
	auth := maintenance.Writer{ID: "ecs-auth", Kind: "ecs-request", Native: reviewClusterName, Token: token, Definition: authDefinition, Request: `{"clientToken":"x"}`, LaunchState: "pending"}
	if e := r.store.Barrier().Register(r.ctx, auth, true); e != nil {
		t.Fatal(e)
	}
	review, signIn := taskNamed("review"), taskNamed("sign-in")
	r.fake.task(review, fakeTask{group: executionNamed("other"), desired: "RUNNING", last: "RUNNING"})
	r.fake.before = func(operation string, call int) {
		if operation == "DescribeTasks" && call == 1 {
			// Between the first listing and its description, the review task
			// leaves ECS and the sign-in task appears.
			r.fake.forget(review)
			r.fake.tasks[signIn] = &fakeTask{cluster: reviewClusterName, startedBy: token[:36], definition: authDefinition, desired: "RUNNING", last: "RUNNING"}
			r.fake.added = append(r.fake.added, signIn)
		}
	}
	if done, _, e := r.a.Drain(r.ctx); e != nil || done || !r.open(t, auth.ID) || r.fake.count("ListTasks") != 4 {
		t.Fatalf("Drain=%v,%v; open=%v after %d listings", done, e, r.open(t, auth.ID), r.fake.count("ListTasks"))
	}
	if row := readWriter(t, r.store, auth.ID); row["task_arn"] != signIn {
		t.Fatalf("the sign-in task's ARN was not recorded: %v", row)
	}
	// It stops; its STOPPED event is lost, and the listings no longer show it.
	r.fake.before = nil
	r.fake.task(signIn, fakeTask{startedBy: token[:36], definition: authDefinition, desired: "STOPPED", last: "STOPPED"})
	r.fake.mu.Lock()
	r.fake.unlisted[signIn] = true
	r.fake.mu.Unlock()
	done, _, e := r.a.Drain(r.ctx)
	if e != nil || !done || r.open(t, auth.ID) {
		t.Fatalf("Drain=%v,%v; open=%v", done, e, r.open(t, auth.ID))
	}
}

// A second listing that ECS cannot fully describe records no identity, even
// when the one task of this launch it did describe is the only match: the
// task it could not describe may be another.
func TestIncompleteSecondListingRecordsNoIdentity(t *testing.T) {
	r := newCloseRig(t)
	token := strings.Repeat("7", 64)
	auth := maintenance.Writer{ID: "ecs-auth", Kind: "ecs-request", Native: reviewClusterName, Token: token, Definition: authDefinition, Request: `{"clientToken":"x"}`, LaunchState: "pending"}
	if e := r.store.Barrier().Register(r.ctx, auth, true); e != nil {
		t.Fatal(e)
	}
	review, signIn, unknown := taskNamed("review"), taskNamed("sign-in"), taskNamed("unknown")
	r.fake.task(review, fakeTask{group: executionNamed("other"), desired: "RUNNING", last: "RUNNING"})
	r.fake.before = func(operation string, call int) {
		if operation == "DescribeTasks" && call == 1 {
			r.fake.forget(review)
			for arn, task := range map[string]*fakeTask{signIn: {cluster: reviewClusterName, startedBy: token[:36], definition: authDefinition, desired: "RUNNING", last: "RUNNING"}, unknown: {cluster: reviewClusterName, desired: "RUNNING", last: "RUNNING"}} {
				r.fake.tasks[arn] = task
				r.fake.added = append(r.fake.added, arn)
			}
			r.fake.missing[unknown] = true
		}
	}
	if done, _, e := r.a.Drain(r.ctx); e != nil || done || !r.open(t, auth.ID) || r.fake.count("ListTasks") != 4 {
		t.Fatalf("Drain=%v,%v; open=%v after %d listings", done, e, r.open(t, auth.ID), r.fake.count("ListTasks"))
	}
	if row := readWriter(t, r.store, auth.ID); row["task_arn"] != "" {
		t.Fatalf("an incomplete listing recorded an identity: %v", row)
	}
}
