package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sfntypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/release"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
	"github.com/conn-castle/multi-agent-reviewer/internal/statusqueue"
)

// releaseLifecycle is required for existing application stacks. Asset updates
// and fresh creates do not interrupt work or replay reports.
type releaseLifecycle interface {
	interruptWork(context.Context, *cfntypes.Stack, string, io.Writer) error
	reportInterruptions(context.Context, *cfntypes.Stack, io.Writer) error
}
type stackResources interface {
	ListStackResources(context.Context, *cloudformation.ListStackResourcesInput, ...func(*cloudformation.Options)) (*cloudformation.ListStackResourcesOutput, error)
}
type releaseWorkflows interface {
	ListExecutions(context.Context, *sfn.ListExecutionsInput, ...func(*sfn.Options)) (*sfn.ListExecutionsOutput, error)
	DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error)
	StopExecution(context.Context, *sfn.StopExecutionInput, ...func(*sfn.Options)) (*sfn.StopExecutionOutput, error)
}
type releaseTasks interface {
	ListTasks(context.Context, *ecs.ListTasksInput, ...func(*ecs.Options)) (*ecs.ListTasksOutput, error)
	DescribeTasks(context.Context, *ecs.DescribeTasksInput, ...func(*ecs.Options)) (*ecs.DescribeTasksOutput, error)
	StopTask(context.Context, *ecs.StopTaskInput, ...func(*ecs.Options)) (*ecs.StopTaskOutput, error)
}
type releaseCloud struct {
	updateAPI
	resources stackResources
	workflows releaseWorkflows
	tasks     releaseTasks
	sender    statusqueue.Sender
	receipts  statusqueue.Store
	// Only a local optimization for listings that lag. Recovery across installer
	// invocations uses canonical ABORTED execution markers, never a new ledger.
	stoppedReviews map[string]bool
}
type releaseInventory struct {
	machines, reviews          []string
	cluster, reporter          string
	queueURL, queueARN, bucket string
}

var releasePollInterval = 5 * time.Second

const releaseStopTimeout = 20 * time.Minute

var logicalSuffix = regexp.MustCompile(`^[A-F0-9]{8}$`)

func logicalResource(id, construct string) bool {
	return strings.HasPrefix(id, construct) && logicalSuffix.MatchString(strings.TrimPrefix(id, construct))
}

func inventoryFailure() error {
	return fail("release_inventory_invalid", "release interruption requires the complete owned inventory: all known workflows, one dedicated cluster, the Check reporter, and its owned FIFO queue; inspect stack resources (reserved installations require the documented controlled rebuild)", nil)
}

