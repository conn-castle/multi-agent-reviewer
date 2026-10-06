package install

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sfntypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
)

// Boundaries of the opt-in live lifecycle test (lifecycle_live_test.go, build
// tag live). They stay in the default build so hermetic tests cover them.

const (
	liveLifecycleAccount = "333344445555"
	liveLifecycleBucket  = "marassets-artifacts82dd59a1-83bwr83nzjve"
	liveLifecycleTimeout = 35 * time.Minute
)

var (
	errLivePlanReady   = errors.New("live release plan validated; stopped before interruption")
	liveReleasePattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// liveRefusal is this test's refusal to stop unprepared work. Production
// reports a failed stop without its cause text, so callers find it with
// errors.As.
type liveRefusal struct{ reason, id string }

func (e liveRefusal) Error() string { return e.reason + "; refusing test interruption: " + e.id }

type liveLifecycleAudit struct {
	*releaseCloud
	mode, directory   string
	stopped, executed bool
	// expected holds the prepared execution ARNs; runs holds their run IDs,
	// which identify the ECS tasks those executions started.
	expected, runs map[string]bool
}

// liveLifecycleWorkflows and liveLifecycleTasks enforce the allowlist where
// production interruption stops work, so work that starts after the
// preflight (including hosted login tasks) is refused rather than stopped.
type liveLifecycleWorkflows struct {
	releaseWorkflows
	audit *liveLifecycleAudit
}

func (w liveLifecycleWorkflows) StopExecution(ctx context.Context, in *sfn.StopExecutionInput, opts ...func(*sfn.Options)) (*sfn.StopExecutionOutput, error) {
	if w.audit.mode != "apply" || !w.audit.expected[aws.ToString(in.ExecutionArn)] {
		return nil, liveRefusal{"unexpected active workflow", aws.ToString(in.ExecutionArn)}
	}
	return w.releaseWorkflows.StopExecution(ctx, in, opts...)
}

type liveLifecycleTasks struct {
	releaseTasks
	audit *liveLifecycleAudit
}

func (t liveLifecycleTasks) StopTask(ctx context.Context, in *ecs.StopTaskInput, opts ...func(*ecs.Options)) (*ecs.StopTaskOutput, error) {
	if err := t.audit.requireOwnedTask(ctx, aws.ToString(in.Task), aws.ToString(in.Cluster)); err != nil {
		return nil, err
	}
	return t.releaseTasks.StopTask(ctx, in, opts...)
}

// requireOwnedTask refuses a task that is still active but was not started by
// a prepared execution. The production lookup also confirms identity, cluster
// and status.
func (c *liveLifecycleAudit) requireOwnedTask(ctx context.Context, id, cluster string) error {
	task, err := c.task(ctx, id, cluster)
	if err != nil {
		return err
	}
	if aws.ToString(task.LastStatus) != "STOPPED" && (c.mode != "apply" || !c.runs[taskRun(*task)]) {
		return liveRefusal{"unverified task", id}
	}
	return nil
}

// taskRun returns the run ID of a review task's single cloud request, or ""
// for any task that does not carry exactly one. Stage tasks receive different
// cloudstage request types; each identifies its run by run_id.
func taskRun(task ecstypes.Task) string {
	if task.Overrides == nil {
		return ""
	}
	var requests []string
	for _, c := range task.Overrides.ContainerOverrides {
		for _, v := range c.Environment {
			if aws.ToString(v.Name) == cloudstage.RequestEnv {
				requests = append(requests, aws.ToString(v.Value))
			}
		}
	}
	var request struct {
		RunID string `json:"run_id"`
	}
	if len(requests) != 1 || json.Unmarshal([]byte(requests[0]), &request) != nil {
		return ""
	}
	return request.RunID
}

// admit records the prepared executions: each must be a unique, running,
// owned review whose input decodes as a review execution.
func (c *liveLifecycleAudit) admit(ctx context.Context, stack *cfntypes.Stack, ids []string) error {
	inventory, err := c.inventory(ctx, stack)
	if err != nil {
		return err
	}
	for _, id := range ids {
		machine := ""
		for _, review := range inventory.reviews {
			if executionBelongs(id, review) {
				machine = review
				break
			}
		}
		if machine == "" || c.expected[id] {
			return errors.New("expected execution identity is not a unique owned review")
		}
		execution, err := c.execution(ctx, id, machine)
		if err != nil {
			return err
		}
		if execution.Status != sfntypes.ExecutionStatusRunning {
			return errors.New("expected execution is not running")
		}
		request, err := cloudstage.DecodeExecutionInput([]byte(aws.ToString(execution.Input)))
		if err != nil {
			return fmt.Errorf("expected execution is not an identified review: %w", err)
		}
		c.expected[id] = true
		c.runs[request.RunID] = true
	}
	return nil
}

func (c *liveLifecycleAudit) save(name string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(c.directory, name), append(raw, '\n'), 0600)
}

