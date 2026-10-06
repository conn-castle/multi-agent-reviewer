package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sfntypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
)

const (
	liveLifecycleAccount = "333344445555"
	liveLifecycleBucket  = "marassets-artifacts82dd59a1-83bwr83nzjve"
	liveLifecycleTimeout = 35 * time.Minute
)

var (
	errLivePlanReady   = errors.New("live release plan validated; stopped before interruption")
	liveReleasePattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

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
		return nil, fmt.Errorf("unexpected active workflow; refusing test interruption: %s", aws.ToString(in.ExecutionArn))
	}
	return w.releaseWorkflows.StopExecution(ctx, in, opts...)
}

type liveLifecycleTasks struct {
	releaseTasks
	audit *liveLifecycleAudit
}

func (t liveLifecycleTasks) StopTask(ctx context.Context, in *ecs.StopTaskInput, opts ...func(*ecs.Options)) (*ecs.StopTaskOutput, error) {
	refuse := fmt.Errorf("unverified task; refusing test interruption: %s", aws.ToString(in.Task))
	if t.audit.mode != "apply" {
		return nil, refuse
	}
	described, err := t.DescribeTasks(ctx, &ecs.DescribeTasksInput{Cluster: in.Cluster, Tasks: []string{aws.ToString(in.Task)}})
	if err != nil {
		return nil, err
	}
	if described == nil || len(described.Failures) != 0 || len(described.Tasks) != 1 || aws.ToString(described.Tasks[0].TaskArn) != aws.ToString(in.Task) || !t.audit.runs[taskRun(described.Tasks[0])] {
		return nil, refuse
	}
	return t.releaseTasks.StopTask(ctx, in, opts...)
}

// taskRun returns the run ID of a review task's single cloud request, or ""
// for any task that does not carry exactly one.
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
				return fmt.Errorf("unexpected active workflow; refusing test interruption: %s", id)
			}
			active = append(active, id)
		}
	}
	if len(active) != len(c.expected) {
		return errors.New("expected test reviews are not all active; no complete live interruption proof")
	}
	if err := c.save("interruption-before.json", map[string]any{"at": time.Now().UTC(), "active": active}); err != nil {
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
	c.executed = true
	return c.updateAPI.ExecuteChangeSet(ctx, in, opts...)
}

// reportInterruptions refuses plan, and an apply whose update this process
// did not interrupt and execute itself, such as a resumed change set.
func (c *liveLifecycleAudit) reportInterruptions(ctx context.Context, stack *cfntypes.Stack, out io.Writer) error {
	if c.mode != "repair" && (c.mode != "apply" || !c.stopped || !c.executed) {
		return errors.New("test refuses to report a release this process did not interrupt and execute")
	}
	return c.releaseCloud.reportInterruptions(ctx, stack, out)
}

// requireUnchangedTemplate proves the versioned template is the installed
// one, so the qualification update changes only the release identity.
func requireUnchangedTemplate(ctx context.Context, cf *cloudformation.Client, store *s3.Client, stack *cfntypes.Stack, templateURL string) error {
	location, err := url.Parse(templateURL)
	if err != nil || location.Scheme != "https" || location.Host != liveLifecycleBucket+".s3.us-east-1.amazonaws.com" || !strings.HasPrefix(location.Path, "/development/") || location.Query().Get("versionId") == "" {
		return errors.New("unrecognized template location")
	}
	object, err := store.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(liveLifecycleBucket), Key: aws.String(strings.TrimPrefix(location.Path, "/")), VersionId: aws.String(location.Query().Get("versionId")), ExpectedBucketOwner: aws.String(liveLifecycleAccount)})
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

