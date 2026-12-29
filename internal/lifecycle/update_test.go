package lifecycle

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/backup"
	bt "github.com/aws/aws-sdk-go-v2/service/backup/types"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	ct "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	rdsdatatypes "github.com/aws/aws-sdk-go-v2/service/rdsdata/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sfnt "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/cfnstack"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

const machineARN = "arn:aws:states:us-east-1:111122223333:stateMachine:MultiAgentReviewerLifecycle"

// memStore is the control record with the same revision check as Store.Save.
type memStore struct {
	mu    sync.Mutex
	state State
}

func (m *memStore) Read(context.Context) (State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, _ := json.Marshal(m.state)
	var st State
	_ = json.Unmarshal(raw, &st)
	return st, nil
}
func (m *memStore) Save(_ context.Context, before, after State) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if before.Revision != m.state.Revision {
		return ErrStale
	}
	after.Revision = before.Revision + 1
	m.state = after
	return nil
}

type changeSet struct {
	stack, release string
	final          *changeSet // the plan's outcome while slow planning runs
	status         ct.ChangeSetStatus
	reason         string
	execution      ct.ExecutionStatus
	changes        []ct.Change
	parameters     []ct.Parameter
	template       string
	role           string
}

// fakeCloud is CloudFormation, AWS Backup and the HTTP endpoints. It records
// every mutating call in order.
type fakeCloud struct {
	stacks     map[string]*ct.Stack
	changeSets map[string]*changeSet
	planned    map[string][]ct.Change // planned changes per stack name
	jobMessage string                 // AWS Backup's status message for every job
	// rollback makes executing the named stack fail and roll back. With
	// rolledBack set, the change set still reports EXECUTE_COMPLETE and the
	// stack settles in that status.
	rollback   string
	rolledBack ct.StackStatus
	hold       string // executing this stack stays in progress until finish
	slow       bool   // CloudFormation keeps planning until settlePlans
	settleIn   int    // if positive, planning finishes after this many reads of a change set

	jobs        map[string]bt.BackupJobState
	backupCalls []*backup.StartBackupJobInput
	calls       []string
	unhealthy   string
	unreadable  error              // DescribeStacks fails with it
	busy        int                // the next busy deletes fail with InvalidChangeSetStatus
	describeErr error              // DescribeChangeSet fails with it
	onBackup    func()             // runs after each StartBackupJob
	onUpdated   func(stack string) // runs after a stack update completes
	lag         string             // this stack's next execution is accepted but still reads AVAILABLE
	stall       bool               // DescribeChangeSet answers only when its context ends
}

const fakeAssetsDeploymentRole = "arn:aws:iam::111122223333:role/MultiAgentReviewer-AssetsDeploymentRole12345678-fixture"

func newFakeCloud(installed string) *fakeCloud {
	f := &fakeCloud{stacks: map[string]*ct.Stack{}, changeSets: map[string]*changeSet{}, planned: map[string][]ct.Change{}, jobs: map[string]bt.BackupJobState{}}
	for _, name := range []string{"MarAssets", "MultiAgentReviewer", LifecycleStack} {
		f.stacks[name] = &ct.Stack{StackName: aws.String(name), StackId: aws.String("arn:aws:cloudformation:us-east-1:111122223333:stack/" + name + "/id"), StackStatus: ct.StackStatusUpdateComplete, CreationTime: aws.Time(time.Unix(1, 0)), Parameters: []ct.Parameter{{ParameterKey: aws.String("ReleaseID"), ParameterValue: aws.String(installed)}, {ParameterKey: aws.String("ArtifactsBucket"), ParameterValue: aws.String("bucket")}}, Outputs: []ct.Output{{OutputKey: aws.String("RepositoryUri"), OutputValue: aws.String("111122223333.dkr.ecr.us-east-1.amazonaws.com/mar")}, {OutputKey: aws.String("Bucket"), OutputValue: aws.String("assets-bucket")}, {OutputKey: aws.String("LifecycleSchemaReceipt"), OutputValue: aws.String("initialization/old.json")}}}
	}
	app := f.stacks["MultiAgentReviewer"]
	app.Outputs = append(app.Outputs, ct.Output{OutputKey: aws.String("AssetsDeploymentRoleArn"), OutputValue: aws.String(fakeAssetsDeploymentRole)})
	return f
}

func (f *fakeCloud) find(name string) *ct.Stack {
	for _, s := range f.stacks {
		if aws.ToString(s.StackName) == name || aws.ToString(s.StackId) == name {
			return s
		}
	}
	return nil
}
func (f *fakeCloud) DescribeStacks(_ context.Context, in *cloudformation.DescribeStacksInput, _ ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error) {
	s := f.find(aws.ToString(in.StackName))
	if f.unreadable != nil {
		return nil, f.unreadable
	}
	if s == nil {
		return nil, errors.New("stack does not exist")
	}
	return &cloudformation.DescribeStacksOutput{Stacks: []ct.Stack{*s}}, nil
}
func (f *fakeCloud) CreateChangeSet(_ context.Context, in *cloudformation.CreateChangeSetInput, _ ...func(*cloudformation.Options)) (*cloudformation.CreateChangeSetOutput, error) {
	s := f.find(aws.ToString(in.StackName))
	name := aws.ToString(s.StackName)
	release := ""
	for _, p := range in.Parameters {
		if aws.ToString(p.ParameterKey) == "ReleaseID" {
			release = aws.ToString(p.ParameterValue)
		}
	}
	cs := &changeSet{stack: name, release: release, status: ct.ChangeSetStatusCreateComplete, execution: ct.ExecutionStatusAvailable, parameters: in.Parameters, template: aws.ToString(in.TemplateURL), role: aws.ToString(in.RoleARN)}
	if release == cfnstack.Parameters(s)["ReleaseID"] && len(f.planned[name]) == 0 {
		cs.status, cs.reason, cs.execution = ct.ChangeSetStatusFailed, "The submitted information didn't contain changes.", ct.ExecutionStatusUnavailable
	} else {
		cs.changes = append([]ct.Change{{ResourceChange: &ct.ResourceChange{Action: ct.ChangeActionModify, ResourceType: aws.String("AWS::Lambda::Function"), LogicalResourceId: aws.String("Function"), Replacement: ct.ReplacementTrue}}}, f.planned[name]...)
	}
	id := "arn:aws:cloudformation:us-east-1:111122223333:changeSet/" + aws.ToString(in.ChangeSetName) + "/" + name
	// CloudFormation documents no retry of a request with another template
	// version, so the fake rejects any second change set with a name.
	if f.changeSets[id] != nil {
		return nil, &smithy.GenericAPIError{Code: "AlreadyExistsException", Message: "ChangeSet " + aws.ToString(in.ChangeSetName) + " already exists"}
	}
	if f.slow {
		cs = &changeSet{stack: name, release: release, final: cs, status: ct.ChangeSetStatusCreateInProgress, execution: ct.ExecutionStatusUnavailable}
	}
	f.changeSets[id] = cs
	f.calls = append(f.calls, "plan "+name)
	return &cloudformation.CreateChangeSetOutput{Id: aws.String(id)}, nil
}

// DescribeChangeSet accepts a change set ARN, or a name with its stack.
func (f *fakeCloud) DescribeChangeSet(ctx context.Context, in *cloudformation.DescribeChangeSetInput, _ ...func(*cloudformation.Options)) (*cloudformation.DescribeChangeSetOutput, error) {
	id := aws.ToString(in.ChangeSetName)
	if s := f.find(aws.ToString(in.StackName)); s != nil {
		id = "arn:aws:cloudformation:us-east-1:111122223333:changeSet/" + id + "/" + aws.ToString(s.StackName)
	}
	if f.stall {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if f.describeErr != nil {
		return nil, f.describeErr
	}
	if f.settleIn > 0 {
		if f.settleIn--; f.settleIn == 0 {
			f.settlePlans()
		}
	}
	cs := f.changeSets[id]
	if cs == nil {
		return nil, &smithy.GenericAPIError{Code: "ChangeSetNotFound", Message: "ChangeSet does not exist"}
	}
	// Return changes one per page to exercise pagination.
	page := 0
	if in.NextToken != nil {
		fmt.Sscan(aws.ToString(in.NextToken), &page)
	}
	out := &cloudformation.DescribeChangeSetOutput{ChangeSetId: aws.String(id), Status: cs.status, StatusReason: aws.String(cs.reason), ExecutionStatus: cs.execution}
	if page < len(cs.changes) {
		out.Changes = cs.changes[page : page+1]
		if page+1 < len(cs.changes) {
			out.NextToken = aws.String(fmt.Sprint(page + 1))
		}
	}
	return out, nil
}
func (f *fakeCloud) ExecuteChangeSet(_ context.Context, in *cloudformation.ExecuteChangeSetInput, _ ...func(*cloudformation.Options)) (*cloudformation.ExecuteChangeSetOutput, error) {
	cs := f.changeSets[aws.ToString(in.ChangeSetName)]
	if cs == nil {
		return nil, &smithy.GenericAPIError{Code: "ChangeSetNotFound", Message: "ChangeSet does not exist"}
	}
	if aws.ToBool(in.DisableRollback) {
		return nil, errors.New("rollback must stay enabled")
	}
	if cs.execution != ct.ExecutionStatusAvailable {
		return nil, &smithy.GenericAPIError{Code: "InvalidChangeSetStatus", Message: "already executed"}
	}
	f.calls = append(f.calls, "execute "+cs.stack)
	if cs.stack == f.lag {
		f.lag = ""
		return &cloudformation.ExecuteChangeSetOutput{}, nil
	}
	s := f.find(cs.stack)
	if cs.stack == f.rollback && f.rolledBack != "" {
		cs.execution, s.StackStatus = ct.ExecutionStatusExecuteComplete, f.rolledBack
		return &cloudformation.ExecuteChangeSetOutput{}, nil
	}
	if cs.stack == f.rollback {
		cs.execution = ct.ExecutionStatusExecuteFailed
		s.StackStatus = ct.StackStatusUpdateRollbackInProgress
		return &cloudformation.ExecuteChangeSetOutput{}, nil
	}
	if cs.stack == f.hold {
		cs.execution, s.StackStatus = ct.ExecutionStatusExecuteInProgress, ct.StackStatusUpdateInProgress
		return &cloudformation.ExecuteChangeSetOutput{}, nil
	}
	cs.execution = ct.ExecutionStatusExecuteComplete
	s.StackStatus = ct.StackStatusUpdateComplete
	s.Parameters[0].ParameterValue = aws.String(cs.release)
	if f.onUpdated != nil {
		f.onUpdated(cs.stack)
	}
	return &cloudformation.ExecuteChangeSetOutput{}, nil
}

// settlePlans finishes slow planning.
func (f *fakeCloud) settlePlans() {
	for id, cs := range f.changeSets {
		if cs.final != nil {
			f.changeSets[id] = cs.final
		}
	}
	f.slow = false
}

// finish completes the held stack update.
func (f *fakeCloud) finish(stack string) {
	for _, cs := range f.changeSets {
		if cs.stack == stack && cs.execution == ct.ExecutionStatusExecuteInProgress {
			cs.execution = ct.ExecutionStatusExecuteComplete
			s := f.find(stack)
			s.StackStatus, s.Parameters[0].ParameterValue = ct.StackStatusUpdateComplete, aws.String(cs.release)
		}
	}
	f.hold = ""
}

// executed lists the stacks whose change sets were executed, in order.
func (f *fakeCloud) executed() []string {
	var stacks []string
	for _, c := range f.calls {
		if stack, ok := strings.CutPrefix(c, "execute "); ok {
			stacks = append(stacks, stack)
		}
	}
	return stacks
}

// DeleteChangeSet accepts a change set ARN, or a name with its stack. While
// busy is positive, deletes fail as for a change set still being created.
func (f *fakeCloud) DeleteChangeSet(_ context.Context, in *cloudformation.DeleteChangeSetInput, _ ...func(*cloudformation.Options)) (*cloudformation.DeleteChangeSetOutput, error) {
	id := aws.ToString(in.ChangeSetName)
	if s := f.find(aws.ToString(in.StackName)); s != nil {
		id = "arn:aws:cloudformation:us-east-1:111122223333:changeSet/" + id + "/" + aws.ToString(s.StackName)
	}
	cs := f.changeSets[id]
	if cs == nil {
		return nil, &smithy.GenericAPIError{Code: "ChangeSetNotFound", Message: "ChangeSet does not exist"}
	}
	if cs.status == ct.ChangeSetStatusCreateInProgress {
		return nil, &ct.InvalidChangeSetStatusException{Message: aws.String("Cannot delete ChangeSet in status CREATE_IN_PROGRESS")}
	}
	if f.busy > 0 {
		f.busy--
		return nil, &ct.InvalidChangeSetStatusException{Message: aws.String("Cannot delete ChangeSet in status CREATE_IN_PROGRESS")}
	}
	f.calls = append(f.calls, "delete "+cs.stack)
	delete(f.changeSets, id)
	return &cloudformation.DeleteChangeSetOutput{}, nil
}
func (f *fakeCloud) StartBackupJob(_ context.Context, in *backup.StartBackupJobInput, _ ...func(*backup.Options)) (*backup.StartBackupJobOutput, error) {
	id := fmt.Sprintf("job-%d", len(f.backupCalls))
	f.backupCalls = append(f.backupCalls, in)
	f.jobs[id] = bt.BackupJobStateCreated
	f.calls = append(f.calls, "backup "+aws.ToString(in.ResourceArn))
	if f.onBackup != nil {
		f.onBackup()
	}
	return &backup.StartBackupJobOutput{BackupJobId: aws.String(id)}, nil
}
func (f *fakeCloud) DescribeBackupJob(_ context.Context, in *backup.DescribeBackupJobInput, _ ...func(*backup.Options)) (*backup.DescribeBackupJobOutput, error) {
	return &backup.DescribeBackupJobOutput{State: f.jobs[aws.ToString(in.BackupJobId)], StatusMessage: aws.String(f.jobMessage), RecoveryPointArn: aws.String("rp-" + aws.ToString(in.BackupJobId))}, nil
}
func (f *fakeCloud) complete() {
	for id := range f.jobs {
		f.jobs[id] = bt.BackupJobStateCompleted
	}
}

// fakeExecutions records started executions. A started execution reports
// status (RUNNING by default) unless err is set.
type fakeExecutions struct {
	inputs []*sfn.StartExecutionInput
	status sfnt.ExecutionStatus
	err    error
}

func (f *fakeExecutions) StartExecution(_ context.Context, in *sfn.StartExecutionInput, _ ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
	f.inputs = append(f.inputs, in)
	return &sfn.StartExecutionOutput{}, nil
}
func (f *fakeExecutions) DescribeExecution(_ context.Context, in *sfn.DescribeExecutionInput, _ ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	for _, started := range f.inputs {
		if strings.HasSuffix(aws.ToString(in.ExecutionArn), ":"+aws.ToString(started.Name)) {
			return &sfn.DescribeExecutionOutput{Status: cmp.Or(f.status, sfnt.ExecutionStatusRunning)}, nil
		}
	}
	return nil, &sfnt.ExecutionDoesNotExist{Message: aws.String("Execution Does Not Exist")}
}

// failingSave fails the first save that enters step; lostResponse commits every
// save but reports an error, as when the write's response is lost.
type failingSave struct {
	*memStore
	step   string
	failed bool
}

func (s *failingSave) Save(ctx context.Context, before, after State) error {
	if !s.failed && after.Operation != nil && after.Operation.Step == s.step && (before.Operation == nil || before.Operation.Step != s.step) {
		s.failed = true
		return errors.New("simulated DynamoDB write failure")
	}
	return s.memStore.Save(ctx, before, after)
}

// failNth fails the nth save (1-based) and counts every save.
type failNth struct {
	*memStore
	n, saves int
}

func (s *failNth) Save(ctx context.Context, before, after State) error {
	s.saves++
	if s.saves == s.n {
		return errors.New("simulated DynamoDB write failure")
	}
	return s.memStore.Save(ctx, before, after)
}

type lostResponse struct{ *memStore }

func (s lostResponse) Save(ctx context.Context, before, after State) error {
	if e := s.memStore.Save(ctx, before, after); e != nil {
		return e
	}
	return errors.New("simulated lost DynamoDB response")
}

type harness struct {
	store     *memStore
	cloud     *fakeCloud
	sfn       *fakeExecutions
	updater   Updater
	target    Candidate
	reviews   int64
	drained   bool
	untracked bool // a Lambda writer is what Drain waits for
	writers   int  // Lambda writers registered after Drain, before the writer gate closed
	clock     time.Time
	signals   *fakeSignalTable
	tasks     *fakeTasks
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	target := fixtureCandidate()
	h := &harness{cloud: newFakeCloud(strings.Repeat("c", 64)), sfn: &fakeExecutions{}, target: target, reviews: 41, drained: true, clock: time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC), signals: &fakeSignalTable{}, tasks: &fakeTasks{}}
	h.store = &memStore{state: State{Revision: 1, AdmissionOpen: true, WritersOpen: true, AdmissionEpoch: 3, Binding: Binding{OwnerID: 1, OwnerLogin: "owner", Account: "111122223333", Region: "us-east-1", AppStack: aws.ToString(h.cloud.stacks["MultiAgentReviewer"].StackId), AssetsStack: aws.ToString(h.cloud.stacks["MarAssets"].StackId), AppTable: "ManagementAuth", Origin: "https://update.test", ManagementOrigin: "https://dashboard.test", WebhookOrigin: "https://webhook.test", Installed: strings.Repeat("c", 64), Version: "v1.0.0", Schema: strings.Repeat("1", 64)}}}
	h.updater = Updater{
		Store: h.store, Stacks: h.cloud, Backups: h.cloud,
		Drain: func(context.Context) (bool, bool, error) {
			h.cloud.calls = append(h.cloud.calls, "drain")
			return h.drained, h.untracked && !h.drained, nil
		},
		Writers: func(context.Context) (int, error) { return h.writers, nil },
		Reviews: func(context.Context) (int64, error) {
			h.cloud.calls = append(h.cloud.calls, "count")
			return h.reviews, nil
		},
		History: func(context.Context) (string, error) {
			return "arn:aws:rds:us-east-1:111122223333:cluster:history", nil
		},
		Release: func(_ context.Context, c Candidate) (install.Bundle, error) {
			if c.BundleID != target.BundleID {
				return install.Bundle{}, errors.New("wrong release")
			}
			return fixtureBundle(), nil
		},
		Template: func(_ context.Context, key string, _ []byte) (string, error) { return "https://cache.test/" + key, nil },
		Health: func(_ context.Context, url string) error {
			if h.cloud.unhealthy != "" && strings.HasPrefix(url, h.cloud.unhealthy) {
				return errors.New("HTTP 502")
			}
			return nil
		},
		Now:   func() time.Time { return h.clock },
		Vault: "PreUpdateVault", BackupRole: "arn:aws:iam::111122223333:role/backup", DeploymentRole: "arn:aws:iam::111122223333:role/deploy",
		Signals: Signals{API: h.signals, Table: "MultiAgentReviewerLifecycle"}, Tasks: h.tasks,
	}
	return h
}