func (c *releaseCloud) inventory(ctx context.Context, stack *cfntypes.Stack) (releaseInventory, error) {
	var result releaseInventory
	if err := checkStack(stack, releaseID(stack)); err != nil {
		return result, err
	}
	owner, err := arn.Parse(aws.ToString(stack.StackId))
	if err != nil || owner.Service != "cloudformation" || owner.Partition != "aws" || owner.Region == "" || !accountPattern.MatchString(owner.AccountID) || !strings.HasPrefix(owner.Resource, "stack/MultiAgentReviewer/") || aws.ToString(stack.StackName) != "MultiAgentReviewer" {
		return result, inventoryFailure()
	}
	// Logical IDs come from the established CDK construct paths. Never select
	// resources by account-wide name/prefix searches or by template input alone.
	expected := map[string]bool{"ModelCatalogMachine": false, "ReviewMachine": false, "FixtureMachine": false, "ResumeCanaryMachine": false, "CodexConnection": false, "ClaudeConnection": false, "AntigravityConnection": false, "GrokConnection": false, "MuseConnection": false}
	seenPhysical := map[string]bool{}
	seenTokens := map[string]bool{}
	var token *string
	for {
		page, err := c.resources.ListStackResources(ctx, &cloudformation.ListStackResourcesInput{StackName: stack.StackId, NextToken: token})
		if err != nil {
			return result, awsFailure(ctx, "release_inventory_failed", "list owned release resources", "CloudFormation", "ListStackResources", "MultiAgentReviewer", err)
		}
		if page == nil {
			return result, inventoryFailure()
		}
		for _, resource := range page.StackResourceSummaries {
			kind, logical, physical := aws.ToString(resource.ResourceType), aws.ToString(resource.LogicalResourceId), aws.ToString(resource.PhysicalResourceId)
			selected, service, prefix := "", "", ""
			if kind == "AWS::SQS::Queue" && logicalResource(logical, "ReviewStatusQueue") {
				parsed, err := url.Parse(physical)
				if result.queueURL != "" || err != nil || parsed.Scheme != "https" || parsed.Host != "sqs."+owner.Region+".amazonaws.com" || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.User != nil || parsed.RawPath != "" {
					return result, inventoryFailure()
				}
				parts := strings.Split(strings.TrimPrefix(parsed.Path, "/"), "/")
				if len(parts) != 2 || parts[0] != owner.AccountID || !strings.HasSuffix(parts[1], ".fifo") || !safeName(parts[1], 80) || (resource.ResourceStatus != cfntypes.ResourceStatusCreateComplete && resource.ResourceStatus != cfntypes.ResourceStatusUpdateComplete && resource.ResourceStatus != cfntypes.ResourceStatusUpdateRollbackComplete) {
					return result, inventoryFailure()
				}
				result.queueURL = physical
				result.queueARN = fmt.Sprintf("arn:aws:sqs:%s:%s:%s", owner.Region, owner.AccountID, parts[1])
				continue
			}
			switch kind {
			case "AWS::StepFunctions::StateMachine":
				for name := range expected {
					if logicalResource(logical, name) {
						selected = name
					}
				}
				if selected == "" || expected[selected] {
					return result, inventoryFailure()
				}
				service, prefix = "states", "stateMachine:"
			case "AWS::ECS::Cluster":
				if !logicalResource(logical, "Cluster") || result.cluster != "" {
					return result, inventoryFailure()
				}
				selected, service, prefix = "Cluster", "ecs", "cluster/"
			case "AWS::Lambda::Function":
				if !logicalResource(logical, "ReviewStatus") {
					continue
				}
				if result.reporter != "" {
					return result, inventoryFailure()
				}
				selected, service, prefix = "ReviewStatus", "lambda", "function:"
			default:
				continue
			}
			if physical == "" || (resource.ResourceStatus != cfntypes.ResourceStatusCreateComplete && resource.ResourceStatus != cfntypes.ResourceStatusUpdateComplete && resource.ResourceStatus != cfntypes.ResourceStatusUpdateRollbackComplete) {
				return result, inventoryFailure()
			}
			// CloudFormation returns names for clusters/functions, ARNs for workflows.
			if !strings.HasPrefix(physical, "arn:") && service != "states" {
				if !safeName(physical, 255) || strings.ContainsAny(physical, ":/.") {
					return result, inventoryFailure()
				}
				physical = fmt.Sprintf("arn:aws:%s:%s:%s:%s%s", service, owner.Region, owner.AccountID, prefix, physical)
			}
			parsed, err := arn.Parse(physical)
			if err != nil || parsed.Partition != owner.Partition || parsed.Region != owner.Region || parsed.AccountID != owner.AccountID || parsed.Service != service || !strings.HasPrefix(parsed.Resource, prefix) || !safeName(strings.TrimPrefix(parsed.Resource, prefix), 255) || strings.ContainsAny(strings.TrimPrefix(parsed.Resource, prefix), ":/") || seenPhysical[physical] {
				return result, inventoryFailure()
			}
			seenPhysical[physical] = true
			switch selected {
			case "Cluster":
				result.cluster = physical
			case "ReviewStatus":
				result.reporter = physical
			default:
				expected[selected] = true
				result.machines = append(result.machines, physical)
				if selected == "ReviewMachine" || selected == "ResumeCanaryMachine" {
					result.reviews = append(result.reviews, physical)
				}
			}
		}
		if aws.ToString(page.NextToken) == "" {
			break
		}
		if seenTokens[*page.NextToken] {
			return result, inventoryFailure()
		}
		seenTokens[*page.NextToken] = true
		token = page.NextToken
	}
	for name, found := range expected {
		if !found && name != "MuseConnection" && name != "ResumeCanaryMachine" && name != "ModelCatalogMachine" {
			return result, inventoryFailure()
		}
	}
	if result.cluster == "" || result.reporter == "" || result.queueURL == "" {
		return result, inventoryFailure()
	}
	sort.Strings(result.machines)
	sort.Strings(result.reviews)
	return result, nil
}

