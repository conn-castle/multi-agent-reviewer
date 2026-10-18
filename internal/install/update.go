package install

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
)

type updateAPI interface {
	cloudFormationAPI
	CreateChangeSet(context.Context, *cloudformation.CreateChangeSetInput, ...func(*cloudformation.Options)) (*cloudformation.CreateChangeSetOutput, error)
	DescribeChangeSet(context.Context, *cloudformation.DescribeChangeSetInput, ...func(*cloudformation.Options)) (*cloudformation.DescribeChangeSetOutput, error)
	ExecuteChangeSet(context.Context, *cloudformation.ExecuteChangeSetInput, ...func(*cloudformation.Options)) (*cloudformation.ExecuteChangeSetOutput, error)
	DeleteChangeSet(context.Context, *cloudformation.DeleteChangeSetInput, ...func(*cloudformation.Options)) (*cloudformation.DeleteChangeSetOutput, error)
}

func releaseID(stack *types.Stack) string {
	for _, tag := range stack.Tags {
		if aws.ToString(tag.Key) == "mar:release-id" {
			return aws.ToString(tag.Value)
		}
	}
	return ""
}

func updating(stack *types.Stack) bool {
	return stack.StackStatus == types.StackStatusUpdateInProgress || stack.StackStatus == types.StackStatusUpdateCompleteCleanupInProgress || stack.StackStatus == types.StackStatusUpdateRollbackInProgress || stack.StackStatus == types.StackStatusUpdateRollbackCompleteCleanupInProgress
}

// The change set is the authoritative target while CloudFormation may still
// expose the previous release's tags during an asynchronous update.
func checkPendingUpdate(ctx context.Context, api cloudFormationAPI, stack *types.Stack, id string) error {
	if !updating(stack) {
		return nil
	}
	u, ok := api.(updateAPI)
	name := stackLabel(aws.ToString(stack.StackName))
	if !ok || aws.ToString(stack.ChangeSetId) == "" {
		return fail("stack_update_unidentified", fmt.Sprintf("stack %s has an update in progress that this installer cannot identify; wait for it to finish", name), nil)
	}
	change, err := u.DescribeChangeSet(ctx, &cloudformation.DescribeChangeSetInput{StackName: stack.StackId, ChangeSetName: stack.ChangeSetId})
	if err != nil {
		return awsFailure(ctx, "change_set_inspect_failed", "inspect active update", "CloudFormation", "DescribeChangeSet", name, err)
	}
	if change == nil || aws.ToString(change.StackId) != aws.ToString(stack.StackId) || releaseID(&types.Stack{Tags: change.Tags}) != id {
		return fail("stack_update_other_release", fmt.Sprintf("stack %s is updating to another release; wait for that operation before installing", name), nil)
	}
	return nil
}