func TestPlanUsesInstalledAssetsRoleOnlyForAssets(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	if _, err := h.step("prepare"); err != nil {
		t.Fatal(err)
	}
	if len(h.cloud.changeSets) != 3 {
		t.Fatalf("expected three plans, got %d", len(h.cloud.changeSets))
	}
	for _, plan := range h.cloud.changeSets {
		want := h.updater.DeploymentRole
		if plan.stack == "MarAssets" {
			want = fakeAssetsDeploymentRole
		}
		if plan.role != want {
			t.Errorf("%s planned with %s, want %s", plan.stack, plan.role, want)
		}
	}
}

func TestPlanRequiresInstalledAssetsRole(t *testing.T) {
	h := newHarness(t)
	app := h.cloud.stacks["MultiAgentReviewer"]
	app.Outputs = slices.DeleteFunc(app.Outputs, func(output ct.Output) bool {
		return aws.ToString(output.OutputKey) == "AssetsDeploymentRoleArn"
	})
	h.start(t)
	if _, err := h.step("prepare"); err == nil || !strings.Contains(err.Error(), "AssetsDeploymentRoleArn") || len(h.cloud.changeSets) != 0 {
		t.Fatalf("prepare with missing Assets deployment role: err=%v plans=%d", err, len(h.cloud.changeSets))
	}
}

func (h *harness) controller() Controller {
	return Controller{Store: h.store, SFN: h.sfn, Stacks: h.cloud, Machine: machineARN, Now: h.updater.Now, KickReplay: h.updater.KickReplay}
}

func (h *harness) start(t *testing.T) {
	t.Helper()
	st, _ := h.store.Read(context.Background())
	if e := h.controller().Start(context.Background(), 1, Readiness(st, h.target), h.target); e != nil {
		t.Fatal(e)
	}
}

// step invokes one step as the state machine does: repeatedly until it
// reports done, polling between calls.
func (h *harness) step(name string) (StepOutput, error) {
	st, _ := h.store.Read(context.Background())
	in := StepInput{Operation: st.Operation.ID, Execution: st.Operation.Execution, Step: name}
	for range 30 {
		out, e := h.updater.Worker(context.Background(), in)
		if e != nil || out.Done {
			return out, e
		}
		h.clock = h.clock.Add(10 * time.Second)
	}
	return StepOutput{}, errors.New("step did not finish")
}

// fail invokes the failure handler with a Lambda-style cause.
func (h *harness) fail(cause error) (StepOutput, error) {
	st, _ := h.store.Read(context.Background())
	raw, _ := json.Marshal(map[string]string{"errorMessage": cause.Error(), "errorType": "errorString"})
	return h.updater.Worker(context.Background(), StepInput{Operation: st.Operation.ID, Execution: st.Operation.Execution, Step: "fail", Error: &StepError{Error: "errorString", Cause: string(raw)}})
}

func (h *harness) state() State {
	st, _ := h.store.Read(context.Background())
	return st
}

func (h *harness) through(t *testing.T, steps ...string) {
	t.Helper()
	for _, name := range steps {
		if name == "backup" {
			if _, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil {
				t.Fatal(e)
			}
			h.cloud.complete()
		}
		if _, e := h.step(name); e != nil {
			t.Fatalf("%s: %v", name, e)
		}
		if name == "prepare" { // the image job succeeds, as the workflow records
			if _, e := h.updater.Worker(context.Background(), h.input("prepared")); e != nil {
				t.Fatalf("prepared: %v", e)
			}
		}
	}
}

func (h *harness) input(step string) StepInput {
	st := h.state()
	return StepInput{Operation: st.Operation.ID, Execution: st.Operation.Execution, Step: step}
}

func TestUpdatePlansPreserveStackLogLevels(t *testing.T) {
	h := newHarness(t)
	configured := map[string]string{"MultiAgentReviewer": "DEBUG", LifecycleStack: "WARN"}
	// Model a completed parameter-only stack update. The app's stored
	// revision still describes the last MAR release, and CloudFormation
	// has moved the lifecycle alias to a newly published version.
	app := h.cloud.stacks["MultiAgentReviewer"]
	h.store.state.Binding.AppRevision = install.StackRevision(app)
	for name, value := range configured {
		stack := h.cloud.stacks[name]
		stack.StackStatus = ct.StackStatusUpdateComplete
		stack.LastUpdatedTime = aws.Time(h.clock.Add(-time.Minute))
		stack.Parameters = append(stack.Parameters, ct.Parameter{
			ParameterKey: aws.String("LogLevel"), ParameterValue: aws.String(value),
		})
	}
	h.cloud.planned[LifecycleStack] = []ct.Change{
		{ResourceChange: &ct.ResourceChange{LogicalResourceId: aws.String("PhaseWorkerInitialVersion"), ResourceType: aws.String("AWS::Lambda::Version"), Action: ct.ChangeActionModify, Replacement: ct.ReplacementTrue}},
		{ResourceChange: &ct.ResourceChange{LogicalResourceId: aws.String("PhaseWorkerActive"), ResourceType: aws.String("AWS::Lambda::Alias"), Action: ct.ChangeActionModify, Replacement: ct.ReplacementFalse}},
	}
	h.start(t)
	h.through(t, "prepare")
	seen := map[string]bool{}
	for _, set := range h.cloud.changeSets {
		seen[set.stack] = true
		found := false
		for _, p := range set.parameters {
			if aws.ToString(p.ParameterKey) != "LogLevel" {
				continue
			}
			found = true
			if !aws.ToBool(p.UsePreviousValue) || p.ParameterValue != nil {
				t.Fatalf("%s update overrode its current LogLevel: %+v", set.stack, p)
			}
		}
		if configured[set.stack] != "" && !found {
			t.Fatalf("%s update did not preserve the deployed LogLevel", set.stack)
		}
	}
	for name := range configured {
		if !seen[name] {
			t.Errorf("update did not plan %s", name)
		}
	}
	if err := h.runFrom(); err != nil {
		t.Fatal(err)
	}
	if st := h.state(); st.Operation.Phase != "complete" || st.Binding.Installed != h.target.BundleID {
		t.Fatalf("release update following a log level change did not complete: %+v", st.Operation)
	}
}

func TestUpdateRunsSixStepsInOrderAndUpdatesEveryStackIncludingItsOwn(t *testing.T) {
	h := newHarness(t)
	h.cloud.planned["MarAssets"] = []ct.Change{{
		ResourceChange: &ct.ResourceChange{
			Action:            ct.ChangeActionAdd,
			ResourceType:      aws.String("AWS::Backup::BackupVault"),
			LogicalResourceId: aws.String("ReviewFilesBackupVault"),
		},
	}}
	h.start(t)
	if len(h.sfn.inputs) != 1 || aws.ToString(h.sfn.inputs[0].StateMachineArn) != machineARN {
		t.Fatalf("update workflow not started once: %+v", h.sfn.inputs)
	}
	// Steps cannot be skipped.
	for _, early := range []string{"pause", "backup", "apply", "check", "resume"} {
		if early == "pause" {
			continue
		}
		if _, e := h.updater.Worker(context.Background(), h.input(early)); e == nil {
			t.Fatalf("%s ran before its previous step finished", early)
		}
	}
	out, e := h.step("prepare")
	if e != nil {
		t.Fatal(e)
	}
	build := map[string]string{}
	for _, v := range out.Build {
		build[v.Name] = v.Value
	}
	if build["MAR_ARTIFACTS_BUCKET"] != "assets-bucket" || build["MAR_EXPECTED_ACCOUNT"] != "111122223333" || build["MAR_RELEASE_SHA256"] != h.target.Release.SHA256 || build["MAR_WORKER_SHA256"] != h.target.Worker.SHA256 || build["MAR_REPOSITORY"] != "111122223333.dkr.ecr.us-east-1.amazonaws.com/mar" {
		t.Fatalf("image preparation is not pinned to the accepted release: %+v", build)
	}
	// Prepare plans every stack update, which changes nothing, while reviews
	// keep running.
	if !h.state().AdmissionOpen || !slices.Equal(h.cloud.calls, []string{"plan MarAssets", "plan MultiAgentReviewer", "plan " + LifecycleStack}) {
		t.Fatalf("prepare paused reviews or changed AWS: %v", h.cloud.calls)
	}
	if _, e := h.updater.Worker(context.Background(), h.input("prepared")); e != nil || !h.state().Operation.Prepared {
		t.Fatalf("finished image preparation not recorded: %v", e)
	}

	h.through(t, "pause")
	st := h.state()
	if st.AdmissionOpen || st.WritersOpen || st.AdmissionEpoch != 4 || *st.Operation.Reviews != 41 {
		t.Fatalf("pause did not close both gates and record the review count: %+v", st)
	}
	if _, e := h.updater.Worker(context.Background(), h.input("apply")); e == nil {
		t.Fatal("apply ran before backup")
	}

	// The first backup call starts both jobs together; apply waits for both.
	if _, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil {
		t.Fatal(e)
	}
	if len(h.cloud.backupCalls) != 2 {
		t.Fatalf("both backups did not start together: %d", len(h.cloud.backupCalls))
	}
	resources := []string{}
	for _, in := range h.cloud.backupCalls {
		if aws.ToInt64(in.Lifecycle.DeleteAfterDays) != 7 || aws.ToString(in.BackupVaultName) != "PreUpdateVault" || aws.ToString(in.IdempotencyToken) == "" {
			t.Fatalf("backup is not a 7-day AWS Backup job: %+v", in)
		}
		resources = append(resources, aws.ToString(in.ResourceArn))
	}
	slices.Sort(resources)
	if !slices.Equal(resources, []string{"arn:aws:dynamodb:us-east-1:111122223333:table/ManagementAuth", "arn:aws:rds:us-east-1:111122223333:cluster:history"}) {
		t.Fatalf("wrong backup resources: %v", resources)
	}
	h.cloud.jobs["job-0"] = bt.BackupJobStateCompleted
	if out, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil || out.Done {
		t.Fatalf("backup finished with one job still running: %v %v", out, e)
	}
	if _, e := h.updater.Worker(context.Background(), h.input("apply")); e == nil {
		t.Fatal("apply ran before both backups completed")
	}
	h.cloud.complete()
	if _, e := h.step("backup"); e != nil {
		t.Fatal(e)
	}

	h.through(t, "apply")
	executed := []string{}
	for _, call := range h.cloud.calls {
		if strings.HasPrefix(call, "execute ") {
			executed = append(executed, strings.TrimPrefix(call, "execute "))
		}
	}
	if !slices.Equal(executed, []string{"MarAssets", "MultiAgentReviewer", LifecycleStack}) {
		t.Fatalf("stacks executed in wrong order: %v", executed)
	}
	firstExecute := slices.IndexFunc(h.cloud.calls, func(c string) bool { return strings.HasPrefix(c, "execute ") })
	if slices.Index(h.cloud.calls, "plan "+LifecycleStack) > firstExecute {
		t.Fatal("a stack was updated before every plan was inspected")
	}
	for _, cs := range h.cloud.changeSets {
		if cs.stack != LifecycleStack {
			continue
		}
		digest := ""
		for _, p := range cs.parameters {
			if aws.ToString(p.ParameterKey) == "ControllerDigest" {
				digest = aws.ToString(p.ParameterValue)
			}
		}
		if digest != h.target.ControllerDigest || !strings.HasSuffix(cs.template, "/lifecycle.json") || cs.release != h.target.BundleID {
			t.Fatalf("lifecycle stack was not updated to the target: %+v", cs)
		}
	}
	h.through(t, "check", "resume")
	st = h.state()
	if !st.AdmissionOpen || !st.WritersOpen || st.Operation.Phase != "complete" || st.Binding.Installed != h.target.BundleID || st.Binding.Version != h.target.Version || st.Binding.ControllerDigest != h.target.ControllerDigest {
		t.Fatalf("resume did not reopen reviews and record the release: %+v", st)
	}
	for _, s := range h.cloud.stacks {
		if cfnstack.Parameters(s)["ReleaseID"] != h.target.BundleID {
			t.Fatalf("stack %s not at target", aws.ToString(s.StackName))
		}
	}
}