func executionBelongs(execution, machine string) bool {
	prefix := strings.Replace(machine, ":stateMachine:", ":execution:", 1) + ":"
	name := strings.TrimPrefix(execution, prefix)
	return strings.HasPrefix(execution, prefix) && safeName(name, 80) && !strings.ContainsAny(name, ":/")
}

func (c *releaseCloud) executions(ctx context.Context, machine string, status sfntypes.ExecutionStatus) ([]string, error) {
	var result []string
	var token *string
	seen := map[string]bool{}
	for {
		page, err := c.workflows.ListExecutions(ctx, &sfn.ListExecutionsInput{StateMachineArn: aws.String(machine), StatusFilter: status, NextToken: token, MaxResults: 1000})
		if err != nil {
			return nil, awsFailure(ctx, "release_execution_list_failed", "list release executions; keep new starts paused and rerun", "StepFunctions", "ListExecutions", machine, err)
		}
		if page == nil {
			return nil, fail("release_execution_list_invalid", "AWS returned no execution list; no update executed", nil)
		}
		for _, execution := range page.Executions {
			id := aws.ToString(execution.ExecutionArn)
			if !executionBelongs(id, machine) || aws.ToString(execution.StateMachineArn) != machine || execution.Status != status {
				return nil, fail("release_execution_list_invalid", "AWS returned an unexpected execution identity/status", nil)
			}
			result = append(result, id)
		}
		if aws.ToString(page.NextToken) == "" {
			return result, nil
		}
		if seen[*page.NextToken] {
			return nil, fail("release_execution_list_invalid", "AWS repeated an execution page token", nil)
		}
		seen[*page.NextToken] = true
		token = page.NextToken
	}
}

func (c *releaseCloud) execution(ctx context.Context, id, machine string) (*sfn.DescribeExecutionOutput, error) {
	result, err := c.workflows.DescribeExecution(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(id)})
	if err != nil {
		return nil, awsFailure(ctx, "release_execution_unconfirmed", "execution state could not be confirmed; keep new starts paused and rerun", "StepFunctions", "DescribeExecution", id, err)
	}
	if result == nil || aws.ToString(result.ExecutionArn) != id || aws.ToString(result.StateMachineArn) != machine {
		return nil, fail("release_execution_unconfirmed", "AWS did not confirm the owned execution identity", nil)
	}
	switch result.Status {
	case sfntypes.ExecutionStatusRunning, sfntypes.ExecutionStatusSucceeded, sfntypes.ExecutionStatusFailed, sfntypes.ExecutionStatusTimedOut, sfntypes.ExecutionStatusAborted:
		return result, nil
	default:
		return nil, fail("release_execution_unconfirmed", "AWS returned an unexpected execution status", nil)
	}
}

func releaseWait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return fail("release_stop_unconfirmed", "release interruption wait ended; work may already be stopped, keep new starts paused and rerun this release", ctx.Err())
	case <-time.After(releasePollInterval):
		return nil
	}
}

func (c *releaseCloud) stopExecution(ctx context.Context, id, machine, targetRelease string) (bool, error) {
	current, err := c.execution(ctx, id, machine)
	if err != nil {
		return false, err
	}
	if current.Status != sfntypes.ExecutionStatusRunning {
		return false, nil
	}
	_, err = c.workflows.StopExecution(ctx, &sfn.StopExecutionInput{ExecutionArn: aws.String(id), Error: aws.String(release.Interrupted), Cause: aws.String(interruptionCause(targetRelease))})
	if err != nil {
		return false, awsFailure(ctx, "release_stop_failed", "execution stop failed; no update executed, keep new starts paused and rerun", "StepFunctions", "StopExecution", id, err)
	}
	for {
		current, err = c.execution(ctx, id, machine)
		if err != nil {
			return false, err
		}
		if current.Status != sfntypes.ExecutionStatusRunning {
			return true, nil
		}
		if err = releaseWait(ctx); err != nil {
			return false, err
		}
	}
}