func (c *liveLifecycleAudit) interruptWork(ctx context.Context, stack *cfntypes.Stack, target string, out io.Writer) error {
	inventory, err := c.inventory(ctx, stack)
	if err != nil {
		return err
	}
	if c.mode == "plan" {
		if err := c.save("plan-ready.json", map[string]any{"target": target, "stack_id": aws.ToString(stack.StackId), "baseline_release": releaseID(stack), "validated_at": time.Now().UTC(), "mutations_to_work": 0, "state_machines": len(inventory.machines)}); err != nil {
			return err
		}
		// updateStack keeps this unexecuted change set. Its name is derived from
		// the release and the unchanged stack, so apply mode resumes this exact
		// plan instead of creating another one.
		return errLivePlanReady
	}
	// This test may interrupt only the explicitly prepared disposable test runs.
	active := []string{}
	for _, machine := range inventory.machines {
		ids, err := c.executions(ctx, machine, sfntypes.ExecutionStatusRunning)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if !c.expected[id] {
				return liveRefusal{"unexpected active workflow", id}
			}
			active = append(active, id)
		}
	}
	if len(active) != len(c.expected) {
		return errors.New("expected test reviews are not all active; no complete live interruption proof")
	}
	// Production stops workflows before tasks, so refuse unverified tasks (such
	// as hosted logins) before any stop. The StopTask wrapper still refuses
	// tasks that start after this check.
	tasks, err := c.clusterTasks(ctx, inventory.cluster)
	if err != nil {
		return err
	}
	for _, id := range tasks {
		if err := c.requireOwnedTask(ctx, id, inventory.cluster); err != nil {
			return err
		}
	}
	if err := c.save("interruption-before.json", map[string]any{"at": time.Now().UTC(), "active": active, "tasks": tasks}); err != nil {
		return err
	}
	if err := c.releaseCloud.interruptWork(ctx, stack, target, out); err != nil {
		return err
	}
	c.stopped = true
	return c.save("interruption-confirmed.json", map[string]any{"at": time.Now().UTC(), "active_workflows_stopped": active, "target": target, "workflows_and_tasks_terminal": true})
}

func (c *liveLifecycleAudit) ExecuteChangeSet(ctx context.Context, in *cloudformation.ExecuteChangeSetInput, opts ...func(*cloudformation.Options)) (*cloudformation.ExecuteChangeSetOutput, error) {
	if c.mode != "apply" || !c.stopped {
		return nil, errors.New("test refuses update without completed production interruption")
	}
	if err := c.save("execute-start.json", map[string]any{"at": time.Now().UTC(), "change_set": aws.ToString(in.ChangeSetName)}); err != nil {
		return nil, err
	}
	out, err := c.updateAPI.ExecuteChangeSet(ctx, in, opts...)
	if err != nil {
		return nil, err
	}
	c.executed = true
	return out, nil
}