func TestUpdateRefusesToRemoveOrReplaceDataStoresAndEndpoints(t *testing.T) {
	cases := []struct {
		stack       string
		kind        string
		action      ct.ChangeAction
		replacement ct.Replacement
	}{
		{"MultiAgentReviewer", "AWS::RDS::DBCluster", ct.ChangeActionModify, ct.ReplacementTrue},
		{"MultiAgentReviewer", "AWS::DynamoDB::Table", ct.ChangeActionRemove, ""},
		{"MarAssets", "AWS::S3::Bucket", ct.ChangeActionModify, ct.ReplacementConditional},
		{"MultiAgentReviewer", "AWS::EFS::FileSystem", ct.ChangeActionRemove, ""},
		{LifecycleStack, "AWS::KMS::Key", ct.ChangeActionModify, ct.ReplacementTrue},
		{"MarAssets", "AWS::Backup::BackupVault", ct.ChangeActionRemove, ""},
		{"MarAssets", "AWS::Backup::BackupVault", ct.ChangeActionModify, ct.ReplacementTrue},
		{"MarAssets", "AWS::Backup::BackupVault", ct.ChangeActionModify, ct.ReplacementConditional},
		{"MultiAgentReviewer", "AWS::Lambda::Url", ct.ChangeActionModify, ct.ReplacementTrue},
		{"MultiAgentReviewer", "AWS::Lambda::Url", ct.ChangeActionModify, ct.ReplacementConditional},
		{LifecycleStack, "AWS::Lambda::Url", ct.ChangeActionRemove, ""},
	}
	for _, c := range cases {
		t.Run(c.kind+"/"+string(c.action)+string(c.replacement), func(t *testing.T) {
			h := newHarness(t)
			h.cloud.planned[c.stack] = []ct.Change{{ResourceChange: &ct.ResourceChange{Action: c.action, Replacement: c.replacement, ResourceType: aws.String(c.kind), LogicalResourceId: aws.String("Store")}}}
			h.start(t)
			h.through(t, "prepare")
			// Planning finishes while Pause runs; the refusal comes before
			// reviews pause or any backup starts.
			_, e := h.step("pause")
			if e == nil || !strings.HasPrefix(e.Error(), "Update failed: update refused") || !strings.Contains(e.Error(), c.kind) {
				t.Fatalf("change accepted: %v", e)
			}
			if !h.state().AdmissionOpen || len(h.cloud.backupCalls) != 0 {
				t.Fatal("reviews paused or backups started despite the refusal")
			}
			for _, call := range h.cloud.calls {
				if strings.HasPrefix(call, "execute ") {
					t.Fatalf("a stack was updated despite the refusal: %v", h.cloud.calls)
				}
			}
			if len(h.cloud.changeSets) != 0 {
				t.Fatalf("refused change sets were left executable: %d", len(h.cloud.changeSets))
			}
			if _, e = h.fail(e); e != nil {
				t.Fatal(e)
			}
			st := h.state()
			if !st.AdmissionOpen || st.Operation.Phase != "failed" || !strings.HasPrefix(st.Operation.Failure, "Update failed: update refused") {
				t.Fatalf("refusal did not reopen reviews with its reason: %+v", st.Operation)
			}
		})
	}
	// Ordinary replacements and in-place data-store changes are allowed.
	safe := []ct.Change{
		{ResourceChange: &ct.ResourceChange{Action: ct.ChangeActionModify, Replacement: ct.ReplacementTrue, ResourceType: aws.String("AWS::Lambda::Function"), LogicalResourceId: aws.String("Function")}},
		{ResourceChange: &ct.ResourceChange{Action: ct.ChangeActionModify, Replacement: ct.ReplacementFalse, ResourceType: aws.String("AWS::DynamoDB::Table"), LogicalResourceId: aws.String("Table")}},
		{ResourceChange: &ct.ResourceChange{Action: ct.ChangeActionAdd, ResourceType: aws.String("AWS::S3::Bucket"), LogicalResourceId: aws.String("NewBucket")}},
	}
	if e := DataStoreChanges("MultiAgentReviewer", safe); e != nil {
		t.Fatal(e)
	}
	// An ordinary update changes the code behind a Function URL, not its address.
	function := &ct.ResourceChange{Action: ct.ChangeActionModify, Replacement: ct.ReplacementFalse, ResourceType: aws.String("AWS::Lambda::Function"), LogicalResourceId: aws.String("Webhook"), PhysicalResourceId: aws.String("webhook")}
	url := &ct.ResourceChange{Action: ct.ChangeActionModify, Replacement: ct.ReplacementConditional, ResourceType: aws.String("AWS::Lambda::Url"), LogicalResourceId: aws.String("WebhookUrl"), Details: []ct.ResourceChangeDetail{{
		CausingEntity: aws.String("Webhook.Arn"), ChangeSource: ct.ChangeSourceResourceAttribute, Evaluation: ct.EvaluationTypeDynamic,
		Target: &ct.ResourceTargetDefinition{Attribute: ct.ResourceAttributeProperties, Name: aws.String("TargetFunctionArn"), RequiresRecreation: ct.RequiresRecreationAlways}}}}
	if e := EndpointChanges("MultiAgentReviewer", []ct.Change{{ResourceChange: function}, {ResourceChange: url}}); e != nil {
		t.Fatal(e)
	}
	function.Replacement = ct.ReplacementTrue
	if e := EndpointChanges("MultiAgentReviewer", []ct.Change{{ResourceChange: function}, {ResourceChange: url}}); e == nil {
		t.Fatal("replacing the function behind an endpoint was accepted")
	}
}

func TestFailureBeforeApplyReopensReviewsAndAllowsStartAgain(t *testing.T) {
	for _, failed := range []string{"prepare", "pause", "backup"} {
		t.Run(failed, func(t *testing.T) {
			h := newHarness(t)
			h.start(t)
			var cause error
			switch failed {
			case "prepare":
				// The CodeBuild job fails; Step Functions reports a non-Lambda error.
				st := h.state()
				if _, e := h.updater.Worker(context.Background(), StepInput{Operation: st.Operation.ID, Execution: st.Operation.Execution, Step: "fail", Error: &StepError{Error: "States.TaskFailed", Cause: `{"Build":{"BuildStatus":"FAILED"}}`}}); e != nil {
					t.Fatal(e)
				}
			case "pause":
				h.through(t, "prepare")
				h.drained = false
				_, cause = h.step("pause")
				h.clock = h.clock.Add(3 * time.Hour)
				_, cause = h.updater.Worker(context.Background(), h.input("pause"))
			case "backup":
				h.through(t, "prepare", "pause")
				if _, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil {
					t.Fatal(e)
				}
				h.cloud.jobs["job-1"] = bt.BackupJobStateFailed
				_, cause = h.step("backup")
			}
			if failed != "prepare" {
				if cause == nil {
					t.Fatalf("%s failure was not reported", failed)
				}
				if _, e := h.fail(cause); e != nil {
					t.Fatal(e)
				}
			}
			st := h.state()
			if !st.AdmissionOpen || !st.WritersOpen || st.Operation.Phase != "failed" || !strings.Contains(st.Operation.Failure, "Reviews were reopened") {
				t.Fatalf("failure did not reopen reviews: %+v", st.Operation)
			}
			if failed == "prepare" && !strings.Contains(st.Operation.Failure, "CodeBuild") {
				t.Fatalf("prepare failure is not actionable: %s", st.Operation.Failure)
			}
			if len(h.cloud.changeSets) != 0 || len(h.cloud.executed()) != 0 {
				t.Fatalf("change sets were left or executed: %v", h.cloud.calls)
			}
			// Start is offered again.
			if e := h.controller().Start(context.Background(), 1, Readiness(st, h.target), h.target); e != nil {
				t.Fatal(e)
			}
		})
	}
}

func TestApplyFailureWaitsForRollbackThenReopensOnlyIfHealthy(t *testing.T) {
	for _, healthy := range []bool{true, false} {
		t.Run(fmt.Sprint("healthy=", healthy), func(t *testing.T) {
			h := newHarness(t)
			h.cloud.rollback = "MultiAgentReviewer"
			h.start(t)
			h.through(t, "prepare", "pause", "backup")
			_, cause := h.step("apply")
			if cause == nil || !strings.Contains(cause.Error(), "rolls the stack back") {
				t.Fatalf("failed stack update not reported: %v", cause)
			}
			if out, e := h.fail(cause); e != nil || out.Done {
				t.Fatalf("failure handling did not wait for the rollback: %v %v", out, e)
			}
			if h.state().AdmissionOpen {
				t.Fatal("reviews reopened during rollback")
			}
			h.cloud.stacks["MultiAgentReviewer"].StackStatus = ct.StackStatusUpdateRollbackComplete
			if !healthy {
				h.cloud.unhealthy = "https://dashboard.test"
			}
			if out, e := h.fail(cause); e != nil || !out.Done {
				t.Fatalf("failure handling did not finish: %v %v", out, e)
			}
			st := h.state()
			// An unhealthy installation keeps reviews paused with Run checks again.
			phase := map[bool]string{true: "failed", false: "checks_failed"}[healthy]
			if st.Operation.Phase != phase || st.AdmissionOpen != healthy || !strings.Contains(st.Operation.Failure, "Already updated: MarAssets") {
				t.Fatalf("apply failure: open=%v %+v", st.AdmissionOpen, st.Operation)
			}
			if healthy {
				// Starting again finishes the remaining stacks.
				h.cloud.rollback = ""
				h.start(t)
				h.through(t, "prepare", "pause", "backup", "apply", "check", "resume")
				if h.state().Operation.Phase != "complete" {
					t.Fatal("second update did not finish")
				}
			}
		})
	}
}

func TestCheckFailureKeepsReviewsPausedUntilChecksPass(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.through(t, "prepare", "pause", "backup", "apply")
	h.reviews = 40
	_, cause := h.step("check")
	if cause == nil || !strings.Contains(cause.Error(), "40 reviews, but 41") {
		t.Fatalf("lost history not reported: %v", cause)
	}
	if _, e := h.fail(cause); e != nil {
		t.Fatal(e)
	}
	st := h.state()
	if st.AdmissionOpen || st.WritersOpen || st.Operation.Phase != "checks_failed" || !strings.Contains(st.Operation.Failure, "41 were recorded") {
		t.Fatalf("check failure reopened reviews or lost its reason: %+v", st)
	}
	if e := h.controller().Start(context.Background(), 1, Readiness(st, h.target), h.target); e == nil {
		t.Fatal("a new update started while checks failed")
	}
	h.reviews = 41
	if e := h.controller().RetryChecks(context.Background(), 1, st.Revision); e != nil {
		t.Fatal(e)
	}
	if input := aws.ToString(h.sfn.inputs[len(h.sfn.inputs)-1].Input); !strings.Contains(input, `"checks":true`) {
		t.Fatalf("retry does not run only the checks: %s", input)
	}
	before := len(h.cloud.calls)
	h.through(t, "check", "resume")
	for _, call := range h.cloud.calls[before:] {
		if strings.HasPrefix(call, "execute ") || strings.HasPrefix(call, "backup ") {
			t.Fatalf("running checks again changed the installation: %v", call)
		}
	}
	if st = h.state(); !st.AdmissionOpen || st.Operation.Phase != "complete" {
		t.Fatalf("passing checks did not resume: %+v", st.Operation)
	}
}

func TestInterruptedUpdateReopensOnlyBeforeApply(t *testing.T) {
	for _, step := range []string{"pause", "apply", "check"} {
		t.Run(step, func(t *testing.T) {
			h := newHarness(t)
			h.start(t)
			st := h.state()
			next := st
			o := *st.Operation
			next.Operation = &o
			o.Step = step
			if step != "pause" {
				o.Reviews = aws.Int64(41) // recorded when Pause finished
			}
			next.AdmissionOpen, next.WritersOpen = false, false
			if e := h.store.Save(context.Background(), st, next); e != nil {
				t.Fatal(e)
			}
			// Another execution's end is ignored.
			if e := h.updater.Interrupted(context.Background(), "other", "ABORTED"); e != nil || h.state().Operation.Phase != "running" {
				t.Fatal("foreign execution changed the update")
			}
			if e := h.updater.Interrupted(context.Background(), o.Execution, "ABORTED"); e != nil {
				t.Fatal(e)
			}
			st = h.state()
			reopened := step == "pause"
			if st.AdmissionOpen != reopened || !strings.Contains(st.Operation.Failure, "stopped unexpectedly") {
				t.Fatalf("interrupted %s: open=%v %+v", step, st.AdmissionOpen, st.Operation)
			}
		})
	}
}

func TestStartRequiresOwnerCurrentPageAndValidSchema(t *testing.T) {
	h := newHarness(t)
	st := h.state()
	ready := Readiness(st, h.target)
	if e := h.controller().Start(context.Background(), 2, ready, h.target); e == nil {
		t.Fatal("non-owner started an update")
	}
	if e := h.controller().Start(context.Background(), 1, "stale", h.target); !errors.Is(e, ErrStale) {
		t.Fatalf("stale page started an update: %v", e)
	}
	invalid := h.target
	invalid.Schema = "schema0"
	if e := h.controller().Start(context.Background(), 1, Readiness(st, invalid), invalid); e == nil || !strings.Contains(e.Error(), "invalid database schema") {
		t.Fatalf("invalid schema accepted: %v", e)
	}
	if len(h.sfn.inputs) != 0 {
		t.Fatal("a refused start launched the workflow")
	}
	h.start(t)
	if e := h.controller().Start(context.Background(), 1, Readiness(h.state(), h.target), h.target); e == nil {
		t.Fatal("two updates ran at once")
	}
}

// Once every stack is updated, only a passing Check reopens reviews, even when
// recording the move to Check fails or the workflow stops there.
func TestFailureAfterEveryStackUpdatedKeepsReviewsPausedUntilChecksPass(t *testing.T) {
	for _, ending := range []string{"fail", "interrupted"} {
		t.Run(ending, func(t *testing.T) {
			h := newHarness(t)
			h.start(t)
			h.through(t, "prepare", "pause", "backup", "apply")
			h.reviews = 0 // Check would fail: history was lost.
			store := h.updater.Store
			h.updater.Store = &failingSave{memStore: h.store, step: "check"}
			_, cause := h.updater.Worker(context.Background(), h.input("check"))
			if cause == nil {
				t.Fatal("the failed write was not reported")
			}
			h.updater.Store = store
			if ending == "fail" {
				if _, e := h.fail(cause); e != nil {
					t.Fatal(e)
				}
			} else if e := h.updater.Interrupted(context.Background(), h.state().Operation.Execution, "FAILED"); e != nil {
				t.Fatal(e)
			}
			st := h.state()
			if st.AdmissionOpen || st.WritersOpen || st.Operation.Phase != "checks_failed" || !strings.Contains(st.Operation.Failure, "Reviews stay paused") {
				t.Fatalf("reviews reopened without a passing check: open=%v %+v", st.AdmissionOpen, st.Operation)
			}
			body := h.get(t, h.page(nil), "/")
			if !strings.Contains(body, "Run checks again") {
				t.Fatal("Run checks again is not offered")
			}
			if _, e := h.step("check"); e == nil {
				t.Fatal("check passed with lost history")
			}
			h.reviews = 41
			if w := h.post(t, h.page(nil), "retry-checks", 1); w.Code != 303 {
				t.Fatalf("retry checks failed: %d %s", w.Code, w.Body.String())
			}
			h.through(t, "check", "resume")
			if st = h.state(); !st.AdmissionOpen || st.Operation.Phase != "complete" {
				t.Fatalf("passing checks did not resume: %+v", st.Operation)
			}
		})
	}
}