// TestLiveReleaseLifecycle exercises production planning, interruption and Check
// reporting. It is opt-in, restricted to the development account, and driven by
// example-integration-tests/qualification/live.py. Packaged installation is separate.
func TestLiveReleaseLifecycle(t *testing.T) {
	mode := os.Getenv("MAR_LIFECYCLE_MODE")
	if mode == "" {
		t.Skip("explicit guarded live mode required")
	}
	if mode != "plan" && mode != "apply" && mode != "repair" {
		t.Fatal("invalid mode")
	}
	// A go test timeout panic after ExecuteChangeSet would skip Check reporting.
	if deadline, ok := t.Deadline(); ok && time.Until(deadline) < liveLifecycleTimeout+time.Minute {
		t.Fatal("live lifecycle qualification requires go test -timeout=40m")
	}
	directory := filepath.Clean(os.Getenv("MAR_LIFECYCLE_EVIDENCE_DIR"))
	if !filepath.IsAbs(directory) || !strings.Contains(filepath.ToSlash(directory), "/.agent-layer/tmp/") {
		t.Fatal("absolute scratch directory required")
	}
	raw, err := os.ReadFile(filepath.Join(directory, "build.json"))
	if err != nil {
		t.Fatal(err)
	}
	var build struct {
		Candidate       string            `json:"candidate"`
		Source          string            `json:"source"`
		TemplateURL     string            `json:"template_url"`
		Digests         map[string]string `json:"digests"`
		StackID         string            `json:"baseline_stack_id"`
		BaselineRelease string            `json:"baseline_release"`
	}
	if err = json.Unmarshal(raw, &build); err != nil {
		t.Fatal(err)
	}
	if !liveReleasePattern.MatchString(build.Candidate) || !liveReleasePattern.MatchString(build.Source) || len(build.Digests) != len(Targets) {
		t.Fatal("unrecognized candidate/template")
	}
	for _, target := range Targets {
		if !digestPattern.MatchString(build.Digests[target]) {
			t.Fatal("invalid image digest")
		}
	}
	// The release under test must be the qualified source this test runs from.
	source, err := exec.Command("node", "../../scripts/qualify.mjs", "candidate").Output()
	if err != nil || strings.TrimSpace(string(source)) != build.Source {
		t.Fatalf("test source is not the qualified candidate source: %v", err)
	}
	if os.Getenv("AWS_REGION") != "us-east-1" {
		t.Fatal("live lifecycle qualification is restricted to us-east-1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), liveLifecycleTimeout)
	defer cancel()
	cfg, err := AWSConfig(ctx, Options{Account: liveLifecycleAccount, Region: "us-east-1", Profile: os.Getenv("AWS_PROFILE")})
	if err != nil {
		t.Fatal(err)
	}
	cf := cloudformation.NewFromConfig(cfg)
	base := &releaseCloud{updateAPI: cf, resources: cf, workflows: sfn.NewFromConfig(cfg), tasks: ecs.NewFromConfig(cfg), reporter: lambda.NewFromConfig(cfg)}
	audit := &liveLifecycleAudit{releaseCloud: base, mode: mode, directory: directory, expected: map[string]bool{}, runs: map[string]bool{}}
	base.workflows = liveLifecycleWorkflows{releaseWorkflows: base.workflows, audit: audit}
	base.tasks = liveLifecycleTasks{releaseTasks: base.tasks, audit: audit}
	stack, err := findStack(ctx, cf, "MultiAgentReviewer")
	if err != nil || stack == nil {
		t.Fatalf("owned stack unavailable: %v", err)
	}
	if aws.ToString(stack.StackId) != build.StackID || stack.StackStatus != cfntypes.StackStatusUpdateComplete {
		t.Fatal("baseline stack identity/status changed")
	}
	input := &cloudformation.CreateStackInput{StackName: aws.String("MultiAgentReviewer")}
	if mode != "repair" {
		// An installed candidate would skip interruption and execution and only
		// replay reports, which proves nothing about the release lifecycle.
		if releaseID(stack) != build.BaselineRelease || build.BaselineRelease == build.Candidate {
			t.Fatal("baseline release changed or already equals the candidate")
		}
		current := map[string]string{}
		for _, parameter := range stack.Parameters {
			current[aws.ToString(parameter.ParameterKey)] = aws.ToString(parameter.ParameterValue)
		}
		for _, target := range Targets {
			if current[digestParameter(target)] != build.Digests[target] {
				t.Fatal("candidate images differ from the installed images")
			}
			input.Parameters = append(input.Parameters, cfntypes.Parameter{ParameterKey: aws.String(digestParameter(target)), ParameterValue: aws.String(build.Digests[target])})
		}
		if err := requireUnchangedTemplate(ctx, cf, s3.NewFromConfig(cfg), stack, build.TemplateURL); err != nil {
			t.Fatal(err)
		}
		input.TemplateURL = aws.String(build.TemplateURL)
		input.Capabilities = []cfntypes.Capability{cfntypes.CapabilityCapabilityIam}
	}
	if mode == "apply" {
		raw, err := os.ReadFile(filepath.Join(directory, "expected-interruptions.json"))
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		if err = json.Unmarshal(raw, &ids); err != nil || len(ids) == 0 {
			t.Fatal("explicit owned test execution list required")
		}
		inventory, err := audit.inventory(ctx, stack)
		if err != nil {
			t.Fatal(err)
		}
		// Confirm every prepared review is running before any change set exists.
		for _, id := range ids {
			machine := ""
			for _, review := range inventory.reviews {
				if executionBelongs(id, review) {
					machine = review
				}
			}
			if machine == "" || audit.expected[id] {
				t.Fatal("expected execution identity is not a unique owned review")
			}
			execution, err := audit.execution(ctx, id, machine)
			if err != nil {
				t.Fatal(err)
			}
			var request struct {
				RunID string `json:"run_id"`
			}
			if execution.Status != sfntypes.ExecutionStatusRunning || json.Unmarshal([]byte(aws.ToString(execution.Input)), &request) != nil || request.RunID == "" {
				t.Fatal("expected execution is not a running identified review")
			}
			audit.expected[id] = true
			audit.runs[request.RunID] = true
		}
		// CLI freshness is required by the outer launcher.
	} else if mode == "repair" && releaseID(stack) != build.Candidate {
		t.Fatal("requested release is not installed")
	}
	outputs, err := ensureStack(ctx, audit, input, build.Candidate, os.Stdout)
	if mode == "plan" {
		if !errors.Is(err, errLivePlanReady) {
			t.Fatalf("plan was not safely prepared: %v", err)
		}
		t.Log("production plan checks passed; no work stopped or update executed")
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if mode == "apply" && (!audit.stopped || !audit.executed) {
		t.Fatal("apply completed without this process interrupting work and executing the update")
	}
	if err := audit.save(mode+"-complete.json", map[string]any{"at": time.Now().UTC(), "target": build.Candidate, "outputs": outputs, "production_boundary": "ensureStack"}); err != nil {
		t.Fatal(err)
	}
}