func taskBelongs(id, cluster string) bool {
	// ECS long task ARNs encode the cluster. Refuse legacy/foreign task ARNs.
	prefix := strings.Replace(cluster, ":cluster/", ":task/", 1) + "/"
	name := strings.TrimPrefix(id, prefix)
	return strings.HasPrefix(id, prefix) && safeName(name, 64) && !strings.ContainsAny(name, ":/.")
}

func (c *releaseCloud) clusterTasks(ctx context.Context, cluster string, statuses ...ecstypes.DesiredStatus) ([]string, error) {
	result := map[string]bool{}
	// desired RUNNING includes tasks whose last status is PENDING. desired
	// STOPPED includes tasks still stopping after best-effort SFN cancellation.
	if len(statuses) == 0 {
		statuses = []ecstypes.DesiredStatus{ecstypes.DesiredStatusRunning, ecstypes.DesiredStatusStopped}
	}
	for _, status := range statuses {
		var token *string
		seen := map[string]bool{}
		for {
			page, err := c.tasks.ListTasks(ctx, &ecs.ListTasksInput{Cluster: aws.String(cluster), DesiredStatus: status, NextToken: token, MaxResults: aws.Int32(100)})
			if err != nil {
				return nil, awsFailure(ctx, "release_task_list_failed", "list dedicated-cluster tasks; no update executed", "ECS", "ListTasks", cluster, err)
			}
			if page == nil {
				return nil, fail("release_task_list_invalid", "AWS returned no task list", nil)
			}
			for _, id := range page.TaskArns {
				if !taskBelongs(id, cluster) {
					return nil, fail("release_task_list_invalid", "AWS returned a task outside the dedicated cluster", nil)
				}
				result[id] = true
			}
			if aws.ToString(page.NextToken) == "" {
				break
			}
			if seen[*page.NextToken] {
				return nil, fail("release_task_list_invalid", "AWS repeated a task page token", nil)
			}
			seen[*page.NextToken] = true
			token = page.NextToken
		}
	}
	ids := make([]string, 0, len(result))
	for id := range result {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

var errReleaseTaskMissing = errors.New("owned task is missing from DescribeTasks")

func (c *releaseCloud) task(ctx context.Context, id, cluster string) (*ecstypes.Task, error) {
	result, err := c.tasks.DescribeTasks(ctx, &ecs.DescribeTasksInput{Cluster: aws.String(cluster), Tasks: []string{id}})
	if err != nil {
		return nil, awsFailure(ctx, "release_task_unconfirmed", "task stop could not be confirmed; no update executed", "ECS", "DescribeTasks", id, err)
	}
	if result != nil && len(result.Tasks) == 0 && len(result.Failures) == 1 && aws.ToString(result.Failures[0].Arn) == id && aws.ToString(result.Failures[0].Reason) == "MISSING" {
		return nil, fail("release_task_unconfirmed", "AWS reports the owned task missing; this does not confirm STOPPED; no update executed", errReleaseTaskMissing)
	}
	if result == nil || len(result.Failures) != 0 || len(result.Tasks) != 1 || aws.ToString(result.Tasks[0].TaskArn) != id || aws.ToString(result.Tasks[0].ClusterArn) != cluster || aws.ToString(result.Tasks[0].LastStatus) == "" {
		return nil, fail("release_task_unconfirmed", "AWS did not confirm the owned task's state; no update executed", nil)
	}
	return &result.Tasks[0], nil
}

func (c *releaseCloud) stopTask(ctx context.Context, id, cluster string) (bool, error) {
	current, err := c.task(ctx, id, cluster)
	if err != nil {
		return false, err
	}
	if aws.ToString(current.LastStatus) == "STOPPED" {
		return false, nil
	}
	_, err = c.tasks.StopTask(ctx, &ecs.StopTaskInput{Cluster: aws.String(cluster), Task: aws.String(id), Reason: aws.String(release.Interrupted)})
	if err != nil {
		return false, awsFailure(ctx, "release_stop_failed", "task stop failed; no update executed, keep new starts paused and rerun", "ECS", "StopTask", id, err)
	}
	return true, nil
}

func (c *releaseCloud) waitTaskStopped(ctx context.Context, id, cluster string) (bool, error) {
	observedActive := false
	for {
		current, err := c.task(ctx, id, cluster)
		if err != nil {
			return observedActive, err
		}
		if aws.ToString(current.LastStatus) == "STOPPED" {
			return observedActive, nil
		}
		observedActive = true
		if err = releaseWait(ctx); err != nil {
			return observedActive, err
		}
	}
}

func (c *releaseCloud) interruptWork(ctx context.Context, stack *cfntypes.Stack, targetRelease string, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, releaseStopTimeout)
	defer cancel()
	inventory, err := c.inventory(ctx, stack)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "Stopping ongoing MAR work for this release. Keep Webhook and Management Lambda reserved concurrency at 0 and CLI starts paused until installation and interruption reporting finish; Management also admits automatic model catalog refreshes.")
	fmt.Fprintln(out, "StopExecution cannot terminate a running Lambda or retract an issued GitHub POST. Preparation Lambda stops cooperatively. Quiet ECS sweeps do not prove Lambda inactivity.")
	if c.stoppedReviews == nil {
		c.stoppedReviews = map[string]bool{}
	}
	// Two quiet sweeps are an observation, not an admission lock. The operator
	// must keep the documented maintenance window in effect throughout.
	activeTasks := map[string]bool{}
	missingTasks := map[string]bool{}
	reconcileMissing := func(id string, err error) bool {
		if !errors.Is(err, errReleaseTaskMissing) || activeTasks[id] {
			return false
		}
		// Stopped task history can expire before ListTasks catches up.
		// MISSING is not STOPPED: wait for a valid description or for
		// removal from both listings, within the existing stop deadline.
		if !missingTasks[id] {
			fmt.Fprintf(out, "ECS lists task %s only with desired STOPPED but DescribeTasks reports MISSING; waiting for reconciliation, no update executed.\n", id)
		}
		missingTasks[id] = true
		return true
	}
	for quiet := 0; quiet < 2; {
		changed := false
		for _, machine := range inventory.machines {
			ids, err := c.executions(ctx, machine, sfntypes.ExecutionStatusRunning)
			if err != nil {
				return err
			}
			for _, id := range ids {
				if slices.Contains(inventory.reviews, machine) {
					c.stoppedReviews[id] = true
				}
				stopped, err := c.stopExecution(ctx, id, machine, targetRelease)
				if err != nil {
					return err
				}
				changed = changed || stopped
			}
		}
		running, err := c.clusterTasks(ctx, inventory.cluster, ecstypes.DesiredStatusRunning)
		if err != nil {
			return err
		}
		for _, id := range running {
			activeTasks[id] = true
		}
		stopping, err := c.clusterTasks(ctx, inventory.cluster, ecstypes.DesiredStatusStopped)
		if err != nil {
			return err
		}
		ids := append(running, stopping...)
		sort.Strings(ids)
		ids = slices.Compact(ids)
		for id := range missingTasks {
			if !slices.Contains(ids, id) {
				fmt.Fprintf(out, "Previously missing ECS task %s disappeared from both desired-status listings; observing quiet sweeps before the update.\n", id)
				delete(missingTasks, id)
			}
		}
		var described []string
		for _, id := range ids {
			stopped, err := c.stopTask(ctx, id, inventory.cluster)
			if reconcileMissing(id, err) {
				changed = true
				continue
			}
			if err != nil {
				return err
			}
			if stopped {
				activeTasks[id] = true
			}
			described = append(described, id)
			changed = changed || stopped
		}
		// Send every stop before waiting: each ECS task can take up to 120s
		// to exit, and those shutdown windows should overlap.
		for _, id := range described {
			observedActive, err := c.waitTaskStopped(ctx, id, inventory.cluster)
			activeTasks[id] = activeTasks[id] || observedActive
			if reconcileMissing(id, err) {
				changed = true
				continue
			}
			if err != nil {
				return err
			}
			delete(missingTasks, id)
		}
		if changed {
			quiet = 0
		} else {
			quiet++
		}
		if quiet < 2 {
			if err := releaseWait(ctx); err != nil {
				if len(missingTasks) != 0 {
					return fail("release_task_unconfirmed", "ECS still lists tasks that DescribeTasks reports MISSING; STOPPED was not confirmed and no update executed; keep new starts paused and rerun", err)
				}
				return err
			}
		}
	}
	fmt.Fprintln(out, "Observed terminal workflows and confirmed tasks STOPPED or, if never observed active, absent from both listings in two quiet sweeps within the stop deadline; applying the application update.")
	return nil
}