// A launch whose workflow never started is recorded the way an interrupted
// workflow is, once the page sees that its execution does not exist.
func TestUpdateWhoseWorkflowNeverStartedIsRecordedWhenThePageLoads(t *testing.T) {
	for _, action := range []string{"start", "retry-checks"} {
		t.Run(action, func(t *testing.T) {
			h := newHarness(t)
			page := h.page(nil)
			c := h.controller()
			c.Store = lostResponse{h.store}
			if action == "start" {
				st := h.state()
				if e := c.Start(context.Background(), 1, Readiness(st, h.target), h.target); e == nil {
					t.Fatal("the lost write was not reported")
				}
			} else {
				h.start(t)
				h.through(t, "prepare", "pause", "backup", "apply")
				h.cloud.unhealthy = "https://webhook.test"
				_, cause := h.step("check")
				if _, e := h.fail(cause); e != nil {
					t.Fatal(e)
				}
				h.cloud.unhealthy = ""
				if e := c.RetryChecks(context.Background(), 1, h.state().Revision); e == nil {
					t.Fatal("the lost write was not reported")
				}
			}
			started := len(h.sfn.inputs)
			if h.state().Operation.Phase != "running" {
				t.Fatal("the lost write did not leave a running update")
			}
			// Within the grace period the launch may still be in flight.
			h.get(t, page, "/api/status")
			if h.state().Operation.Phase != "running" {
				t.Fatal("an update was recorded as stopped while its launch could still be in flight")
			}
			h.clock = h.clock.Add(2 * time.Minute)
			h.get(t, page, "/api/status")
			st := h.state()
			if !strings.Contains(st.Operation.Failure, "never started") {
				t.Fatalf("stranded update was not recorded: %+v", st.Operation)
			}
			if action == "start" {
				if st.Operation.Phase != "failed" || !st.AdmissionOpen {
					t.Fatalf("stranded start: open=%v %+v", st.AdmissionOpen, st.Operation)
				}
			} else if st.Operation.Phase != "checks_failed" || st.AdmissionOpen {
				t.Fatalf("stranded retry: open=%v %+v", st.AdmissionOpen, st.Operation)
			}
			if w := h.post(t, page, action, 1); w.Code != 303 || len(h.sfn.inputs) != started+1 {
				t.Fatalf("%s is not offered again: %d %s", action, w.Code, w.Body.String())
			}
		})
	}
}

// A change set can finish executing while its stack rolls back; that is an
// Apply failure, not an updated stack.
func TestRolledBackStackIsAnApplyFailure(t *testing.T) {
	for _, status := range []ct.StackStatus{ct.StackStatusUpdateRollbackComplete, ct.StackStatusUpdateRollbackFailed} {
		t.Run(string(status), func(t *testing.T) {
			h := newHarness(t)
			h.cloud.rollback, h.cloud.rolledBack = "MultiAgentReviewer", status
			h.start(t)
			h.through(t, "prepare", "pause", "backup")
			_, cause := h.step("apply")
			if cause == nil || !strings.Contains(cause.Error(), "MultiAgentReviewer") || !strings.Contains(cause.Error(), string(status)) {
				t.Fatalf("rolled-back stack not reported: %v", cause)
			}
			if slices.Contains(h.cloud.calls, "execute "+LifecycleStack) {
				t.Fatal("a later stack was updated after a rollback")
			}
			if h.state().Operation.Changes[1].State == "updated" {
				t.Fatal("rolled-back stack recorded as updated")
			}
			if out, e := h.fail(cause); e != nil || !out.Done {
				t.Fatalf("apply failure handling did not finish: %v %v", out, e)
			}
			st := h.state()
			if st.Operation.Phase != "failed" || !st.AdmissionOpen || !strings.Contains(st.Operation.Failure, "Already updated: MarAssets") {
				t.Fatalf("rollback not handled as an Apply failure: open=%v %+v", st.AdmissionOpen, st.Operation)
			}
		})
	}
}

// Prepare, Pause and Back up stop safely, before anything changes, if still
// waiting 15 minutes after the update started.
func TestWaitingStepsStopFifteenMinutesAfterTheUpdateStarted(t *testing.T) {
	for _, waiting := range []string{"prepare", "queue", "pause", "backup"} {
		t.Run(waiting, func(t *testing.T) {
			h := newHarness(t)
			started := h.clock
			h.start(t)
			var cause error
			switch waiting {
			case "prepare", "queue":
				// The CodeBuild job reaches its 15-minute build timeout or
				// its 5-minute queue timeout.
				cause := `{"Build":{"BuildStatus":"TIMED_OUT","Phases":[{"PhaseType":"SUBMITTED","PhaseStatus":"SUCCEEDED"},{"PhaseType":"QUEUED","PhaseStatus":"SUCCEEDED"},{"PhaseType":"BUILD","PhaseStatus":"TIMED_OUT"}]}}`
				if waiting == "queue" {
					cause = `{"Build":{"BuildStatus":"TIMED_OUT","Phases":[{"PhaseType":"SUBMITTED","PhaseStatus":"SUCCEEDED"},{"PhaseType":"QUEUED","PhaseStatus":"TIMED_OUT"}]}}`
				}
				st := h.state()
				if _, e := h.updater.Worker(context.Background(), StepInput{Operation: st.Operation.ID, Execution: st.Operation.Execution, Step: "fail", Error: &StepError{Error: "States.TaskFailed", Cause: cause}}); e != nil {
					t.Fatal(e)
				}
			case "pause":
				h.through(t, "prepare")
				h.drained = false
				h.clock = started.Add(14 * time.Minute)
				if out, e := h.updater.Worker(context.Background(), h.input("pause")); e != nil || out.Done {
					t.Fatalf("pause stopped before 15 minutes: %v %v", out, e)
				}
				h.clock = started.Add(15*time.Minute + time.Second)
				_, cause = h.updater.Worker(context.Background(), h.input("pause"))
			case "backup":
				h.through(t, "prepare", "pause")
				if _, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil {
					t.Fatal(e)
				}
				for id := range h.cloud.jobs {
					h.cloud.jobs[id] = bt.BackupJobStateRunning
				}
				h.clock = started.Add(30*time.Minute + time.Second)
				_, cause = h.updater.Worker(context.Background(), h.input("backup"))
			}
			if waiting != "prepare" && waiting != "queue" {
				if cause == nil {
					t.Fatal("the update kept waiting after 15 minutes")
				}
				if _, e := h.fail(cause); e != nil {
					t.Fatal(e)
				}
			}
			st := h.state()
			want := map[string]string{"prepare": "was still running after its 15-minute limit", "queue": "waited 5 minutes in CodeBuild's queue without starting", "pause": "A review was still running 15 minutes after the update started", "backup": "The backups were still running 30 minutes after backups started"}[waiting]
			if !st.AdmissionOpen || st.Operation.Phase != "failed" || !strings.Contains(st.Operation.Failure, want) || !strings.Contains(st.Operation.Failure, "Reviews were reopened") || (waiting == "backup") == strings.Contains(st.Operation.Failure, "Nothing was changed") || (waiting == "backup") != strings.Contains(st.Operation.Failure, "expire on their own after 7 days") {
				t.Fatalf("waiting %s: open=%v %q", waiting, st.AdmissionOpen, st.Operation.Failure)
			}
			if len(h.cloud.changeSets) != 0 || len(h.cloud.executed()) != 0 {
				t.Fatalf("change sets were left or executed: %v", h.cloud.calls)
			}
		})
	}
}

func (h *harness) atTarget() bool {
	for _, s := range h.cloud.stacks {
		if cfnstack.Parameters(s)["ReleaseID"] != h.target.BundleID {
			return false
		}
	}
	return true
}

// runFrom drives the workflow from Pause on, as the state machine does, and
// returns the first step error.
func (h *harness) runFrom() error {
	for _, step := range []string{"pause", "backup", "apply", "check", "resume"} {
		if step == "backup" {
			if _, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil {
				return e
			}
			h.cloud.complete()
		}
		if _, e := h.step(step); e != nil {
			return e
		}
	}
	return nil
}

// From Pause on, a failed save at any point, however the workflow then ends,
// leaves reviews open only if no count was recorded or the count matched.
// When every stack is at the target, only Check and Resume may reopen them.
func TestEveryFailedSaveFromPauseOnReopensReviewsOnlyIfTheCountMatches(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.through(t, "prepare")
	counter := &failNth{memStore: h.store}
	h.updater.Store = counter
	if e := h.runFrom(); e != nil {
		t.Fatal(e)
	}
	total := counter.saves
	if total < 15 {
		t.Fatalf("only %d saves from Pause to Resume", total)
	}
	for n := 1; n <= total; n++ {
		for _, ending := range []string{"fail", "interrupted", "page"} {
			t.Run(fmt.Sprintf("save%d/%s", n, ending), func(t *testing.T) {
				h := newHarness(t)
				h.start(t)
				h.through(t, "prepare")
				h.updater.Store = &failNth{memStore: h.store, n: n}
				cause := h.runFrom()
				if cause == nil {
					t.Fatal("the failed save was not reported")
				}
				h.updater.Store = h.store
				if n%2 == 0 {
					h.reviews = 7 // history changed while paused
				}
				switch ending {
				case "fail":
					for range 5 {
						out, e := h.fail(cause)
						if e != nil {
							t.Fatal(e)
						}
						if out.Done {
							break
						}
					}
				case "interrupted":
					if e := h.updater.Interrupted(context.Background(), h.state().Operation.Execution, "FAILED"); e != nil {
						t.Fatal(e)
					}
				case "page":
					h.sfn.status = sfnt.ExecutionStatusFailed
					h.clock = h.clock.Add(2 * time.Minute)
					h.get(t, h.page(nil), "/api/status")
				}
				st := h.state()
				if st.Operation.Phase == "running" {
					t.Fatal("the failure was not recorded")
				}
				if st.AdmissionOpen && st.Operation.Reviews != nil && *st.Operation.Reviews != h.reviews {
					t.Fatalf("reviews reopened with %d reviews against %d recorded: %q", h.reviews, *st.Operation.Reviews, st.Operation.Failure)
				}
				if h.atTarget() && st.Operation.Phase != "complete" && (st.AdmissionOpen || st.Operation.Phase != "checks_failed") {
					t.Fatalf("every stack is updated but reviews reopened without Check: open=%v phase=%s %q", st.AdmissionOpen, st.Operation.Phase, st.Operation.Failure)
				}
			})
		}
	}
}

func TestApplyFailureKeepsReviewsPausedWhenTheStacksCannotBeRead(t *testing.T) {
	for _, ending := range []string{"fail", "interrupted"} {
		t.Run(ending, func(t *testing.T) {
			h := newHarness(t)
			h.cloud.rollback = "MultiAgentReviewer"
			h.start(t)
			h.through(t, "prepare", "pause", "backup")
			_, cause := h.step("apply")
			if cause == nil {
				t.Fatal("failed stack update not reported")
			}
			h.cloud.unreadable = errors.New("simulated DescribeStacks failure")
			if ending == "fail" {
				if out, e := h.fail(cause); e != nil || !out.Done {
					t.Fatalf("failure not recorded: %v %v", out, e)
				}
			} else if e := h.updater.Interrupted(context.Background(), h.state().Operation.Execution, "ABORTED"); e != nil {
				t.Fatal(e)
			}
			st := h.state()
			if st.AdmissionOpen || st.Operation.Phase != "failed" || !strings.Contains(st.Operation.Failure, "could not be read") || !strings.Contains(st.Operation.Failure, "Reviews stay paused") {
				t.Fatalf("unreadable stacks: open=%v %s %q", st.AdmissionOpen, st.Operation.Phase, st.Operation.Failure)
			}
		})
	}
}

func TestUpdatePageRecordsAnEndedExecutionAndExplainsUnreadableStatus(t *testing.T) {
	t.Run("ended", func(t *testing.T) {
		h := newHarness(t)
		h.start(t)
		h.through(t, "prepare")
		h.drained = false // stopped while Pause waits for a running review
		if _, err := h.updater.Worker(t.Context(), h.input("pause")); err != nil || h.state().AdmissionOpen {
			t.Fatalf("pause: %v", err)
		}
		kicked := 0
		h.updater.KickReplay = func(context.Context) error { kicked++; return nil }
		h.sfn.status = sfnt.ExecutionStatusTimedOut
		h.clock = h.clock.Add(2 * time.Minute)
		h.get(t, h.page(nil), "/api/status")
		st := h.state()
		if kicked != 1 || st.Operation.Phase != "failed" || !st.AdmissionOpen || !strings.Contains(st.Operation.Failure, "stopped unexpectedly (TIMED_OUT)") {
			t.Fatalf("ended execution not recorded: %+v", st.Operation)
		}
	})
	t.Run("unreadable", func(t *testing.T) {
		h := newHarness(t)
		h.start(t)
		h.through(t, "prepare", "pause")
		h.sfn.err = errors.New("simulated DescribeExecution failure")
		h.clock = h.clock.Add(2 * time.Minute)
		body := h.get(t, h.page(nil), "/")
		st := h.state()
		if !strings.Contains(body, "status could not be read") || !strings.Contains(body, st.Operation.ID+"-1") || !strings.Contains(body, "Step Functions") || strings.Contains(body, "MAR continues automatically") {
			t.Fatalf("unreadable status not explained: %s", body)
		}
		if st.Operation.Phase != "running" || st.AdmissionOpen {
			t.Fatalf("unknown status changed the update: open=%v %+v", st.AdmissionOpen, st.Operation)
		}
	})
}

// Every point before Update starts changing a stack enforces the 15-minute
// limit, even when every dependency is ready; once a stack update has started,
// CloudFormation decides the outcome.
func TestUpdateStopsBeforeChangingAnythingOnceFifteenMinutesHavePassed(t *testing.T) {
	steps := []string{"prepare", "pause", "backup", "apply", "execute"}
	want := map[string]string{
		"prepare": "The update workflow had not started preparing the new version 15 minutes after the update started",
		"pause":   "Pausing reviews had not started 15 minutes after the update started",
		"backup":  "The backups had not started 15 minutes after the update started",
		"apply":   "Updating the stacks had not started 15 minutes after the update started",
	}
	for i, late := range steps {
		t.Run(late, func(t *testing.T) {
			h := newHarness(t)
			started := h.clock
			h.start(t)
			step := late
			if late == "execute" {
				h.through(t, "prepare", "pause", "backup")
				h.cloud.hold = "MarAssets"
				if out, e := h.updater.Worker(context.Background(), h.input("apply")); e != nil || out.Done {
					t.Fatalf("first stack update did not start: %+v %v", out, e)
				}
				step = "apply"
			} else {
				h.through(t, steps[:i]...)
			}
			h.clock = started.Add(15*time.Minute + time.Second)
			if late == "execute" {
				h.cloud.finish("MarAssets")
				if _, cause := h.step(step); cause != nil || !h.atTarget() {
					t.Fatalf("an update already changing stacks did not finish after 15 minutes: %v", cause)
				}
				return
			}
			_, cause := h.step(step)
			if cause == nil || !strings.Contains(cause.Error(), want[late]) {
				t.Fatalf("late %s not stopped: %v", late, cause)
			}
			if i <= 1 && !h.state().AdmissionOpen {
				t.Fatal("admission closed after the limit passed")
			}
			if i <= 2 && len(h.cloud.backupCalls) != 0 {
				t.Fatal("backups started after the limit passed")
			}
			if len(h.cloud.executed()) != 0 || len(h.cloud.changeSets) != 0 {
				t.Fatalf("the installation was changed or change sets were left: %v", h.cloud.calls)
			}
			for range 5 {
				if out, e := h.fail(cause); e != nil || out.Done {
					break
				}
			}
			st := h.state()
			if st.Operation.Phase != "failed" || !st.AdmissionOpen || !strings.Contains(st.Operation.Failure, "Reviews were reopened") {
				t.Fatalf("late %s: open=%v %q", late, st.AdmissionOpen, st.Operation.Failure)
			}
			backedUp := i >= 3
			if backedUp != strings.Contains(st.Operation.Failure, "expire on their own after 7 days") || backedUp == strings.Contains(st.Operation.Failure, "Nothing was changed") {
				t.Fatalf("message misstates the backups: %q", st.Operation.Failure)
			}
		})
	}
}