func updateParameters(previous, desired []types.Parameter) []types.Parameter {
	values := map[string]types.Parameter{}
	for _, p := range previous {
		values[aws.ToString(p.ParameterKey)] = types.Parameter{ParameterKey: p.ParameterKey, UsePreviousValue: aws.Bool(true)}
	}
	for _, p := range desired {
		values[aws.ToString(p.ParameterKey)] = p
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([]types.Parameter, 0, len(keys))
	for _, key := range keys {
		result = append(result, values[key])
	}
	return result
}

func updateTags(previous []types.Tag, id string) []types.Tag {
	tags := append([]types.Tag(nil), previous...)
	for i := range tags {
		if aws.ToString(tags[i].Key) == "mar:release-id" {
			tags[i].Value = aws.String(id)
		}
	}
	return tags
}

func safeChanges(changes []types.Change, out io.Writer) error {
	if len(changes) == 0 {
		return fail("change_set_empty_unconfirmed", "update plan contains no resource changes; no work interrupted or update executed", nil)
	}
	for _, change := range changes {
		r := change.ResourceChange
		if r == nil || !safeName(aws.ToString(r.ResourceType), 256) || !safeName(aws.ToString(r.LogicalResourceId), 256) || !safeName(string(r.Action), 64) {
			return fail("change_set_unsafe", "change set contains an unrecognized resource change; no update executed", nil)
		}
		kind, name := aws.ToString(r.ResourceType), aws.ToString(r.LogicalResourceId)
		fmt.Fprintf(out, "  %s %s (%s), replacement=%s\n", r.Action, name, kind, r.Replacement)
		if r.Action != types.ChangeActionAdd && r.Action != types.ChangeActionModify {
			return fail("change_set_unsafe", fmt.Sprintf("update would %s %s; removal/import/indeterminate changes require a separately reviewed migration", r.Action, name), nil)
		}
		if kind == "AWS::Lambda::Function" && r.Action == types.ChangeActionModify && (logicalResource(name, "Webhook") || logicalResource(name, "Management")) {
			for _, detail := range r.Details {
				if detail.Target != nil && detail.Target.Attribute == types.ResourceAttributeProperties && aws.ToString(detail.Target.Name) == "ReservedConcurrentExecutions" {
					return fail("change_set_unsafe", fmt.Sprintf("update would change %s reserved concurrency and could clear its maintenance pause; a separately reviewed migration is required", name), nil)
				}
			}
		}
		if kind == "AWS::Lambda::Url" && r.Action == types.ChangeActionModify && !stableFunctionURL(r, changes) {
			return fail("change_set_unsafe", fmt.Sprintf("update could change the Function URL configuration/identity (%s); a separately reviewed migration is required", name), nil)
		}
		protected := kind == "AWS::StepFunctions::StateMachine" || kind == "AWS::CloudFormation::Stack" || kind == "AWS::SQS::Queue"
		for _, prefix := range []string{"AWS::S3::", "AWS::ECR::", "AWS::RDS::", "AWS::EFS::", "AWS::DynamoDB::", "AWS::SecretsManager::", "AWS::SSM::"} {
			protected = protected || strings.HasPrefix(kind, prefix)
		}
		if protected && r.Action == types.ChangeActionModify && r.Replacement != types.ReplacementFalse {
			return fail("change_set_unsafe", fmt.Sprintf("update could replace persistent state or a stable endpoint/workflow (%s); a separately reviewed migration is required", name), nil)
		}
		if kind == "AWS::CloudFormation::Stack" {
			return fail("change_set_unsafe", "nested stack changes require a separately reviewed migration", nil)
		}
	}
	return nil
}

// CloudFormation marks a URL conditional when the referenced function's tags
// or code change. A non-replaced Lambda function retains its unqualified ARN.
// Resolve only that exact dependency; reject all other URL property changes.
func stableFunctionURL(url *types.ResourceChange, changes []types.Change) bool {
	if (url.Replacement != types.ReplacementFalse && url.Replacement != types.ReplacementConditional) || len(url.Details) == 0 {
		return false
	}
	for _, detail := range url.Details {
		if detail.Target == nil {
			return false
		}
		if detail.Target.Attribute == types.ResourceAttributeTags && detail.Target.RequiresRecreation == types.RequiresRecreationNever {
			continue
		}
		if detail.Target.Attribute != types.ResourceAttributeProperties || aws.ToString(detail.Target.Name) != "TargetFunctionArn" || detail.Evaluation != types.EvaluationTypeDynamic || detail.ChangeSource != types.ChangeSourceResourceAttribute {
			return false
		}
		found := false
		for _, change := range changes {
			function := change.ResourceChange
			if function != nil && aws.ToString(detail.CausingEntity) == aws.ToString(function.LogicalResourceId)+".Arn" && aws.ToString(function.ResourceType) == "AWS::Lambda::Function" && function.Action == types.ChangeActionModify && function.Replacement == types.ReplacementFalse && aws.ToString(function.PhysicalResourceId) != "" {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func updateStack(ctx context.Context, api cloudFormationAPI, stack *types.Stack, input *cloudformation.CreateStackInput, id string, out io.Writer) error {
	u, ok := api.(updateAPI)
	label := stackLabel(aws.ToString(stack.StackName))
	if !ok || (aws.ToString(input.TemplateBody) == "" && aws.ToString(input.TemplateURL) == "") {
		return fail("update_template_missing", fmt.Sprintf("updating %s requires a complete release template and change-set support", label), nil)
	}
	// Stable for a retried plan, different after an intervening stack operation.
	stamp := aws.ToTime(stack.CreationTime)
	if stack.LastUpdatedTime != nil {
		stamp = *stack.LastUpdatedTime
	}
	sum := sha256.Sum256([]byte(id + aws.ToString(stack.StackId) + stamp.UTC().Format(time.RFC3339Nano)))
	name := fmt.Sprintf("mar-%x", sum)
	planFailure := func(err error) error {
		return withStack(err, aws.ToString(stack.StackId), name)
	}
	_, err := u.CreateChangeSet(ctx, &cloudformation.CreateChangeSetInput{
		StackName: stack.StackId, ChangeSetName: aws.String(name), ChangeSetType: types.ChangeSetTypeUpdate,
		Description:  aws.String("mar release " + id),
		TemplateBody: input.TemplateBody, TemplateURL: input.TemplateURL, Capabilities: input.Capabilities,
		Parameters: updateParameters(stack.Parameters, input.Parameters), Tags: updateTags(stack.Tags, id),
	})
	var exists *types.AlreadyExistsException
	if err != nil && !errors.As(err, &exists) {
		return planFailure(awsFailure(ctx, "change_set_create_failed", fmt.Sprintf("prepare update for %s (rerun to resume an uncertain request)", label), "CloudFormation", "CreateChangeSet", name, err))
	}
	fmt.Fprintln(out, "Preparing update", aws.ToString(stack.StackName), name)
	slog.InfoContext(ctx, "stack_update_planning", "stack", label, "stack_id", aws.ToString(stack.StackId), "change_set", name, "release_id", id)
	var change *cloudformation.DescribeChangeSetOutput
	for {
		change, err = u.DescribeChangeSet(ctx, &cloudformation.DescribeChangeSetInput{StackName: stack.StackId, ChangeSetName: aws.String(name)})
		if err != nil {
			return planFailure(awsFailure(ctx, "change_set_inspect_failed", "inspect update plan", "CloudFormation", "DescribeChangeSet", name, err))
		}
		if change == nil {
			return planFailure(fail("change_set_invalid", "CloudFormation returned no update plan", nil))
		}
		if change.Status != types.ChangeSetStatusCreatePending && change.Status != types.ChangeSetStatusCreateInProgress {
			break
		}
		select {
		case <-ctx.Done():
			return planFailure(fail("local_wait_interrupted", "local plan wait interrupted; rerun this release to resume", ctx.Err()))
		case <-time.After(5 * time.Second):
		}
	}
	if aws.ToString(change.ChangeSetId) == "" {
		return planFailure(fail("change_set_invalid", "CloudFormation returned an update plan without an identity", nil))
	}
	if aws.ToString(change.StackId) != aws.ToString(stack.StackId) || releaseID(&types.Stack{Tags: change.Tags}) != id {
		return planFailure(fail("change_set_mismatch", "update plan does not match the requested stack/release", nil))
	}
	// CloudFormation's plan reason is shown to the operator only; errors and
	// logs carry the plan status and name instead.
	reason := aws.ToString(change.StatusReason)
	if change.Status == types.ChangeSetStatusFailed && change.ExecutionStatus == types.ExecutionStatusUnavailable {
		// Delete only this unexecuted, identified failed plan. Never delete an
		// executing change set or a stack. A future retry can recreate the plan.
		if _, err := u.DeleteChangeSet(ctx, &cloudformation.DeleteChangeSetInput{StackName: stack.StackId, ChangeSetName: change.ChangeSetId}); err != nil {
			return planFailure(awsFailure(ctx, "change_set_delete_failed", "failed update plan could not be cleared for retry", "CloudFormation", "DeleteChangeSet", name, err))
		}
		if strings.Contains(reason, "didn't contain changes") {
			current, err := findStack(ctx, api, aws.ToString(stack.StackId))
			if err != nil {
				return planFailure(err)
			}
			if current != nil && releaseID(current) == id && (current.StackStatus == types.StackStatusCreateComplete || current.StackStatus == types.StackStatusUpdateComplete || current.StackStatus == types.StackStatusUpdateRollbackComplete) {
				return nil
			}
			return planFailure(fail("change_set_empty_unconfirmed", "empty update plan did not confirm the requested release; plan cleared for retry, no update executed", nil))
		}
		fmt.Fprintln(out, "Update plan failed:", reason)
		return planFailure(fail("change_set_failed", "update plan failed and was cleared for retry; no update executed (CloudFormation reason printed above)", nil))
	}
	if change.Status == types.ChangeSetStatusCreateComplete && (change.ExecutionStatus == types.ExecutionStatusExecuteInProgress || change.ExecutionStatus == types.ExecutionStatusExecuteComplete) {
		fmt.Fprintln(out, "Resuming previously started update", aws.ToString(stack.StackName))
		return nil
	}
	if change.Status != types.ChangeSetStatusCreateComplete || change.ExecutionStatus != types.ExecutionStatusAvailable {
		fmt.Fprintln(out, "Update plan is not executable:", reason)
		return planFailure(fail("change_set_not_executable", fmt.Sprintf("update plan is not executable (%s/%s); inspect the current stack operation", statusLabel(types.StackStatus(change.Status)), statusLabel(types.StackStatus(change.ExecutionStatus))), nil))
	}
	// A rejected executable plan must not remain available for a console/API
	// execution that bypasses this installer's inspection and stop sweep.
	rejectPlan := func(reason error) error {
		// Refusal must clear the executable plan even when the caller canceled
		// the stop sweep. Retain correlation values, with a separate short bound.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if _, err := u.DeleteChangeSet(cleanupCtx, &cloudformation.DeleteChangeSetInput{StackName: stack.StackId, ChangeSetName: change.ChangeSetId}); err != nil {
			cleanup := awsFailure(cleanupCtx, "change_set_delete_failed", "delete rejected update plan", "CloudFormation", "DeleteChangeSet", name, err)
			return planFailure(fail("change_set_cleanup_failed", "update refused, but its unexecuted change set could not be deleted; do not execute it; inspect the change set and interruption errors before retrying", errors.Join(reason, cleanup)))
		}
		return planFailure(reason)
	}
	changes := append([]types.Change(nil), change.Changes...)
	for token := change.NextToken; token != nil && *token != ""; {
		page, err := u.DescribeChangeSet(ctx, &cloudformation.DescribeChangeSetInput{StackName: stack.StackId, ChangeSetName: aws.String(name), NextToken: token})
		if err != nil {
			return rejectPlan(awsFailure(ctx, "change_set_inspect_failed", "could not read the complete update plan", "CloudFormation", "DescribeChangeSet", name, err))
		}
		if page == nil {
			return rejectPlan(fail("change_set_invalid", "CloudFormation returned an empty update-plan page", nil))
		}
		changes = append(changes, page.Changes...)
		token = page.NextToken
	}
	if err = safeChanges(changes, out); err != nil {
		return rejectPlan(err)
	}
	// Refuse a plan if another operation changed the base stack while it built.
	current, err := findStack(ctx, api, aws.ToString(stack.StackId))
	if err != nil {
		return rejectPlan(err)
	}
	if current == nil || aws.ToString(current.StackId) != aws.ToString(stack.StackId) || current.StackStatus != stack.StackStatus || !aws.ToTime(current.LastUpdatedTime).Equal(aws.ToTime(stack.LastUpdatedTime)) || releaseID(current) != releaseID(stack) {
		return rejectPlan(fail("stack_changed_during_plan", "stack changed while preparing its update; rerun to inspect current state", nil))
	}
	if aws.ToString(stack.StackName) == "MultiAgentReviewer" {
		lifecycle, ok := api.(releaseLifecycle)
		if !ok {
			return rejectPlan(fail("release_interruption_unavailable", "application update requires release interruption support", nil))
		}
		if err := lifecycle.interruptWork(ctx, stack, id, out); err != nil {
			return rejectPlan(err)
		}
		// The sweep can take minutes. Recheck the base before executing its plan.
		latest, err := findStack(ctx, api, aws.ToString(stack.StackId))
		if err != nil {
			return rejectPlan(err)
		}
		if latest == nil || aws.ToString(latest.StackId) != aws.ToString(stack.StackId) || latest.StackStatus != stack.StackStatus || !aws.ToTime(latest.LastUpdatedTime).Equal(aws.ToTime(stack.LastUpdatedTime)) || releaseID(latest) != releaseID(stack) {
			return rejectPlan(fail("stack_changed_during_interruption", "stack changed while stopping work; no update executed, rerun to inspect", nil))
		}
	}
	_, err = u.ExecuteChangeSet(ctx, &cloudformation.ExecuteChangeSetInput{StackName: stack.StackId, ChangeSetName: change.ChangeSetId, ClientRequestToken: aws.String(name), DisableRollback: aws.Bool(false)})
	if err != nil {
		return planFailure(awsFailure(ctx, "change_set_execute_unconfirmed", "update start was not confirmed; AWS may be updating, rerun to inspect", "CloudFormation", "ExecuteChangeSet", name, err))
	}
	fmt.Fprintln(out, "Updating", aws.ToString(stack.StackName))
	slog.InfoContext(ctx, "stack_update_started", "stack", label, "stack_id", aws.ToString(stack.StackId), "change_set", name, "release_id", id)
	return nil
}