// reportInterruptions refuses plan, and an apply whose update this process
// did not interrupt and execute itself, such as a resumed change set.
func (c *liveLifecycleAudit) reportInterruptions(ctx context.Context, stack *cfntypes.Stack, out io.Writer) error {
	if c.mode != "repair" && (c.mode != "apply" || !c.stopped || !c.executed) {
		return errors.New("test refuses to report a release this process did not interrupt and execute")
	}
	return c.releaseCloud.reportInterruptions(ctx, stack, out)
}

// liveEvidenceDirectory confines evidence to an absolute run directory under
// an Agent Layer scratch directory.
func liveEvidenceDirectory(raw string) (string, error) {
	directory := filepath.Clean(raw)
	if !filepath.IsAbs(directory) || !strings.Contains(filepath.ToSlash(directory), "/.agent-layer/tmp/") {
		return "", errors.New("absolute scratch directory required")
	}
	return directory, nil
}

type liveBuild struct {
	Candidate       string            `json:"candidate"`
	Source          string            `json:"source"`
	TemplateURL     string            `json:"template_url"`
	Digests         map[string]string `json:"digests"`
	StackID         string            `json:"baseline_stack_id"`
	BaselineRelease string            `json:"baseline_release"`
}

// loadLiveBuild reads the launcher's build record. Every mode, including
// repair, requires a release candidate, its qualified source, every target
// image digest, and a versioned development template.
func loadLiveBuild(directory string) (liveBuild, error) {
	var build liveBuild
	raw, err := os.ReadFile(filepath.Join(directory, "build.json"))
	if err != nil {
		return build, err
	}
	if err = json.Unmarshal(raw, &build); err != nil {
		return build, err
	}
	if !liveReleasePattern.MatchString(build.Candidate) || !liveReleasePattern.MatchString(build.Source) || len(build.Digests) != len(Targets) {
		return build, errors.New("unrecognized candidate/source")
	}
	for _, target := range Targets {
		if !digestPattern.MatchString(build.Digests[target]) {
			return build, errors.New("invalid image digest")
		}
	}
	if _, _, err = liveTemplateObject(build.TemplateURL); err != nil {
		return build, err
	}
	return build, nil
}

// liveTemplateObject returns the S3 key and version of a versioned template
// in the development artifact bucket.
func liveTemplateObject(templateURL string) (key, version string, err error) {
	location, err := url.Parse(templateURL)
	if err != nil || location.Scheme != "https" || location.Host != liveLifecycleBucket+".s3.us-east-1.amazonaws.com" || !strings.HasPrefix(location.Path, "/development/") || location.Query().Get("versionId") == "" {
		return "", "", errors.New("unrecognized template location")
	}
	return strings.TrimPrefix(location.Path, "/"), location.Query().Get("versionId"), nil
}

type liveTemplateStore interface {
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

type liveTemplateSource interface {
	GetTemplate(context.Context, *cloudformation.GetTemplateInput, ...func(*cloudformation.Options)) (*cloudformation.GetTemplateOutput, error)
}

// requireUnchangedTemplate proves the versioned template is the installed
// one, so the qualification update changes only the release identity. CDK
// synthesizes release templates as JSON, so both sides decode as JSON.
func requireUnchangedTemplate(ctx context.Context, cf liveTemplateSource, store liveTemplateStore, stack *cfntypes.Stack, templateURL string) error {
	key, version, err := liveTemplateObject(templateURL)
	if err != nil {
		return err
	}
	object, err := store.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(liveLifecycleBucket), Key: aws.String(key), VersionId: aws.String(version), ExpectedBucketOwner: aws.String(liveLifecycleAccount)})
	if err != nil {
		return err
	}
	defer object.Body.Close()
	var candidate, installed any
	if err := json.NewDecoder(object.Body).Decode(&candidate); err != nil {
		return err
	}
	current, err := cf.GetTemplate(ctx, &cloudformation.GetTemplateInput{StackName: stack.StackId, TemplateStage: cfntypes.TemplateStageOriginal})
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(aws.ToString(current.TemplateBody)), &installed); err != nil {
		return err
	}
	if !reflect.DeepEqual(candidate, installed) {
		return errors.New("candidate template differs from the installed template")
	}
	return nil
}