// Errors MAR writes keep their text through the step Lambda's sanitizing
// boundary, including when they wrap a dependency failure.
func TestWorkerKeepsAuthoredErrorText(t *testing.T) {
	wrapped := fmt.Errorf("dependency: %w", errors.New("internal detail"))
	cases := []struct {
		name, want string
		breakIt    func(*harness)
		steps      []string
		step       string
	}{
		{"release", "could not read release v1.2.3", func(h *harness) {
			h.updater.Release = func(context.Context, Candidate) (install.Bundle, error) { return install.Bundle{}, wrapped }
		}, nil, "prepare"},
		{"drain", "could not check for running reviews", func(h *harness) {
			h.updater.Drain = func(context.Context) (bool, bool, error) { return false, false, wrapped }
		}, []string{"prepare"}, "pause"},
		{"writers", "could not check for running reviews", func(h *harness) {
			h.updater.Writers = func(context.Context) (int, error) { return 0, wrapped }
		}, []string{"prepare"}, "pause"},
		{"template", "Prepare failed: could not upload the assets template", func(h *harness) {
			h.updater.Template = func(context.Context, string, []byte) (string, error) { return "", wrapped }
		}, nil, "prepare"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			h.start(t)
			h.through(t, c.steps...)
			c.breakIt(h)
			_, cause := h.step(c.step)
			if cause == nil || !strings.Contains(cause.Error(), c.want) || strings.Contains(cause.Error(), "internal detail") {
				t.Fatalf("authored text lost: %v", cause)
			}
		})
	}
}

// failWhen fails the first save for which when reports true.
type failWhen struct {
	*memStore
	when   func(before, after State) bool
	failed bool
}

func (s *failWhen) Save(ctx context.Context, before, after State) error {
	if !s.failed && s.when(before, after) {
		s.failed = true
		return errors.New("simulated DynamoDB write failure")
	}
	return s.memStore.Save(ctx, before, after)
}

// slowSave runs on before each save, as a slow write would.
type slowSave struct {
	*memStore
	on func(after State)
}

func (s *slowSave) Save(ctx context.Context, before, after State) error {
	s.on(after)
	return s.memStore.Save(ctx, before, after)
}

// PR #170 review: the limit holds when Update records its first stack update
// just before 15 minutes and the request to CloudFormation would come after.
// No stack is updated; once one has started, the limit no longer applies.
func TestTheLimitIsCheckedRightBeforeTheFirstStackUpdate(t *testing.T) {
	h := newHarness(t)
	started := h.clock
	h.start(t)
	h.through(t, "prepare", "pause", "backup")
	h.clock = started.Add(15*time.Minute - time.Second)
	h.updater.Store = &slowSave{memStore: h.store, on: func(after State) {
		if changeState(after, "MarAssets") == "executing" {
			h.clock = h.clock.Add(2 * time.Second)
		}
	}}
	_, e := h.updater.Worker(context.Background(), h.input("apply"))
	if e == nil || !strings.Contains(e.Error(), "Updating the stacks had not started 15 minutes") || len(h.cloud.executed()) != 0 {
		t.Fatalf("a stack update started after the limit: %v %v", e, h.cloud.calls)
	}

	h = newHarness(t)
	started = h.clock
	h.start(t)
	h.through(t, "prepare", "pause", "backup")
	h.cloud.hold = "MultiAgentReviewer"
	h.clock = started.Add(14 * time.Minute)
	if out, e := h.updater.Worker(context.Background(), h.input("apply")); e != nil || out.Done {
		t.Fatalf("apply: %+v %v", out, e)
	}
	h.clock = started.Add(time.Hour)
	h.cloud.finish("MultiAgentReviewer")
	h.through(t, "apply")
	if !slices.Equal(h.cloud.executed(), []string{"MarAssets", "MultiAgentReviewer", LifecycleStack}) {
		t.Fatalf("the limit stopped an update that had started: %v", h.cloud.calls)
	}
}

// PR #170 review, round 2: the first stack update was requested just before
// the limit, and CloudFormation still reports its change set as available
// when Apply looks again after the limit. Apply repeats the request instead
// of reporting that nothing was changed.
func TestAStackUpdateRequestedBeforeTheLimitIsNotReportedAsNotStarted(t *testing.T) {
	h := newHarness(t)
	started := h.clock
	h.start(t)
	h.through(t, "prepare", "pause", "backup")
	h.clock = started.Add(14*time.Minute + 58*time.Second)
	h.cloud.lag = "MarAssets"
	if out, e := h.updater.Worker(context.Background(), h.input("apply")); e != nil || out.Done {
		t.Fatalf("apply: %+v %v", out, e)
	}
	h.clock = started.Add(15*time.Minute + time.Minute)
	h.through(t, "apply")
	if !slices.Equal(h.cloud.executed(), []string{"MarAssets", "MarAssets", "MultiAgentReviewer", LifecycleStack}) {
		t.Fatalf("stacks: %v", h.cloud.calls)
	}
}

// PR #170 review, round 3: once a stack update may have been requested, a
// temporary CloudFormation read error makes Apply look again instead of
// failing a healthy update. Before that, any error still fails the update
// with nothing changed, and errors that are not temporary always fail it.
func TestTemporaryCloudFormationErrorsAfterAStackUpdateStartsAreRechecked(t *testing.T) {
	throttled := &smithy.GenericAPIError{Code: "Throttling", Message: "Rate exceeded"}

	h := newHarness(t)
	h.start(t)
	h.through(t, "prepare", "pause", "backup")
	h.cloud.describeErr = throttled
	if _, e := h.updater.Worker(context.Background(), h.input("apply")); e == nil || len(h.cloud.executed()) != 0 {
		t.Fatalf("before any stack update: %v %v", e, h.cloud.calls)
	}

	h = newHarness(t)
	h.start(t)
	h.through(t, "prepare", "pause", "backup")
	h.cloud.hold = "MultiAgentReviewer"
	if out, e := h.updater.Worker(context.Background(), h.input("apply")); e != nil || out.Done {
		t.Fatalf("apply: %+v %v", out, e)
	}
	h.cloud.describeErr = throttled
	if out, e := h.updater.Worker(context.Background(), h.input("apply")); e != nil || out.Done {
		t.Fatalf("a throttled change set read failed the update: %+v %v", out, e)
	}
	h.cloud.describeErr = nil
	h.cloud.finish("MultiAgentReviewer")
	h.cloud.unreadable = throttled
	if out, e := h.updater.Worker(context.Background(), h.input("apply")); e != nil || out.Done {
		t.Fatalf("a throttled stack read failed the update: %+v %v", out, e)
	}
	h.cloud.unreadable = nil
	h.through(t, "apply")
	if !slices.Equal(h.cloud.executed(), []string{"MarAssets", "MultiAgentReviewer", LifecycleStack}) {
		t.Fatalf("stacks: %v", h.cloud.calls)
	}

	h = newHarness(t)
	h.start(t)
	h.through(t, "prepare", "pause", "backup")
	h.cloud.hold = "MultiAgentReviewer"
	if out, e := h.updater.Worker(context.Background(), h.input("apply")); e != nil || out.Done {
		t.Fatalf("apply: %+v %v", out, e)
	}
	h.cloud.unreadable = &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}
	if _, e := h.updater.Worker(context.Background(), h.input("apply")); e == nil || !strings.Contains(e.Error(), "could not read stack MarAssets: AWS AccessDenied") {
		t.Fatalf("an error that is not temporary did not fail the update: %v", e)
	}
}

// changeState is the saved state of stack's change set.
func changeState(st State, stack string) string {
	if st.Operation == nil {
		return ""
	}
	for _, c := range st.Operation.Changes {
		if c.Stack == stack {
			return c.State
		}
	}
	return ""
}

// Apply records a stack update as starting before it starts it, so a lost
// record never hides a started update: without the record nothing started and
// the 15-minute limit still applies; with it, the limit no longer does and the
// real stacks decide the outcome.
func TestApplyRecordsEachStackUpdateBeforeStartingIt(t *testing.T) {
	for _, lost := range []string{"executing", "updated"} {
		t.Run(lost, func(t *testing.T) {
			h := newHarness(t)
			h.start(t)
			h.through(t, "prepare", "pause", "backup")
			h.updater.Store = &failWhen{memStore: h.store, when: func(before, after State) bool {
				return changeState(after, "MarAssets") == lost && changeState(before, "MarAssets") != lost
			}}
			_, cause := h.step("apply")
			if cause == nil {
				t.Fatal("the failed save was not reported")
			}
			if executed := h.cloud.executed(); (lost == "executing") != (len(executed) == 0) {
				t.Fatalf("lost %s record: executed %v", lost, executed)
			}
			h.updater.Store = h.store
			h.clock = h.clock.Add(30 * time.Minute)
			_, cause = h.updater.Worker(context.Background(), h.input("apply"))
			if lost == "executing" {
				if cause == nil || !strings.Contains(cause.Error(), "Updating the stacks had not started 15 minutes") || len(h.cloud.executed()) != 0 {
					t.Fatalf("nothing had started, yet the limit did not stop it: %v %v", cause, h.cloud.calls)
				}
			} else if cause != nil && strings.Contains(cause.Error(), "15 minutes") {
				t.Fatalf("the limit stopped an update that had changed a stack: %v", cause)
			}
			if cause == nil {
				return // Apply carries on with the stacks.
			}
			for range 5 {
				if out, e := h.fail(cause); e != nil || out.Done {
					break
				}
			}
			st := h.state()
			if lost == "executing" != strings.Contains(st.Operation.Failure, "not changed") {
				t.Fatalf("failure misstates what changed: %q", st.Operation.Failure)
			}
		})
	}
}

// The count recorded when reviews were paused stays the baseline until they
// reopen, even across a new update started while they stayed paused.
func TestReviewCountFromThePausedUpdateIsKeptByTheNextUpdate(t *testing.T) {
	h := newHarness(t)
	page := h.page(nil)
	h.start(t)
	h.through(t, "prepare", "pause", "backup")
	h.updater.Store = &failWhen{memStore: h.store, when: func(before, after State) bool {
		return changeState(after, LifecycleStack) == "updated" && changeState(before, LifecycleStack) != "updated"
	}}
	_, cause := h.step("apply")
	if cause == nil || !h.atTarget() {
		t.Fatal("did not reach a completed Apply with a failed save")
	}
	h.updater.Store = h.store
	h.reviews, h.cloud.unreadable = 0, errors.New("simulated DescribeStacks failure")
	if _, e := h.fail(cause); e != nil {
		t.Fatal(e)
	}
	h.cloud.unreadable = nil
	if st := h.state(); st.AdmissionOpen || st.Operation.Phase != "failed" {
		t.Fatalf("unknown outcome did not keep reviews paused: %+v", st.Operation)
	}
	if w := h.post(t, page, "start", 1); w.Code != 303 {
		t.Fatalf("start again: %d %s", w.Code, w.Body.String())
	}
	h.through(t, "prepare", "pause", "backup", "apply")
	_, cause = h.step("check")
	if cause == nil || !strings.Contains(cause.Error(), "0 reviews, but 41") {
		t.Fatalf("lost history passed Check against a fresh baseline: %v", cause)
	}
	if _, e := h.fail(cause); e != nil {
		t.Fatal(e)
	}
	if st := h.state(); st.AdmissionOpen || st.Operation.Phase != "checks_failed" {
		t.Fatalf("reviews reopened: %+v", st.Operation)
	}
}

// The workflow times out during the last stack update, CloudFormation then
// finishes, and the owner starts again; a failure before Apply must not reopen
// reviews while the count differs from the one recorded when they paused.
func TestRestartAfterTimedOutApplyKeepsReviewsPausedUntilTheCountMatches(t *testing.T) {
	h := newHarness(t)
	page := h.page(nil)
	h.start(t)
	h.through(t, "prepare", "pause", "backup")
	for range 20 {
		if _, e := h.updater.Worker(context.Background(), h.input("apply")); e != nil {
			t.Fatal(e)
		}
		if o := h.state().Operation; len(o.Changes) == 3 && o.Changes[2].State == "executing" {
			break
		}
	}
	h.cloud.stacks[LifecycleStack].StackStatus = ct.StackStatusUpdateInProgress
	if e := h.updater.Interrupted(context.Background(), h.state().Operation.Execution, "TIMED_OUT"); e != nil {
		t.Fatal(e)
	}
	h.cloud.stacks[LifecycleStack].StackStatus = ct.StackStatusUpdateComplete
	h.reviews = 0
	if st := h.state(); st.AdmissionOpen || st.Operation.Phase != "failed" {
		t.Fatalf("timed-out Apply: open=%v %+v", st.AdmissionOpen, st.Operation)
	}
	if w := h.post(t, page, "start", 1); w.Code != 303 {
		t.Fatalf("start again: %d %s", w.Code, w.Body.String())
	}
	h.updater.Release = func(context.Context, Candidate) (install.Bundle, error) {
		return install.Bundle{}, errors.New("release download failed")
	}
	_, cause := h.step("prepare")
	if cause == nil {
		t.Fatal("prepare did not fail")
	}
	if _, e := h.fail(cause); e != nil {
		t.Fatal(e)
	}
	st := h.state()
	if st.AdmissionOpen || st.WritersOpen || st.Operation.Phase != "checks_failed" || !strings.Contains(st.Operation.Failure, "0 reviews, but 41") {
		t.Fatalf("reviews reopened with a changed count: open=%v %s %q", st.AdmissionOpen, st.Operation.Phase, st.Operation.Failure)
	}
	if body := h.get(t, page, "/"); !strings.Contains(body, "Run checks again") {
		t.Fatal("Run checks again is not offered")
	}
	h.reviews = 41
	if w := h.post(t, page, "retry-checks", 1); w.Code != 303 {
		t.Fatalf("retry checks: %d %s", w.Code, w.Body.String())
	}
	h.through(t, "check", "resume")
	if st = h.state(); !st.AdmissionOpen || st.Operation.Phase != "complete" || st.Binding.Installed != h.target.BundleID {
		t.Fatalf("passing checks did not resume at the target: open=%v %+v", st.AdmissionOpen, st.Operation)
	}
}

// Run checks again after a failure that left the stacks at the old release
// reopens reviews once the checks pass, without recording the target.
func TestRunChecksAgainAfterAFailureBeforeApplyReopensWithoutInstalling(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.through(t, "prepare", "pause")
	if _, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil {
		t.Fatal(e)
	}
	h.cloud.jobs["job-1"] = bt.BackupJobStateFailed
	h.reviews = 40
	_, cause := h.step("backup")
	if _, e := h.fail(cause); e != nil {
		t.Fatal(e)
	}
	if st := h.state(); st.AdmissionOpen || st.Operation.Phase != "checks_failed" {
		t.Fatalf("changed count reopened reviews: %+v", st.Operation)
	}
	h.reviews = 41
	if e := h.controller().RetryChecks(context.Background(), 1, h.state().Revision); e != nil {
		t.Fatal(e)
	}
	h.through(t, "check", "resume")
	st := h.state()
	if !st.AdmissionOpen || !st.WritersOpen || st.Operation.Phase != "failed" || st.Binding.Installed == h.target.BundleID || !strings.Contains(st.Operation.Failure, "Reviews were reopened") {
		t.Fatalf("passing checks without the target: open=%v installed=%s %+v", st.AdmissionOpen, st.Binding.Installed, st.Operation)
	}
}