// Scope recovery to the requested release so an old interruption (for example
// on a since-deleted repository) cannot break every future installation.
func interruptionCause(id string) string {
	return release.InterruptionCause + " Target release: " + id
}

func (c *releaseCloud) reportInterruptions(ctx context.Context, stack *cfntypes.Stack, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, releaseStopTimeout)
	defer cancel()
	// Called only after ensureStack positively confirms the requested release.
	// Re-inventory the owned queue before enqueuing any interruption repair.
	inventory, err := c.inventory(ctx, stack)
	if err != nil {
		return err
	}
	assets, err := findStack(ctx, c, "MarAssets")
	if err != nil {
		return err
	}
	if assets == nil {
		return fail("release_report_storage_invalid", "owned artifact storage missing; interruption reporting unconfirmed", nil)
	}
	if err := checkStack(assets, releaseID(assets)); err != nil {
		return err
	}
	if err := checkAssetBindings(assets, stack); err != nil {
		return err
	}
	for _, parameter := range stack.Parameters {
		if aws.ToString(parameter.ParameterKey) == "ArtifactsBucket" {
			inventory.bucket = aws.ToString(parameter.ParameterValue)
		}
	}
	if err := c.verifyReceiptBucket(ctx, assets, stack, inventory.bucket); err != nil {
		return err
	}
	if inventory.queueURL == "" || !artifacts.ValidBucket(inventory.bucket) || c.sender == nil || c.receipts == nil {
		return fail("release_report_queue_invalid", "owned FIFO queue and canonical artifact storage required; interruption reporting unconfirmed", nil)
	}
	// Submit the whole repair batch before waiting: polling a stalled first
	// delivery must not postpone every later execution's enqueue.
	var pending []interruptionReport
	for _, machine := range inventory.reviews {
		reports, err := c.enqueueWorkflowInterruptions(ctx, stack, machine, inventory)
		if err != nil {
			return err
		}
		pending = append(pending, reports...)
	}
	for len(pending) > 0 {
		remaining := pending[:0]
		for _, report := range pending {
			receipt, err := statusqueue.LoadReceipt(ctx, c.receipts, inventory.bucket, report.key)
			if err != nil {
				return fail("release_report_unconfirmed", "interruption receipt unavailable; keep starts paused and rerun this exact release", err)
			}
			if receipt == nil {
				remaining = append(remaining, report)
				continue
			}
			if !receipt.Matches(report.messageID, report.digest, report.nonce) || receipt.ErrorType != "" {
				return fail("release_report_failed", "interruption reporting failed or uncertain; keep starts paused and rerun this exact release", nil)
			}
			fmt.Fprintln(out, "Reported release interruption:", report.execution)
		}
		pending = remaining
		if len(pending) > 0 {
			if err := releaseWait(ctx); err != nil {
				return fail("release_report_unconfirmed", "interruption reporting not confirmed before deadline; enqueue acceptance is not report completion; keep starts paused and rerun this exact release", err)
			}
		}
	}
	return nil
}