// liveQualifyScript is scripts/qualify.mjs resolved from the package
// directory, where go test starts every test binary, before any test changes
// the working directory. Compiled paths are not used: -trimpath rewrites them.
var liveQualifyScript, _ = filepath.Abs(filepath.Join("..", "..", "scripts", "qualify.mjs"))

// requireLiveSource proves the test runs from the qualified candidate source.
func requireLiveSource(ctx context.Context, script, want string) error {
	var stderr bytes.Buffer
	command := exec.CommandContext(ctx, "node", script, "candidate")
	command.Stderr = &stderr
	source, err := command.Output()
	if err != nil {
		return fmt.Errorf("candidate source fingerprint failed: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	if got := strings.TrimSpace(string(source)); got != want {
		return fmt.Errorf("test source %s is not the qualified candidate source %s", got, want)
	}
	return nil
}

const liveTestRun = "abcdefghijklmnop"

// liveExecutionInput is a compact review workflow schedule.
func liveExecutionInput(run string) string {
	raw, _ := json.Marshal(cloudstage.PrepareRequest{RunID: run, Repository: "acme/widget", PullNumber: 3, Bucket: "mar-dev-bucket", NormalizationAttemptID: "aggregatenorm000",
		Providers: []cloudstage.ProviderWork{{Provider: "codex", ProviderAttemptID: "codexattempt0001"}}, StoredInput: &manifests.FixedObjectIdentity{SizeBytes: 100, SHA256: strings.Repeat("a", 64)}})
	return string(raw)
}

func liveTaskWith(request any, desired, last string) ecstypes.Task {
	raw, _ := json.Marshal(request)
	return ecstypes.Task{ClusterArn: aws.String(testCluster), DesiredStatus: aws.String(desired), LastStatus: aws.String(last), Overrides: &ecstypes.TaskOverride{ContainerOverrides: []ecstypes.ContainerOverride{{Name: aws.String("host"), Environment: []ecstypes.KeyValuePair{{Name: aws.String(cloudstage.RequestEnv), Value: aws.String(string(raw))}}}}}}
}

func addLiveTask(f *interruptionCloud, name string, task ecstypes.Task) string {
	id := strings.Replace(testCluster, ":cluster/", ":task/", 1) + "/" + name
	task.TaskArn = aws.String(id)
	f.tasks[id] = &task
	return id
}

// newLiveAudit wraps the AWS fake as the live test wraps AWS: one prepared
// review with its running task, plus a finished hosted login task.
func newLiveAudit(t *testing.T, mode string) (*liveLifecycleAudit, *interruptionCloud, string, string) {
	t.Helper()
	c, f := newInterruptionCloud(t)
	f.workflows = map[string]*sfn.DescribeExecutionOutput{}
	f.tasks = map[string]*ecstypes.Task{}
	f.addExecution(testReview, "prepared", sfntypes.ExecutionStatusRunning, "")
	execution := strings.Replace(testReview, ":stateMachine:", ":execution:", 1) + ":prepared"
	f.workflows[execution].Input = aws.String(liveExecutionInput(liveTestRun))
	task := addLiveTask(f, "prepared", liveTaskWith(cloudstage.ReviewRequest{RunID: liveTestRun, Bucket: "mar-dev-bucket", Provider: "codex", ProviderAttemptID: "attempt"}, "RUNNING", "RUNNING"))
	addLiveTask(f, "finished-login", liveTaskWith(cloudstage.AuthRequest{Provider: "codex", AttemptID: "attempt"}, "STOPPED", "STOPPED"))
	audit := &liveLifecycleAudit{releaseCloud: c, mode: mode, directory: t.TempDir(), expected: map[string]bool{}, runs: map[string]bool{}}
	c.workflows = liveLifecycleWorkflows{releaseWorkflows: c.workflows, audit: audit}
	c.tasks = liveLifecycleTasks{releaseTasks: c.tasks, audit: audit}
	return audit, f, execution, task
}

func liveStops(f *interruptionCloud) []string {
	var stops []string
	for _, event := range f.events {
		if strings.HasPrefix(event, "stop ") {
			stops = append(stops, event)
		}
	}
	return stops
}

func TestLiveLifecycleApplyInterruptsOnlyPreparedWork(t *testing.T) {
	ctx := context.Background()
	audit, f, execution, task := newLiveAudit(t, "apply")
	if err := audit.admit(ctx, f.stack, []string{execution}); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureStack(ctx, audit, updateInput(), "new", io.Discard); err != nil {
		t.Fatal(err)
	}
	if !audit.stopped || !audit.executed || f.executions != 1 {
		t.Fatalf("stopped=%v executed=%v executions=%d", audit.stopped, audit.executed, f.executions)
	}
	if stops := liveStops(f); !slices.Equal(stops, []string{"stop execution " + execution, "stop task " + task}) {
		t.Fatalf("stops=%v", stops)
	}
	for _, name := range []string{"interruption-before.json", "interruption-confirmed.json", "execute-start.json"} {
		if _, err := os.Stat(filepath.Join(audit.directory, name)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLiveLifecycleApplyRefusesUnverifiedWorkBeforeAnyStop(t *testing.T) {
	for _, test := range []struct {
		name, want string
		setup      func(*interruptionCloud)
	}{
		{"unexpected workflow", "unexpected active workflow", func(f *interruptionCloud) {
			f.addExecution("arn:aws:states:us-east-1:123456789012:stateMachine:CodexConnection", "login", sfntypes.ExecutionStatusRunning, "")
		}},
		{"hosted login task", "unverified task", func(f *interruptionCloud) {
			addLiveTask(f, "login", liveTaskWith(cloudstage.AuthRequest{Provider: "codex", AttemptID: "attempt"}, "RUNNING", "RUNNING"))
		}},
		{"stopping task from another run", "unverified task", func(f *interruptionCloud) {
			addLiveTask(f, "other", liveTaskWith(cloudstage.ReviewRequest{RunID: "otherrunidentity", Bucket: "mar-dev-bucket", Provider: "codex", ProviderAttemptID: "attempt"}, "STOPPED", "DEACTIVATING"))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			audit, f, execution, _ := newLiveAudit(t, "apply")
			if err := audit.admit(ctx, f.stack, []string{execution}); err != nil {
				t.Fatal(err)
			}
			test.setup(f)
			_, err := ensureStack(ctx, audit, updateInput(), "new", io.Discard)
			var refusal liveRefusal
			if !errors.As(err, &refusal) || refusal.reason != test.want {
				t.Fatalf("err=%v want refusal %q", err, test.want)
			}
			if stops := liveStops(f); len(stops) != 0 || f.executions != 0 || audit.executed {
				t.Fatalf("stopped or executed after refusal: stops=%v executions=%d", stops, f.executions)
			}
		})
	}
}

// A workflow that starts after the preflight is found during production's
// sweep, which may already have stopped prepared work listed before it.
func TestLiveLifecycleApplyRefusesWorkflowStartedAfterPreflight(t *testing.T) {
	for _, late := range []string{"aaa-late", "zzz-late"} { // listed before and after the prepared execution
		t.Run(late, func(t *testing.T) {
			ctx := context.Background()
			audit, f, execution, _ := newLiveAudit(t, "apply")
			if err := audit.admit(ctx, f.stack, []string{execution}); err != nil {
				t.Fatal(err)
			}
			f.late = late
			_, err := ensureStack(ctx, audit, updateInput(), "new", io.Discard)
			var refusal liveRefusal
			if !errors.As(err, &refusal) || refusal.reason != "unexpected active workflow" || refusal.id != strings.TrimSuffix(execution, "prepared")+late {
				t.Fatalf("err=%v want refusal of %s", err, late)
			}
			for _, stop := range liveStops(f) {
				if stop != "stop execution "+execution {
					t.Fatalf("stopped unprepared work: %v", liveStops(f))
				}
			}
			if f.executions != 0 || audit.executed {
				t.Fatalf("executed after refusal: executions=%d", f.executions)
			}
		})
	}
}

func TestLiveLifecycleTaskStopRefusesTaskStartedAfterPreflight(t *testing.T) {
	ctx := context.Background()
	audit, f, execution, _ := newLiveAudit(t, "apply")
	if err := audit.admit(ctx, f.stack, []string{execution}); err != nil {
		t.Fatal(err)
	}
	login := addLiveTask(f, "login", liveTaskWith(cloudstage.AuthRequest{Provider: "codex", AttemptID: "attempt"}, "RUNNING", "RUNNING"))
	_, err := audit.tasks.StopTask(ctx, &ecs.StopTaskInput{Cluster: aws.String(testCluster), Task: aws.String(login)})
	if !errors.As(err, &liveRefusal{}) || len(liveStops(f)) != 0 {
		t.Fatalf("late task stop: err=%v events=%v", err, f.events)
	}
}

func TestLiveLifecyclePlanAndUninterruptedApplyNeverMutateWork(t *testing.T) {
	ctx := context.Background()
	audit, f, _, _ := newLiveAudit(t, "plan")
	if _, err := ensureStack(ctx, audit, updateInput(), "new", io.Discard); !errors.Is(err, errLivePlanReady) {
		t.Fatalf("plan: %v", err)
	}
	if stops := liveStops(f); len(stops) != 0 || f.executions != 0 {
		t.Fatalf("plan stopped or executed: stops=%v executions=%d", stops, f.executions)
	}
	if _, err := os.Stat(filepath.Join(audit.directory, "plan-ready.json")); err != nil {
		t.Fatal(err)
	}
	audit.mode = "apply"
	if _, err := audit.ExecuteChangeSet(ctx, &cloudformation.ExecuteChangeSetInput{}); err == nil || f.executions != 0 {
		t.Fatal("executed without interruption")
	}
	if err := audit.reportInterruptions(ctx, f.stack, io.Discard); err == nil {
		t.Fatal("reported a release this process did not interrupt and execute")
	}
}

func TestLiveLifecycleRejectedExecuteIsNotRecordedAsExecuted(t *testing.T) {
	ctx := context.Background()
	audit, f, execution, _ := newLiveAudit(t, "apply")
	if err := audit.admit(ctx, f.stack, []string{execution}); err != nil {
		t.Fatal(err)
	}
	f.executeErr = errors.New("change set rejected")
	if _, err := ensureStack(ctx, audit, updateInput(), "new", io.Discard); err == nil {
		t.Fatal("rejected execute succeeded")
	}
	if !audit.stopped || audit.executed || f.executions != 1 {
		t.Fatalf("stopped=%v executed=%v executions=%d", audit.stopped, audit.executed, f.executions)
	}
	if err := audit.reportInterruptions(ctx, f.stack, io.Discard); err == nil {
		t.Fatal("reported a release whose update AWS rejected")
	}
}

func TestLiveLifecycleAdmitsOnlyRunningOwnedReviews(t *testing.T) {
	for _, test := range []struct {
		name  string
		setup func(*interruptionCloud, string) []string
	}{
		{"not a review workflow", func(*interruptionCloud, string) []string {
			return []string{"arn:aws:states:us-east-1:123456789012:execution:FixtureMachine:prepared"}
		}},
		{"duplicate", func(_ *interruptionCloud, id string) []string { return []string{id, id} }},
		{"not running", func(f *interruptionCloud, id string) []string {
			f.workflows[id].Status = sfntypes.ExecutionStatusSucceeded
			return []string{id}
		}},
		{"unidentified input", func(f *interruptionCloud, id string) []string {
			f.workflows[id].Input = aws.String(`{"run_id":"abcdefghijklmnop"}`)
			return []string{id}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			audit, f, execution, _ := newLiveAudit(t, "apply")
			if err := audit.admit(context.Background(), f.stack, test.setup(f, execution)); err == nil {
				t.Fatal("admitted")
			}
		})
	}
}

func TestLiveLifecycleTaskRunReadsEveryStageRequest(t *testing.T) {
	for name, request := range map[string]any{
		"prepare":   cloudstage.PrepareRequest{RunID: liveTestRun},
		"review":    cloudstage.ReviewRequest{RunID: liveTestRun},
		"extract":   cloudstage.ExtractRequest{RunID: liveTestRun},
		"normalize": cloudstage.NormalizeRequest{RunID: liveTestRun},
		"finalize":  cloudstage.FinalizeRequest{RunID: liveTestRun},
	} {
		if got := taskRun(liveTaskWith(request, "RUNNING", "RUNNING")); got != liveTestRun {
			t.Errorf("%s: run=%q", name, got)
		}
	}
	login := liveTaskWith(cloudstage.AuthRequest{Provider: "codex"}, "RUNNING", "RUNNING")
	twice := liveTaskWith(cloudstage.ReviewRequest{RunID: liveTestRun}, "RUNNING", "RUNNING")
	twice.Overrides.ContainerOverrides = append(twice.Overrides.ContainerOverrides, twice.Overrides.ContainerOverrides[0])
	for name, task := range map[string]ecstypes.Task{"login": login, "two requests": twice, "no overrides": {}} {
		if got := taskRun(task); got != "" {
			t.Errorf("%s: run=%q", name, got)
		}
	}
}

func TestLiveEvidenceDirectoryIsConfinedToScratch(t *testing.T) {
	if got, err := liveEvidenceDirectory("/work/.agent-layer/tmp/run/"); err != nil || got != "/work/.agent-layer/tmp/run" {
		t.Fatalf("got=%q err=%v", got, err)
	}
	for _, raw := range []string{"", ".agent-layer/tmp/run", "/work/.agent-layer/tmp", "/work/.agent-layer/tmp/run/../../../etc", "/work/other/run"} {
		if got, err := liveEvidenceDirectory(raw); err == nil {
			t.Errorf("%q accepted as %q", raw, got)
		}
	}
}

func TestLiveBuildRequiresCandidateDigestsAndVersionedTemplate(t *testing.T) {
	valid := liveBuild{Candidate: strings.Repeat("a", 64), Source: strings.Repeat("b", 64), TemplateURL: "https://" + liveLifecycleBucket + ".s3.us-east-1.amazonaws.com/development/app.json?versionId=v1", Digests: map[string]string{}}
	for _, target := range Targets {
		valid.Digests[target] = "sha256:" + strings.Repeat("c", 64)
	}
	load := func(build liveBuild) error {
		directory := t.TempDir()
		raw, _ := json.Marshal(build)
		if err := os.WriteFile(filepath.Join(directory, "build.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
		_, err := loadLiveBuild(directory)
		return err
	}
	if err := load(valid); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*liveBuild){
		"candidate":           func(b *liveBuild) { b.Candidate = "latest" },
		"source":              func(b *liveBuild) { b.Source = "" },
		"digest":              func(b *liveBuild) { b.Digests["codex"] = "latest" },
		"plain http":          func(b *liveBuild) { b.TemplateURL = strings.Replace(b.TemplateURL, "https:", "http:", 1) },
		"foreign bucket":      func(b *liveBuild) { b.TemplateURL = strings.Replace(b.TemplateURL, liveLifecycleBucket, "other", 1) },
		"unversioned":         func(b *liveBuild) { b.TemplateURL = strings.Split(b.TemplateURL, "?")[0] },
		"outside development": func(b *liveBuild) { b.TemplateURL = strings.Replace(b.TemplateURL, "/development/", "/release/", 1) },
	} {
		build := valid
		build.Digests = maps.Clone(valid.Digests)
		edit(&build)
		if err := load(build); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

type liveTemplateFake struct {
	candidate, installed string
	object               *s3.GetObjectInput
}

func (f *liveTemplateFake) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	f.object = in
	return &s3.GetObjectOutput{Body: io.NopCloser(strings.NewReader(f.candidate))}, nil
}

func (f *liveTemplateFake) GetTemplate(context.Context, *cloudformation.GetTemplateInput, ...func(*cloudformation.Options)) (*cloudformation.GetTemplateOutput, error) {
	return &cloudformation.GetTemplateOutput{TemplateBody: aws.String(f.installed)}, nil
}

func TestLiveTemplateMustMatchInstalledTemplate(t *testing.T) {
	location := "https://" + liveLifecycleBucket + ".s3.us-east-1.amazonaws.com/development/app.json?versionId=v1"
	stack := &cfntypes.Stack{StackId: aws.String("stack-identity")}
	same := &liveTemplateFake{candidate: `{"Resources": {"A": {"Type": "X"}}, "Parameters": {}}`, installed: `{"Parameters":{},"Resources":{"A":{"Type":"X"}}}`}
	if err := requireUnchangedTemplate(context.Background(), same, same, stack, location); err != nil {
		t.Fatal(err)
	}
	if o := same.object; aws.ToString(o.Bucket) != liveLifecycleBucket || aws.ToString(o.Key) != "development/app.json" || aws.ToString(o.VersionId) != "v1" || aws.ToString(o.ExpectedBucketOwner) != liveLifecycleAccount {
		t.Fatalf("unexpected object request: %+v", o)
	}
	changed := &liveTemplateFake{candidate: `{"Resources":{"A":{"Type":"Y"}}}`, installed: `{"Resources":{"A":{"Type":"X"}}}`}
	if err := requireUnchangedTemplate(context.Background(), changed, changed, stack, location); err == nil {
		t.Fatal("changed template accepted")
	}
}

func TestLiveQualifyScriptIsFoundFromAnyWorkingDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	if info, err := os.Stat(liveQualifyScript); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("qualification script %q: %v", liveQualifyScript, err)
	}
}

// The candidate command itself is covered by scripts/qualify.test.mjs; these
// stand-ins keep Git and repository hashing out of the default suite.
func TestLiveSourceNamesBothFingerprintsAndScriptFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	script := func(body string) string {
		path := filepath.Join(t.TempDir(), "qualify.mjs")
		if err := os.WriteFile(path, []byte("if (process.argv[2] !== 'candidate') process.exit(2);\n"+body), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	got, want := strings.Repeat("1", 64), strings.Repeat("0", 64)
	if err := requireLiveSource(ctx, script("console.log('"+want+"');\n"), want); err != nil {
		t.Fatalf("matching source: %v", err)
	}
	if err := requireLiveSource(ctx, script("console.log('"+got+"');\n"), want); err == nil || err.Error() != "test source "+got+" is not the qualified candidate source "+want {
		t.Fatalf("mismatch error: %v", err)
	}
	if err := requireLiveSource(ctx, script("console.error('candidate_unidentified: Cannot identify candidate files'); process.exit(1);\n"), want); err == nil || !strings.Contains(err.Error(), "candidate_unidentified: Cannot identify candidate files") {
		t.Fatalf("failure error: %v", err)
	}
}