// Exactly one function in the package reopens reviews.
func TestOnlyReopenSetsTheReviewGatesOpen(t *testing.T) {
	fset := token.NewFileSet()
	packages, e := parser.ParseDir(fset, ".", func(f fs.FileInfo) bool { return !strings.HasSuffix(f.Name(), "_test.go") }, 0)
	if e != nil {
		t.Fatal(e)
	}
	gate := func(x ast.Expr) bool {
		var name string
		switch x := x.(type) {
		case *ast.SelectorExpr:
			name = x.Sel.Name
		case *ast.Ident:
			name = x.Name
		}
		return name == "AdmissionOpen" || name == "WritersOpen"
	}
	opens := func(x ast.Expr) bool { id, ok := x.(*ast.Ident); return !ok || id.Name != "false" }
	var setters []string
	for _, p := range packages {
		for _, file := range p.Files {
			for _, d := range file.Decls {
				f, ok := d.(*ast.FuncDecl)
				if !ok {
					continue
				}
				// Receiver-qualified, so only Updater.reopen and Store.Initialize match.
				name := f.Name.Name
				if f.Recv != nil && len(f.Recv.List) == 1 {
					receiver := f.Recv.List[0].Type
					if star, ok := receiver.(*ast.StarExpr); ok {
						receiver = star.X
					}
					if id, ok := receiver.(*ast.Ident); ok {
						name = id.Name + "." + name
					}
				}
				ast.Inspect(f, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.AssignStmt:
						for i, l := range n.Lhs {
							if gate(l) && (len(n.Rhs) != len(n.Lhs) || opens(n.Rhs[i])) {
								setters = append(setters, name)
							}
						}
					case *ast.CompositeLit: // State{...}; other types only copy the gates
						if id, ok := n.Type.(*ast.Ident); ok && id.Name == "State" {
							for _, x := range n.Elts {
								if kv, ok := x.(*ast.KeyValueExpr); ok && gate(kv.Key) && opens(kv.Value) {
									setters = append(setters, name)
								}
							}
						}
					}
					return true
				})
			}
		}
	}
	// Initialize creates the record of a new installation; nothing is paused yet.
	setters = slices.DeleteFunc(setters, func(name string) bool { return name == "Store.Initialize" })
	if setters = slices.Compact(setters); len(setters) != 1 || setters[0] != "Updater.reopen" {
		t.Fatalf("review gates are opened outside Updater.reopen: %v", setters)
	}
}

// refusedStart is a Step Functions client whose StartExecution fails.
type refusedStart struct{ fakeExecutions }

func (*refusedStart) StartExecution(context.Context, *sfn.StartExecutionInput, ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
	return nil, &smithy.GenericAPIError{Code: "ExecutionLimitExceeded", Message: "simulated"}
}

func TestWorkflowThatDoesNotStartIsRecordedInTheDynamoDBStore(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	h := newHarness(t)
	st, e := store.Read(ctx)
	if e != nil {
		t.Fatal(e)
	}
	next := st
	next.Binding = h.state().Binding
	if e = store.Save(ctx, st, next); e != nil {
		t.Fatal(e)
	}
	st, _ = store.Read(ctx)
	c := Controller{Store: store, SFN: &refusedStart{}, Stacks: h.cloud, Machine: machineARN, Now: h.updater.Now}
	if e = c.Start(ctx, 1, Readiness(st, h.target), h.target); e == nil || strings.Contains(e.Error(), "recording that also failed") {
		t.Fatalf("a failed start was not reported, or its record was not saved: %v", e)
	}
	st, _ = store.Read(ctx)
	if st.Operation == nil || st.Operation.Phase != "failed" || !strings.Contains(st.Operation.Failure, "could not be started") || !st.AdmissionOpen {
		t.Fatalf("the update that never started is not recorded as failed: %+v", st.Operation)
	}
	c.SFN = &fakeExecutions{}
	if e = c.Start(ctx, 1, Readiness(st, h.target), h.target); e != nil {
		t.Fatalf("a new update cannot start after a failed start: %v", e)
	}
}

// A stack that reports the new ReleaseID but ended in a failed status is not
// updated, so Run checks again cannot record the release as installed.
func TestStackInAFailedStatusAtTheNewReleaseIsNotUpdated(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.through(t, "prepare", "pause", "backup", "apply")
	h.cloud.unhealthy = "https://webhook.test"
	_, cause := h.step("check")
	if _, e := h.fail(cause); e != nil || h.state().Operation.Phase != "checks_failed" {
		t.Fatalf("check failure not recorded: %v %+v", e, h.state().Operation)
	}
	h.cloud.unhealthy = ""
	h.cloud.stacks["MultiAgentReviewer"].StackStatus = ct.StackStatusUpdateRollbackFailed
	st := h.state()
	if e := h.controller().RetryChecks(context.Background(), 1, st.Revision); e != nil {
		t.Fatal(e)
	}
	h.through(t, "check", "resume")
	st = h.state()
	if st.Operation.Phase == "complete" || st.Binding.Installed == h.target.BundleID {
		t.Fatalf("a stack in UPDATE_ROLLBACK_FAILED was counted as updated: %+v", st.Operation)
	}
}

// Aurora Serverless v2 answers DatabaseResumingException while it resumes from
// auto-pause; the update waits for it as it waits for other AWS work.
func TestUpdateWaitsWhileTheReviewHistoryDatabaseResumes(t *testing.T) {
	h := newHarness(t)
	resuming := 0
	var transient error = &rdsdatatypes.DatabaseResumingException{Message: aws.String("resuming")}
	count := h.updater.Reviews
	h.updater.Reviews = func(ctx context.Context) (int64, error) {
		if resuming > 0 {
			resuming--
			return 0, fmt.Errorf("count: %w", transient)
		}
		return count(ctx)
	}
	h.start(t)
	h.through(t, "prepare")
	resuming = 2
	h.through(t, "pause", "backup", "apply")
	transient = &rdsdatatypes.DatabaseUnavailableException{Message: aws.String("scaling")}
	resuming = 2
	h.through(t, "check", "resume")
	if st := h.state(); st.Operation.Phase != "complete" || !st.AdmissionOpen {
		t.Fatalf("update did not wait for the resuming database: %+v", st.Operation)
	}
}

// A statement timeout or internal error does not resolve on its own: Check
// fails with its own message instead of waiting, and the owner can run the
// checks again.
func TestCheckFailsOnDatabaseErrorsThatDoNotResolveOnTheirOwn(t *testing.T) {
	for _, cause := range []error{&rdsdatatypes.StatementTimeoutException{Message: aws.String("timeout")}, &rdsdatatypes.InternalServerErrorException{Message: aws.String("internal")}} {
		h := newHarness(t)
		h.start(t)
		h.through(t, "prepare", "pause", "backup", "apply")
		h.updater.Reviews = func(context.Context) (int64, error) { return 0, fmt.Errorf("count: %w", cause) }
		out, e := h.updater.Worker(context.Background(), h.input("check"))
		if e == nil || out.Done || !strings.Contains(e.Error(), "could not count saved reviews") {
			t.Fatalf("check waited on %T: %v %v", cause, out, e)
		}
		if _, e = h.fail(e); e != nil {
			t.Fatal(e)
		}
		if st := h.state(); st.Operation.Phase != "checks_failed" || st.AdmissionOpen {
			t.Fatalf("%T: %+v", cause, st.Operation)
		}
	}
}

// Once a stack update fails, no change set planned for a later stack may stay
// executable.
func TestFailedStackUpdateDiscardsTheRemainingChangeSets(t *testing.T) {
	h := newHarness(t)
	h.cloud.rollback = "MultiAgentReviewer"
	h.start(t)
	h.through(t, "prepare", "pause", "backup")
	_, cause := h.step("apply")
	h.cloud.stacks["MultiAgentReviewer"].StackStatus = ct.StackStatusUpdateRollbackComplete
	if out, e := h.fail(cause); e != nil || !out.Done {
		t.Fatalf("failure handling did not finish: %v %v", out, e)
	}
	for _, cs := range h.cloud.changeSets {
		if cs.stack == LifecycleStack {
			t.Fatalf("the lifecycle change set is still executable: %v", h.cloud.calls)
		}
	}
}

func TestUpdateRefusesToReplaceTheImageRepository(t *testing.T) {
	change := ct.Change{ResourceChange: &ct.ResourceChange{Action: ct.ChangeActionModify, ResourceType: aws.String("AWS::ECR::Repository"), LogicalResourceId: aws.String("Images"), Replacement: ct.ReplacementTrue}}
	if e := DataStoreChanges("MarAssets", []ct.Change{change}); e == nil || !strings.Contains(e.Error(), "Images") {
		t.Fatalf("replacing the image repository was allowed: %v", e)
	}
}

// failPlanSave fails the save that records newly planned change sets.
type failPlanSave struct{ *memStore }

func (s failPlanSave) Save(ctx context.Context, before, after State) error {
	if after.Operation != nil && len(after.Operation.Changes) > 0 && len(before.Operation.Changes) == 0 {
		return errors.New("simulated DynamoDB write failure")
	}
	return s.memStore.Save(ctx, before, after)
}

// Planning that does not finish deletes every change set it created; those
// plans have not been checked for data-store replacement.
func TestUnfinishedPlanningLeavesNoChangeSets(t *testing.T) {
	for _, name := range []string{"save", "stack"} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.start(t)
			if name == "save" {
				h.updater.Store = failPlanSave{h.store}
			} else {
				h.cloud.stacks[LifecycleStack].StackStatus = ct.StackStatusUpdateInProgress
			}
			if _, e := h.updater.Worker(context.Background(), h.input("prepare")); e == nil || !strings.HasPrefix(e.Error(), "Prepare failed: ") {
				t.Fatalf("planning did not fail as Prepare: %v", e)
			}
			if !slices.Contains(h.cloud.calls, "plan MarAssets") || len(h.cloud.changeSets) != 0 {
				t.Fatalf("unchecked change sets were left: %d %v", len(h.cloud.changeSets), h.cloud.calls)
			}
		})
	}
}

// A stack still changing when Resume runs is Resume's failure, not a failed
// check: the stored message and the page name Resume, reviews stay paused,
// and running the checks again reopens them once the stack settles.
func TestResumeWhileAStackIsChangingNamesResume(t *testing.T) {
	h := newHarness(t)
	page := h.page(nil)
	h.start(t)
	h.through(t, "prepare", "pause", "backup", "apply", "check")
	stack := h.cloud.stacks["MultiAgentReviewer"]
	settled := stack.StackStatus
	stack.StackStatus = ct.StackStatusUpdateInProgress
	_, cause := h.step("resume")
	if cause == nil {
		t.Fatal("Resume reopened reviews while a stack was changing")
	}
	if _, e := h.fail(cause); e != nil {
		t.Fatal(e)
	}
	st := h.state()
	if st.AdmissionOpen || st.Operation.Phase != "checks_failed" || st.Operation.Step != "resume" {
		t.Fatalf("unsettled Resume: open=%v %+v", st.AdmissionOpen, st.Operation)
	}
	if want := "Resume failed: a CloudFormation stack is still changing. Reviews stay paused."; st.Operation.Failure != want {
		t.Fatalf("failure = %q, want %q", st.Operation.Failure, want)
	}
	body := h.get(t, page, "/")
	for _, want := range []string{"Resume needs attention.", "Reviews stay paused because the Resume step did not finish.", "Resume failed: a CloudFormation stack is still changing.", "Run checks again", "Reviews reopen when the checks pass and Resume finishes."} {
		if !strings.Contains(body, want) {
			t.Fatalf("page lacks %q: %s", want, body)
		}
	}
	if lower := strings.ToLower(body); strings.Contains(lower, "check failed") || strings.Contains(lower, "when every check passes") {
		t.Fatalf("page calls Resume's failure a failed check: %s", body)
	}
	stack.StackStatus = settled
	if w := h.post(t, page, "retry-checks", 1); w.Code != 303 {
		t.Fatalf("retry checks failed: %d %s", w.Code, w.Body.String())
	}
	h.through(t, "check", "resume")
	if st = h.state(); st.Operation.Phase != "complete" || !st.AdmissionOpen {
		t.Fatalf("checks run again after the stack settled: open=%v %+v", st.AdmissionOpen, st.Operation)
	}
}

func TestReviewCountCheckDuringResumeOffersRetryChecks(t *testing.T) {
	h := newHarness(t)
	page := h.page(nil)
	h.start(t)
	h.through(t, "prepare", "pause", "backup", "apply", "check")
	h.reviews = 40
	_, cause := h.step("resume")
	if cause == nil || !strings.Contains(cause.Error(), "Check failed: review history has 40 reviews") {
		t.Fatalf("resume did not report the failed check: %v", cause)
	}
	if _, err := h.fail(cause); err != nil {
		t.Fatal(err)
	}
	if st := h.state(); st.AdmissionOpen || st.WritersOpen || st.Operation.Phase != "checks_failed" || st.Operation.Step != "resume" {
		t.Fatalf("resume did not hold both review gates closed: %+v", st)
	}
	body := h.get(t, page, "/")
	for _, want := range []string{"Checks need attention.", "Run checks again", "Reviews stay paused because a check failed."} {
		if !strings.Contains(body, want) {
			t.Fatalf("page lacks %q: %s", want, body)
		}
	}
	h.reviews = 41
	if w := h.post(t, page, "retry-checks", 1); w.Code != 303 {
		t.Fatalf("retry checks: %d %s", w.Code, w.Body.String())
	}
	h.through(t, "check", "resume")
	if st := h.state(); st.Operation.Phase != "complete" || !st.AdmissionOpen || !st.WritersOpen {
		t.Fatalf("retry did not complete and reopen both gates: %+v", st)
	}
}

// A new update cannot start while a stack from an earlier update is still
// changing; reviews stay paused until the stacks settle.
func TestStartWaitsUntilEveryStackHasSettled(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.through(t, "prepare", "pause", "backup")
	h.cloud.rollback = "MultiAgentReviewer"
	_, cause := h.step("apply")
	if e := h.updater.Interrupted(context.Background(), h.state().Operation.Execution, "TIMED_OUT"); e != nil || cause == nil {
		t.Fatal(e, cause)
	}
	st := h.state()
	if st.Operation.Phase != "failed" || st.AdmissionOpen {
		t.Fatalf("interrupted apply: %+v", st.Operation)
	}
	if e := h.controller().Start(context.Background(), 1, Readiness(st, h.target), h.target); e == nil || !strings.Contains(e.Error(), "still changing") {
		t.Fatalf("an update started while a stack was still changing: %v", e)
	}
	if after := h.state(); after.Revision != st.Revision || after.AdmissionOpen {
		t.Fatalf("a refused start changed the update state: %+v", after)
	}
	h.cloud.stacks["MultiAgentReviewer"].StackStatus = ct.StackStatusUpdateRollbackComplete
	h.cloud.rollback = ""
	h.start(t)
	h.through(t, "prepare", "pause", "backup", "apply", "check", "resume")
	if st = h.state(); st.Operation.Phase != "complete" || !st.AdmissionOpen {
		t.Fatalf("update after the stacks settled: %+v", st.Operation)
	}
}