// Bind receipt reads to the owned physical asset bucket, not an arbitrary
// stack output URL or a name supplied by the interruption request.
func (c *releaseCloud) verifyReceiptBucket(ctx context.Context, assets, app *cfntypes.Stack, bucket string) error {
	owner, err := arn.Parse(aws.ToString(app.StackId))
	storage, parse := arn.Parse(aws.ToString(assets.StackId))
	invalid := func() error {
		return fail("release_report_storage_invalid", "canonical owned artifact bucket could not be verified; interruption reporting unconfirmed", nil)
	}
	if err != nil || parse != nil || storage.Partition != owner.Partition || storage.AccountID != owner.AccountID || storage.Region != owner.Region || storage.Service != "cloudformation" || !strings.HasPrefix(storage.Resource, "stack/MarAssets/") || aws.ToString(assets.StackName) != "MarAssets" || !artifacts.ValidBucket(bucket) {
		return invalid()
	}
	var token *string
	seen := map[string]bool{}
	found := false
	for {
		page, err := c.resources.ListStackResources(ctx, &cloudformation.ListStackResourcesInput{StackName: assets.StackId, NextToken: token})
		if err != nil {
			return awsFailure(ctx, "release_report_storage_invalid", "verify canonical receipt bucket", "CloudFormation", "ListStackResources", "MarAssets", err)
		}
		if page == nil {
			return invalid()
		}
		for _, r := range page.StackResourceSummaries {
			if aws.ToString(r.ResourceType) != "AWS::S3::Bucket" || !logicalResource(aws.ToString(r.LogicalResourceId), "Artifacts") {
				continue
			}
			if found || aws.ToString(r.PhysicalResourceId) != bucket || (r.ResourceStatus != cfntypes.ResourceStatusCreateComplete && r.ResourceStatus != cfntypes.ResourceStatusUpdateComplete && r.ResourceStatus != cfntypes.ResourceStatusUpdateRollbackComplete) {
				return invalid()
			}
			found = true
		}
		if aws.ToString(page.NextToken) == "" {
			break
		}
		if seen[*page.NextToken] {
			return invalid()
		}
		seen[*page.NextToken] = true
		token = page.NextToken
	}
	if !found {
		return invalid()
	}
	return nil
}