// Change-set cleanup is best effort: the failure step deletes this attempt's
// change sets once more, and one that cannot be deleted is logged without
// delaying the outcome.
func TestUndeletableChangeSetDoesNotDelayTheOutcome(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.cloud.stacks[LifecycleStack].StackStatus = ct.StackStatusUpdateInProgress
	h.cloud.busy = 3
	_, cause := h.updater.Worker(context.Background(), h.input("prepare"))
	if cause == nil || len(h.cloud.changeSets) != 2 {
		t.Fatalf("planning did not fail with two change sets left: %v %d", cause, len(h.cloud.changeSets))
	}
	if out, e := h.fail(cause); e != nil || !out.Done || len(h.cloud.changeSets) != 1 {
		t.Fatalf("an undeletable change set delayed failure handling: %v %v %d", out, e, len(h.cloud.changeSets))
	}
	if st := h.state(); st.Operation.Phase != "failed" || !st.AdmissionOpen {
		t.Fatalf("failed planning: %+v", st.Operation)
	}
}

// lostPlanSave writes the newly planned change sets but reports an error.
type lostPlanSave struct{ *memStore }

func (s lostPlanSave) Save(ctx context.Context, before, after State) error {
	if e := s.memStore.Save(ctx, before, after); e != nil || len(after.Operation.Changes) == 0 || len(before.Operation.Changes) > 0 {
		return e
	}
	return errors.New("simulated lost DynamoDB response")
}

// When the save recording planned change sets reports an error although it
// was written, the update still ends safely: nothing executed, no change set
// left, reviews reopened by the rule.
func TestAmbiguousSaveOfPlannedChangeSetsEndsSafely(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.updater.Store = lostPlanSave{h.store}
	_, cause := h.updater.Worker(context.Background(), h.input("prepare"))
	h.updater.Store = h.store
	if cause == nil || len(h.state().Operation.Changes) != 3 {
		t.Fatalf("the planned change sets were not recorded behind an error: %v", cause)
	}
	if out, e := h.fail(cause); e != nil || !out.Done {
		t.Fatal(out, e)
	}
	st := h.state()
	if st.Operation.Phase != "failed" || !st.AdmissionOpen || len(h.cloud.changeSets) != 0 || len(h.cloud.executed()) != 0 {
		t.Fatalf("ambiguous save: open=%v %+v %v", st.AdmissionOpen, st.Operation, h.cloud.calls)
	}
}

// A stack MAR changed is updated only if its executed change set ended
// UPDATE_COMPLETE; one that rolled back is a failed Apply whatever ReleaseID it
// reports. A stack already at the target release, whose change set has no
// changes, needs no update.
func TestApplyAcceptsOnlyCompletedChangesButStacksAlreadyAtTheRelease(t *testing.T) {
	for _, changed := range []bool{true, false} {
		h := newHarness(t)
		h.cloud.rollback, h.cloud.rolledBack = "MultiAgentReviewer", ct.StackStatusUpdateRollbackComplete
		app := h.cloud.stacks["MultiAgentReviewer"]
		app.Parameters[0].ParameterValue = aws.String(h.target.BundleID)
		app.StackStatus = ct.StackStatusUpdateRollbackComplete
		if changed {
			h.cloud.planned["MultiAgentReviewer"] = []ct.Change{{ResourceChange: &ct.ResourceChange{Action: ct.ChangeActionModify, ResourceType: aws.String("AWS::Lambda::Function"), LogicalResourceId: aws.String("Other"), Replacement: ct.ReplacementFalse}}}
		}
		h.start(t)
		h.through(t, "prepare", "pause", "backup")
		_, e := h.step("apply")
		if changed != (e != nil && strings.Contains(e.Error(), "did not update MultiAgentReviewer")) {
			t.Fatalf("changed=%v: %v", changed, e)
		}
		if !changed {
			h.through(t, "check", "resume")
			if st := h.state(); st.Operation.Phase != "complete" {
				t.Fatalf("a stack already at the release: %+v", st.Operation)
			}
		}
	}
}

func TestUpdateAppliesInPlaceArtifactLockAndRemovesBackupSchedule(t *testing.T) {
	h := newHarness(t)
	h.cloud.planned["MarAssets"] = []ct.Change{{ResourceChange: &ct.ResourceChange{
		LogicalResourceId: aws.String("Artifacts82DD59A1"), ResourceType: aws.String("AWS::S3::Bucket"),
		PhysicalResourceId: aws.String("marassets-artifacts82dd59a1-existing"),
		Action:             ct.ChangeActionModify, Replacement: ct.ReplacementFalse,
	}}}
	for _, removed := range [][2]string{
		{"ReviewFilesBackupPlan", "AWS::Backup::BackupPlan"},
		{"ReviewFilesSelection", "AWS::Backup::BackupSelection"},
		{"AWSBackupS3Role", "AWS::IAM::Role"},
	} {
		h.cloud.planned["MultiAgentReviewer"] = append(h.cloud.planned["MultiAgentReviewer"], ct.Change{ResourceChange: &ct.ResourceChange{
			LogicalResourceId: aws.String(removed[0]), ResourceType: aws.String(removed[1]), Action: ct.ChangeActionRemove,
		}})
	}
	h.start(t)
	h.through(t, "prepare")
	for _, plan := range h.cloud.changeSets {
		want := h.updater.DeploymentRole
		if plan.stack == "MarAssets" {
			want = fakeAssetsDeploymentRole
		}
		if plan.role != want {
			t.Fatalf("%s planned with role %q, want %q", plan.stack, plan.role, want)
		}
	}
	h.through(t, "pause", "backup", "apply", "check", "resume")
	if st := h.state(); !st.AdmissionOpen || st.Binding.Installed != h.target.BundleID {
		t.Fatalf("the in-place upgrade did not complete: %+v", st)
	}
}

func TestChangeParametersOmitsUndeployedTemplateParameter(t *testing.T) {
	template := []byte(`{"Parameters":{"NewOption":{"Default":"safe"},"LogLevel":{"Default":"INFO"}}}`)
	current := []ct.Parameter{{ParameterKey: aws.String("LogLevel"), ParameterValue: aws.String("DEBUG")}}
	got, err := changeParameters(template, current, nil, "")
	if err != nil || len(got) != 1 || aws.ToString(got[0].ParameterKey) != "LogLevel" || !aws.ToBool(got[0].UsePreviousValue) || got[0].ParameterValue != nil {
		t.Fatalf("parameters = %+v, %v, want only deployed LogLevel carried forward", got, err)
	}
}

func TestDataStoreChangesLegacyKeyRetirementBridge(t *testing.T) {
	addVaultV2 := ct.Change{ResourceChange: &ct.ResourceChange{
		Action:            ct.ChangeActionAdd,
		ResourceType:      aws.String("AWS::Backup::BackupVault"),
		LogicalResourceId: aws.String("PreUpdateVaultV2ABC12345"),
	}}
	removeKey := ct.Change{ResourceChange: &ct.ResourceChange{
		Action:            ct.ChangeActionRemove,
		ResourceType:      aws.String("AWS::KMS::Key"),
		LogicalResourceId: aws.String("RecoveryKey1234ABCD"),
		PolicyAction:      ct.PolicyActionRetain,
	}}
	removeLegacyVault := ct.Change{ResourceChange: &ct.ResourceChange{
		Action:            ct.ChangeActionRemove,
		ResourceType:      aws.String("AWS::Backup::BackupVault"),
		LogicalResourceId: aws.String("PreUpdateVault08CD257C"),
		PolicyAction:      ct.PolicyActionRetain,
	}}

	// Allowed on MultiAgentReviewerLifecycle when PreUpdateVaultV2 is added in the same change set and PolicyAction is Retain.
	if err := DataStoreChanges(LifecycleStack, []ct.Change{addVaultV2, removeKey, removeLegacyVault}); err != nil {
		t.Fatalf("expected legacy RecoveryKey + PreUpdateVault retirement with PreUpdateVaultV2 Add to be allowed, got: %v", err)
	}

	// Refused when PolicyAction is Delete or missing even with PreUpdateVaultV2 Add.
	for _, unsafe := range []ct.Change{
		{ResourceChange: &ct.ResourceChange{Action: ct.ChangeActionRemove, ResourceType: aws.String("AWS::KMS::Key"), LogicalResourceId: aws.String("RecoveryKey1234ABCD"), PolicyAction: ct.PolicyActionDelete}},
		{ResourceChange: &ct.ResourceChange{Action: ct.ChangeActionRemove, ResourceType: aws.String("AWS::KMS::Key"), LogicalResourceId: aws.String("RecoveryKey1234ABCD")}},
		{ResourceChange: &ct.ResourceChange{Action: ct.ChangeActionRemove, ResourceType: aws.String("AWS::Backup::BackupVault"), LogicalResourceId: aws.String("PreUpdateVault08CD257C"), PolicyAction: ct.PolicyActionDelete}},
		{ResourceChange: &ct.ResourceChange{Action: ct.ChangeActionRemove, ResourceType: aws.String("AWS::Backup::BackupVault"), LogicalResourceId: aws.String("PreUpdateVault08CD257C")}},
	} {
		if err := DataStoreChanges(LifecycleStack, []ct.Change{addVaultV2, unsafe}); err == nil {
			t.Fatalf("expected non-Retain removal of %s to be refused", aws.ToString(unsafe.ResourceChange.LogicalResourceId))
		}
	}

	// Refused without PreUpdateVaultV2 Add.
	if err := DataStoreChanges(LifecycleStack, []ct.Change{removeKey}); err == nil {
		t.Fatal("expected removing RecoveryKey without PreUpdateVaultV2 Add to be refused")
	}
	if err := DataStoreChanges(LifecycleStack, []ct.Change{removeLegacyVault}); err == nil {
		t.Fatal("expected removing PreUpdateVault08CD257C without PreUpdateVaultV2 Add to be refused")
	}

	// Refused on non-lifecycle stacks even with PreUpdateVaultV2 present.
	if err := DataStoreChanges("MultiAgentReviewer", []ct.Change{addVaultV2, removeKey}); err == nil {
		t.Fatal("expected removing KMS key in MultiAgentReviewer to be refused")
	}

	// Other lifecycle data stores (DynamoDB Control table, S3 RecoveryCache, or PreUpdateVaultV2 itself) remain protected.
	for _, forbidden := range []ct.Change{
		{ResourceChange: &ct.ResourceChange{Action: ct.ChangeActionRemove, ResourceType: aws.String("AWS::DynamoDB::Table"), LogicalResourceId: aws.String("Control")}},
		{ResourceChange: &ct.ResourceChange{Action: ct.ChangeActionRemove, ResourceType: aws.String("AWS::S3::Bucket"), LogicalResourceId: aws.String("RecoveryCache")}},
		{ResourceChange: &ct.ResourceChange{Action: ct.ChangeActionRemove, ResourceType: aws.String("AWS::Backup::BackupVault"), LogicalResourceId: aws.String("PreUpdateVaultV2ABC12345")}},
	} {
		if err := DataStoreChanges(LifecycleStack, []ct.Change{addVaultV2, forbidden}); err == nil {
			t.Fatalf("expected removing %s to remain refused even with PreUpdateVaultV2 Add", aws.ToString(forbidden.ResourceChange.LogicalResourceId))
		}
	}
}

func TestChangeParametersPreservesLegacyRecoveryKey(t *testing.T) {
	template := []byte(`{"Parameters":{"LegacyRecoveryKey":{"Type":"String","Default":"true"}}}`)
	// Existing .58/.59 stack without LegacyRecoveryKey omits it so CFN uses template default "true".
	got, err := changeParameters(template, nil, nil, "")
	if err != nil || len(got) != 0 {
		t.Fatalf("expected LegacyRecoveryKey omitted when absent from stack, got %+v %v", got, err)
	}
	// Stack that already has LegacyRecoveryKey (true or false) preserves it via UsePreviousValue.
	got, err = changeParameters(template, []ct.Parameter{{ParameterKey: aws.String("LegacyRecoveryKey"), ParameterValue: aws.String("false")}}, nil, "")
	if err != nil || len(got) != 1 || aws.ToString(got[0].ParameterKey) != "LegacyRecoveryKey" || !aws.ToBool(got[0].UsePreviousValue) {
		t.Fatalf("expected LegacyRecoveryKey UsePreviousValue=true, got %+v %v", got, err)
	}
}

// zipMigration is the operator's move on the harness: updating a stack gives
// its Function URLs new hosts.
func (h *harness) zipMigration() (ZipMigration, *[]string) {
	log := &[]string{}
	address := func(stack string, names ...string) {
		s := h.cloud.find(stack)
		for _, name := range names {
			s.Outputs = slices.DeleteFunc(s.Outputs, func(o ct.Output) bool { return aws.ToString(o.OutputKey) == name })
			s.Outputs = append(s.Outputs, ct.Output{OutputKey: aws.String(name), OutputValue: aws.String("https://zip-" + strings.ToLower(name) + ".test/")})
		}
	}
	h.cloud.onUpdated = func(stack string) {
		switch stack {
		case LifecycleStack:
			address(stack, "LifecycleUrl")
		case "MultiAgentReviewer":
			address(stack, "ManagementUrl", "WebhookUrl")
		}
	}
	for _, stack := range []string{LifecycleStack, "MultiAgentReviewer"} {
		h.cloud.planned[stack] = []ct.Change{{ResourceChange: &ct.ResourceChange{Action: ct.ChangeActionModify, Replacement: ct.ReplacementTrue, ResourceType: aws.String("AWS::Lambda::Url"), LogicalResourceId: aws.String("Url")}}}
	}
	h.cloud.onBackup = h.cloud.complete
	h.updater.NewAddresses, h.updater.Signals = true, nil
	record := func(entry string) func(context.Context) error {
		return func(context.Context) error { *log = append(*log, entry); return nil }
	}
	return ZipMigration{Updater: h.updater,
		Is:      func(c Candidate) bool { return c.BundleID == h.target.BundleID },
		Done:    func(context.Context) (bool, error) { return h.state().Binding.Installed == h.target.BundleID, nil },
		Target:  func(context.Context, State) (Candidate, error) { return h.target, nil },
		Prepare: func(ctx context.Context, _ State, _ Candidate) error { return record("prepare")(ctx) },
		Grant:   record("grant"), Revoke: record("revoke"), Cleanup: record("cleanup"),
		Replay: func(context.Context) (string, error) { return "replay", nil },
		Moved:  func(ctx context.Context, b Binding) error { return record("moved " + b.Origin)(ctx) },
		Sleep:  func(_ context.Context, d time.Duration) error { h.clock = h.clock.Add(d); return nil },
		Report: func(message string) {
			if strings.Contains(message, "https://") {
				*log = append(*log, message)
			}
		},
	}, log
}

func withInstalledAddresses(h *harness) {
	for stack, names := range map[string]map[string]string{LifecycleStack: {"LifecycleUrl": h.state().Binding.Origin}, "MultiAgentReviewer": {"ManagementUrl": h.state().Binding.ManagementOrigin, "WebhookUrl": h.state().Binding.WebhookOrigin}} {
		for name, value := range names {
			h.cloud.find(stack).Outputs = append(h.cloud.find(stack).Outputs, ct.Output{OutputKey: aws.String(name), OutputValue: aws.String(value + "/")})
		}
	}
	h.store.state.Binding.ReplayFunction = "replay"
}

func (h *harness) stackCalls() string {
	return strings.Join(slices.DeleteFunc(slices.Clone(h.cloud.calls), func(c string) bool {
		return !strings.HasPrefix(c, "plan ") && !strings.HasPrefix(c, "execute ")
	}), ", ")
}