type interruptionReport struct {
	execution, key, messageID, digest, nonce string
}

func (c *releaseCloud) enqueueWorkflowInterruptions(ctx context.Context, stack *cfntypes.Stack, machine string, inventory releaseInventory) ([]interruptionReport, error) {
	var reports []interruptionReport
	ids, err := c.executions(ctx, machine, sfntypes.ExecutionStatusAborted)
	if err != nil {
		return nil, err
	}
	candidates := map[string]bool{}
	for _, id := range ids {
		candidates[id] = true
	}
	for id := range c.stoppedReviews {
		if executionBelongs(id, machine) {
			candidates[id] = true
		}
	}
	ids = ids[:0]
	for id := range candidates {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		current, err := c.execution(ctx, id, machine)
		if err != nil {
			return nil, err
		}
		if current.Status == sfntypes.ExecutionStatusRunning {
			return nil, fail("release_report_unconfirmed", "release installed but interrupted execution state is not yet visible; rerun this exact release to retry reporting", nil)
		}
		if current.Status != sfntypes.ExecutionStatusAborted || aws.ToString(current.Error) != release.Interrupted || aws.ToString(current.Cause) != interruptionCause(releaseID(stack)) {
			continue
		}
		nonce, err := statusqueue.Nonce()
		if err != nil {
			return nil, fail("release_report_failed", "interruption report identity unavailable", err)
		}
		envelope := statusqueue.Envelope{Version: statusqueue.Version, Kind: "operator", RequestID: nonce, Event: reviewstatus.Event{ExecutionARN: id}}
		messageID, err := statusqueue.Send(ctx, c.sender, inventory.queueURL, envelope)
		if err != nil {
			return nil, fail("release_report_failed", "release installed but interruption enqueue unconfirmed; keep starts paused and rerun this exact release", err)
		}
		reports = append(reports, interruptionReport{execution: id,
			key:       statusqueue.ReceiptKey(inventory.queueARN, messageID, nonce),
			messageID: messageID, digest: statusqueue.Digest(envelope), nonce: nonce})
	}
	return reports, nil
}