func TestZipMigrationFinishesAndRecordsAddressesAfterEachInterruption(t *testing.T) {
	const all = "plan MultiAgentReviewerLifecycle, execute MultiAgentReviewerLifecycle, plan MultiAgentReviewer, execute MultiAgentReviewer, plan MarAssets, execute MarAssets"
	for _, c := range []struct {
		name      string
		interrupt func(*harness, *ZipMigration)
		repair    func(*harness, *ZipMigration)
		// after the interruption
		open       bool
		phase      string
		management string
	}{
		{name: "uninterrupted"},
		{"application rolls back", func(h *harness, _ *ZipMigration) {
			h.cloud.rollback, h.cloud.rolledBack = "MultiAgentReviewer", ct.StackStatusUpdateRollbackComplete
		}, func(h *harness, _ *ZipMigration) { h.cloud.rollback = "" }, true, "failed", "https://dashboard.test"},
		{"assets roll back", func(h *harness, _ *ZipMigration) {
			h.cloud.rollback, h.cloud.rolledBack = "MarAssets", ct.StackStatusUpdateRollbackComplete
		}, func(h *harness, _ *ZipMigration) { h.cloud.rollback = "" }, true, "failed", "https://zip-managementurl.test"},
		{"new addresses not saved", func(_ *harness, m *ZipMigration) {
			moved := m.Moved
			m.Moved = func(ctx context.Context, b Binding) error {
				if b.ManagementOrigin != "https://dashboard.test" {
					return errors.New("SSM unavailable")
				}
				return moved(ctx, b)
			}
		}, func(h *harness, m *ZipMigration) {
			fresh, _ := h.zipMigration()
			m.Moved = fresh.Moved
		}, false, "running", "https://dashboard.test"},
		{"new webhook unhealthy", func(h *harness, _ *ZipMigration) { h.cloud.unhealthy = "https://zip-webhookurl.test" },
			func(h *harness, _ *ZipMigration) { h.cloud.unhealthy = "" }, false, "checks_failed", "https://zip-managementurl.test"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			withInstalledAddresses(h)
			m, log := h.zipMigration()
			if c.interrupt != nil {
				c.interrupt(h, &m)
				if e := m.Run(context.Background()); e == nil {
					t.Fatal("interruption reported success")
				}
				if st := h.state(); st.AdmissionOpen != c.open || st.Operation.Phase != c.phase || st.Binding.ManagementOrigin != c.management || st.Binding.Origin != "https://zip-lifecycleurl.test" || st.Binding.Installed == h.target.BundleID || slices.Contains(*log, "cleanup") {
					t.Fatalf("after the interruption: open=%v %+v %+v %v", st.AdmissionOpen, st.Operation, st.Binding, *log)
				}
				// A stack that is still changing reads packages with it.
				if revoked := slices.Contains(*log, "revoke"); revoked != (c.phase != "running") {
					t.Fatalf("temporary permission after %s: %v", c.phase, *log)
				}
				if c.phase == "failed" {
					h.requireOperator(t)
				}
				c.repair(h, &m)
			}
			if e := m.Run(context.Background()); e != nil {
				t.Fatal(e)
			}
			st := h.state()
			b := st.Binding
			if !st.AdmissionOpen || !st.WritersOpen || st.Operation.Phase != "complete" || b.Installed != h.target.BundleID || b.ControllerDigest != h.target.ControllerDigest || b.Origin != "https://zip-lifecycleurl.test" || b.ManagementOrigin != "https://zip-managementurl.test" || b.WebhookOrigin != "https://zip-webhookurl.test" {
				t.Fatalf("after the move: %+v %+v", st.Operation, b)
			}
			if c.name == "uninterrupted" {
				if got := h.stackCalls(); got != all {
					t.Fatalf("stacks: %s", got)
				}
				// The GitHub App's addresses are printed once, when none is stale.
				l := *log
				if len(l) != 7 || strings.Join(slices.Concat(l[:4], l[5:]), ", ") != "grant, prepare, moved https://zip-lifecycleurl.test, moved https://zip-lifecycleurl.test, revoke, cleanup" {
					t.Fatalf("log: %q", l)
				}
				for _, address := range []string{"https://zip-managementurl.test\n", "https://zip-managementurl.test/auth/callback", "https://zip-lifecycleurl.test/auth/callback", "https://zip-managementurl.test/github/install/callback", "https://zip-webhookurl.test"} {
					if !strings.Contains(l[4], address) {
						t.Errorf("address %q is not in: %s", address, l[4])
					}
				}
			}
		})
	}
}

func (h *harness) requireOperator(t *testing.T) {
	t.Helper()
	page, before := h.page(nil), h.state()
	if body := h.get(t, page, "/"); strings.Contains(body, "Start update") || !strings.Contains(body, "migrate-lambdas-to-zip") {
		t.Fatal("update page did not direct the owner to finish the migration")
	}
	if w := h.post(t, page, "start", 1); w.Code != 409 || h.state().Revision != before.Revision {
		t.Fatalf("browser bypassed operator cleanup: %d %s", w.Code, w.Body.String())
	}
	if e := h.controller().Start(context.Background(), 1, Readiness(before, h.target), h.target); e == nil || !strings.Contains(e.Error(), "migrate-lambdas-to-zip") {
		t.Fatalf("controller did not require operator cleanup: %v", e)
	}
}

func TestZipMigrationRetriesACleanupAfterANewerReleaseIsPublished(t *testing.T) {
	h := newHarness(t)
	withInstalledAddresses(h)
	m, log := h.zipMigration()
	cleanup := m.Cleanup
	m.Cleanup = func(context.Context) error { return errors.New("throttled") }
	if e := m.Run(context.Background()); e == nil || h.state().Operation.Phase != "complete" {
		t.Fatalf("failed cleanup: %v %+v", e, h.state().Operation)
	}
	h.requireOperator(t)
	m.Cleanup = cleanup
	m.Target = func(context.Context, State) (Candidate, error) {
		return Candidate{}, errors.New("the next release needs another worker")
	}
	*log, h.cloud.calls = nil, nil
	done := m.Done
	m.Done = func(context.Context) (bool, error) { return true, errors.New("throttled") }
	if e := m.Run(context.Background()); e == nil || len(*log) != 0 {
		t.Fatalf("a move of unknown state was taken as finished: %v %v", e, *log)
	}
	m.Done = done
	if e := m.Run(context.Background()); e != nil || strings.Join(*log, ", ") != "revoke, cleanup" || h.stackCalls() != "" {
		t.Fatalf("cleanup retry: %v %v %s", e, *log, h.stackCalls())
	}
	if !strings.Contains(h.get(t, h.page(nil), "/"), "Start update") {
		t.Fatal("cleanup did not release the update page")
	}
}

func TestZipMigrationAndUpdatePageLeaveEachOthersUpdatesAlone(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	m, log := h.zipMigration()
	if e := m.Run(context.Background()); e == nil || len(*log) != 0 || len(h.cloud.calls) != 0 {
		t.Fatalf("took over the page's update: %v %v %v", e, *log, h.cloud.calls)
	}
	h.store.state.Operation.Execution = operatorExecution + "id-1"
	h.clock = h.clock.Add(time.Hour)
	if changed, e := h.controller().Launched(context.Background(), h.state()); changed || e != nil || h.state().Operation.Phase != "running" {
		t.Fatalf("the update page ended the operator's move: %v %v", changed, e)
	}
	// The page cannot finish the move's cleanup, so it must not retry its checks.
	h.store.state.Operation.Phase, h.store.state.Operation.Step = "checks_failed", "check"
	page, before := h.page(nil), h.state()
	if body := h.get(t, page, "/"); strings.Contains(body, "Run checks again") || !strings.Contains(body, "run the migrate-lambdas-to-zip command again") {
		t.Fatalf("the update page does not direct the owner to the command: %s", body)
	}
	launched := len(h.sfn.inputs)
	if w := h.post(t, page, "retry-checks", 1); w.Code != 409 || !strings.Contains(w.Body.String(), "migrate-lambdas-to-zip") || len(h.sfn.inputs) != launched || h.state().Revision != before.Revision {
		t.Fatalf("the update page retried the operator's checks: %d %s", w.Code, w.Body.String())
	}
}

// awsHTTP answers AWS API requests by "METHOD path" or, for CloudFormation
// and IAM, by "Action name". It keeps the last form sent for each action.
type awsHTTP struct {
	answers map[string]string
	deleted []string
	forms   map[string]url.Values
}

func (a *awsHTTP) RoundTrip(r *http.Request) (*http.Response, error) {
	key := r.Method + " " + r.URL.Path
	if strings.HasPrefix(r.URL.Host, "cloudformation.") || strings.HasPrefix(r.URL.Host, "iam.") {
		raw, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(raw))
		if a.forms == nil {
			a.forms = map[string]url.Values{}
		}
		a.forms[form.Get("Action")] = form
		key = form.Get("Action") + " " + form.Get("StackName") + form.Get("RoleName")
	}
	if name, ok := strings.CutPrefix(key, "DELETE /2015-03-31/functions/"); ok {
		a.deleted = append(a.deleted, name)
		return &http.Response{StatusCode: 204, Body: http.NoBody, Header: http.Header{}, Request: r}, nil
	}
	answer, ok := a.answers[key]
	if !ok {
		return nil, errors.New("unexpected request " + key)
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(answer)), Header: http.Header{}, Request: r}, nil
}

func (a *awsHTTP) client() *AWS {
	return NewAWS(aws.Config{Region: "us-east-1", HTTPClient: &http.Client{Transport: a}, Credentials: aws.AnonymousCredentials{}}, func(key string) string {
		return map[string]string{"MAR_DEPLOYMENT_ROLE": "arn:aws:iam::111122223333:role/deployment"}[key]
	})
}

func TestZipMigrationKeepsReleaseImagesThroughTheAssetsStack(t *testing.T) {
	template := func(policy, other string) string {
		return string(mustJSON(map[string]any{"Resources": map[string]any{"Bucket": map[string]any{"Type": "AWS::S3::Bucket", "Metadata": other},
			"Images": map[string]any{"Type": "AWS::ECR::Repository", "Properties": map[string]any{"LifecyclePolicy": map[string]any{"LifecyclePolicyText": policy}}}}}))
	}
	assets := &ct.Stack{StackName: aws.String("MarAssets"), StackId: aws.String("assets-id"), StackStatus: ct.StackStatusUpdateComplete, Parameters: []ct.Parameter{{ParameterKey: aws.String("ReleaseID"), ParameterValue: aws.String("old")}}}
	for installed, updates := range map[string]bool{"27 images": true, "untagged only": false} {
		transport := &awsHTTP{answers: map[string]string{
			"GetTemplate assets-id":    `<GetTemplateResponse><GetTemplateResult><TemplateBody><![CDATA[` + template(installed, "installed") + `]]></TemplateBody></GetTemplateResult></GetTemplateResponse>`,
			"UpdateStack assets-id":    `<UpdateStackResponse><UpdateStackResult/></UpdateStackResponse>`,
			"DescribeStacks assets-id": `<DescribeStacksResponse><DescribeStacksResult><Stacks><member><StackStatus>UPDATE_COMPLETE</StackStatus></member></Stacks></DescribeStacksResult></DescribeStacksResponse>`}}
		if e := transport.client().keepImages(context.Background(), assets, []byte(template("untagged only", "target"))); e != nil {
			t.Fatal(e)
		}
		form, updated := transport.forms["UpdateStack"]
		if updated != updates || updates && (form.Get("TemplateBody") != template("untagged only", "installed") || form.Get("Parameters.member.1.ParameterKey") != "ReleaseID" || form.Get("Parameters.member.1.UsePreviousValue") != "true") {
			t.Errorf("%s: %v", installed, form)
		}
	}
}

func TestZipMigrationTemporaryPermissionReadsOnlyLambdaPackages(t *testing.T) {
	transport := &awsHTTP{answers: map[string]string{
		"DescribeStacks MarAssets":    `<DescribeStacksResponse><DescribeStacksResult><Stacks><member><Outputs><member><OutputKey>Bucket</OutputKey><OutputValue>artifacts</OutputValue></member></Outputs></member></Stacks></DescribeStacksResult></DescribeStacksResponse>`,
		"PutRolePolicy deployment":    `<PutRolePolicyResponse/>`,
		"DeleteRolePolicy deployment": `<DeleteRolePolicyResponse/>`}}
	m := MigrateToZip(transport.client(), nil, "", nil, nil)
	if e := errors.Join(m.Grant(context.Background()), m.Revoke(context.Background())); e != nil {
		t.Fatal(e)
	}
	granted := transport.forms["PutRolePolicy"]
	if granted.Get("PolicyDocument") != `{"Statement":[{"Action":["s3:GetObject","s3:GetObjectVersion"],"Effect":"Allow","Resource":"arn:aws:s3:::artifacts/lambda-code/*"}],"Version":"2012-10-17"}` || granted.Get("PolicyName") == "" || granted.Get("PolicyName") != transport.forms["DeleteRolePolicy"].Get("PolicyName") {
		t.Fatalf("granted %v, removed %v", granted, transport.forms["DeleteRolePolicy"])
	}
}

func TestZipMigrationDeletesOnlyTheFunctionsItReplaced(t *testing.T) {
	const functions = `{"Functions":[
		{"FunctionName":"MultiAgentReviewer-Webhook","FunctionArn":"app-id","PackageType":"Image"},
		{"FunctionName":"MultiAgentReviewerLifecycle-Image","FunctionArn":"lifecycle-id","PackageType":"Image"},
		{"FunctionName":"MultiAgentReviewerLifecycle-Zip","FunctionArn":"lifecycle-id","PackageType":"Zip"},
		{"FunctionName":"MultiAgentReviewerSetup-StatusReporter","FunctionArn":"setup-id","PackageType":"Zip"},
		{"FunctionName":"MultiAgentReviewer-ByHand","FunctionArn":"untagged","PackageType":"Zip"},
		{"FunctionName":"Other-Image","FunctionArn":"app-id","PackageType":"Image"}]}`
	for _, c := range []struct {
		app, lifecycle string // the function each stack owns
		deleted        string
		moved          bool
	}{
		{"MultiAgentReviewer-Webhook", "MultiAgentReviewerLifecycle-Zip", "MultiAgentReviewerLifecycle-Image", false},
		{"replacement", "MultiAgentReviewerLifecycle-Zip", "MultiAgentReviewer-Webhook,MultiAgentReviewerLifecycle-Image", true},
	} {
		transport := &awsHTTP{answers: map[string]string{"GET /2015-03-31/functions": functions, "GET /2017-03-31/tags/untagged": `{}`}}
		for _, stack := range [][3]string{{"MultiAgentReviewer", "app-id", c.app}, {LifecycleStack, "lifecycle-id", c.lifecycle}, {"MultiAgentReviewerSetup", "setup-id"}} {
			transport.answers["DescribeStacks "+stack[0]] = `<DescribeStacksResponse><DescribeStacksResult><Stacks><member><StackId>` + stack[1] + `</StackId></member></Stacks></DescribeStacksResult></DescribeStacksResponse>`
			transport.answers["ListStackResources "+stack[1]] = `<ListStackResourcesResponse><ListStackResourcesResult><StackResourceSummaries><member><PhysicalResourceId>` + stack[2] + `</PhysicalResourceId></member></StackResourceSummaries></ListStackResourcesResult></ListStackResourcesResponse>`
			transport.answers["GET /2017-03-31/tags/"+stack[1]] = `{"Tags":{"aws:cloudformation:stack-id":"` + stack[1] + `"}}`
		}
		a := transport.client()
		moved, e := MigrateToZip(a, nil, "", nil, nil).Done(context.Background())
		if e != nil || moved != c.moved {
			t.Errorf("%+v: moved %v, error %v", c, moved, e)
		}
		e = a.deleteReplaced(context.Background(), func(string) {})
		if got := strings.Join(transport.deleted, ","); e != nil || got != c.deleted {
			t.Errorf("%+v: deleted %q, error %v", c, got, e)
		}
	}
}
