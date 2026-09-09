package install

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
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
	if !ok || aws.ToString(stack.ChangeSetId) == "" {
		return fmt.Errorf("stack %s has an update in progress that this installer cannot identify; wait for it to finish", aws.ToString(stack.StackName))
	}
	change, err := u.DescribeChangeSet(ctx, &cloudformation.DescribeChangeSetInput{StackName: stack.StackId, ChangeSetName: stack.ChangeSetId})
	if err != nil {
		return fmt.Errorf("inspect active update: %w", err)
	}
	if change == nil || aws.ToString(change.StackId) != aws.ToString(stack.StackId) || releaseID(&types.Stack{Tags: change.Tags}) != id {
		return fmt.Errorf("stack %s is updating to another release; wait for that operation before installing", aws.ToString(stack.StackName))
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
	for _, change := range changes {
		r := change.ResourceChange
		if r == nil || aws.ToString(r.ResourceType) == "" || aws.ToString(r.LogicalResourceId) == "" {
			return fmt.Errorf("change set contains an unrecognized resource change; no update executed")
		}
		kind, name := aws.ToString(r.ResourceType), aws.ToString(r.LogicalResourceId)
		fmt.Fprintf(out, "  %s %s (%s), replacement=%s\n", r.Action, name, kind, r.Replacement)
		if r.Action != types.ChangeActionAdd && r.Action != types.ChangeActionModify {
			return fmt.Errorf("update would %s %s; removal/import/indeterminate changes require a separately reviewed migration", r.Action, name)
		}
		if kind == "AWS::Lambda::Url" && r.Action == types.ChangeActionModify && !stableFunctionURL(r, changes) {
			return fmt.Errorf("update could change the Function URL configuration/identity (%s); a separately reviewed migration is required", name)
		}
		protected := kind == "AWS::StepFunctions::StateMachine" || kind == "AWS::CloudFormation::Stack"
		for _, prefix := range []string{"AWS::S3::", "AWS::ECR::", "AWS::RDS::", "AWS::EFS::", "AWS::DynamoDB::", "AWS::SecretsManager::", "AWS::SSM::"} {
			protected = protected || strings.HasPrefix(kind, prefix)
		}
		if protected && r.Action == types.ChangeActionModify && r.Replacement != types.ReplacementFalse {
			return fmt.Errorf("update could replace persistent state or a stable endpoint/workflow (%s); a separately reviewed migration is required", name)
		}
		if kind == "AWS::CloudFormation::Stack" {
			return fmt.Errorf("nested stack changes require a separately reviewed migration")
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
	if !ok || (aws.ToString(input.TemplateBody) == "" && aws.ToString(input.TemplateURL) == "") {
		return fmt.Errorf("updating %s requires a complete release template and change-set support", aws.ToString(stack.StackName))
	}
	// Stable for a retried plan, different after an intervening stack operation.
	stamp := aws.ToTime(stack.CreationTime)
	if stack.LastUpdatedTime != nil {
		stamp = *stack.LastUpdatedTime
	}
	sum := sha256.Sum256([]byte(id + aws.ToString(stack.StackId) + stamp.UTC().Format(time.RFC3339Nano)))
	name := fmt.Sprintf("mar-%x", sum)
	_, err := u.CreateChangeSet(ctx, &cloudformation.CreateChangeSetInput{
		StackName: stack.StackId, ChangeSetName: aws.String(name), ChangeSetType: types.ChangeSetTypeUpdate,
		Description:  aws.String("mar release " + id),
		TemplateBody: input.TemplateBody, TemplateURL: input.TemplateURL, Capabilities: input.Capabilities,
		Parameters: updateParameters(stack.Parameters, input.Parameters), Tags: updateTags(stack.Tags, id),
	})
	var exists *types.AlreadyExistsException
	if err != nil && !errors.As(err, &exists) {
		return fmt.Errorf("prepare update for %s (rerun to resume an uncertain request): %w", aws.ToString(stack.StackName), err)
	}
	fmt.Fprintln(out, "Preparing update", aws.ToString(stack.StackName), name)
	var change *cloudformation.DescribeChangeSetOutput
	for {
		change, err = u.DescribeChangeSet(ctx, &cloudformation.DescribeChangeSetInput{StackName: stack.StackId, ChangeSetName: aws.String(name)})
		if err != nil {
			return fmt.Errorf("inspect update plan: %w", err)
		}
		if change == nil {
			return fmt.Errorf("CloudFormation returned no update plan")
		}
		if change.Status != types.ChangeSetStatusCreatePending && change.Status != types.ChangeSetStatusCreateInProgress {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("local plan wait interrupted; rerun this release to resume: %w", ctx.Err())
		case <-time.After(5 * time.Second):
		}
	}
	if aws.ToString(change.ChangeSetId) == "" {
		return fmt.Errorf("CloudFormation returned an update plan without an identity")
	}
	if aws.ToString(change.StackId) != aws.ToString(stack.StackId) || releaseID(&types.Stack{Tags: change.Tags}) != id {
		return fmt.Errorf("update plan does not match the requested stack/release")
	}
	if change.Status == types.ChangeSetStatusFailed && change.ExecutionStatus == types.ExecutionStatusUnavailable {
		// Delete only this unexecuted, identified failed plan. Never delete an
		// executing change set or a stack. A future retry can recreate the plan.
		if _, err := u.DeleteChangeSet(ctx, &cloudformation.DeleteChangeSetInput{StackName: stack.StackId, ChangeSetName: change.ChangeSetId}); err != nil {
			return fmt.Errorf("failed update plan could not be cleared for retry: %w", err)
		}
		if strings.Contains(aws.ToString(change.StatusReason), "didn't contain changes") {
			current, err := findStack(ctx, api, aws.ToString(stack.StackId))
			if err != nil {
				return err
			}
			if current != nil && releaseID(current) == id && (current.StackStatus == types.StackStatusCreateComplete || current.StackStatus == types.StackStatusUpdateComplete || current.StackStatus == types.StackStatusUpdateRollbackComplete) {
				return nil
			}
			return fmt.Errorf("empty update plan did not confirm the requested release; plan cleared for retry, no update executed")
		}
		return fmt.Errorf("update plan failed and was cleared for retry: %s; no update executed", aws.ToString(change.StatusReason))
	}
	if change.Status == types.ChangeSetStatusCreateComplete && (change.ExecutionStatus == types.ExecutionStatusExecuteInProgress || change.ExecutionStatus == types.ExecutionStatusExecuteComplete) {
		fmt.Fprintln(out, "Resuming previously started update", aws.ToString(stack.StackName))
		return nil
	}
	if change.Status != types.ChangeSetStatusCreateComplete || change.ExecutionStatus != types.ExecutionStatusAvailable {
		return fmt.Errorf("update plan is not executable (%s/%s): %s; inspect the current stack operation", change.Status, change.ExecutionStatus, aws.ToString(change.StatusReason))
	}
	changes := append([]types.Change(nil), change.Changes...)
	for token := change.NextToken; token != nil && *token != ""; {
		page, err := u.DescribeChangeSet(ctx, &cloudformation.DescribeChangeSetInput{StackName: stack.StackId, ChangeSetName: aws.String(name), NextToken: token})
		if err != nil {
			return fmt.Errorf("could not read the complete update plan: %w", err)
		}
		if page == nil {
			return fmt.Errorf("CloudFormation returned an empty update-plan page")
		}
		changes = append(changes, page.Changes...)
		token = page.NextToken
	}
	if err = safeChanges(changes, out); err != nil {
		return err
	}
	// Refuse a plan if another operation changed the base stack while it built.
	current, err := findStack(ctx, api, aws.ToString(stack.StackId))
	if err != nil {
		return err
	}
	if current == nil || current.StackStatus != stack.StackStatus || !aws.ToTime(current.LastUpdatedTime).Equal(aws.ToTime(stack.LastUpdatedTime)) || releaseID(current) != releaseID(stack) {
		return fmt.Errorf("stack changed while preparing its update; rerun to inspect current state")
	}
	_, err = u.ExecuteChangeSet(ctx, &cloudformation.ExecuteChangeSetInput{StackName: stack.StackId, ChangeSetName: change.ChangeSetId, ClientRequestToken: aws.String(name), DisableRollback: aws.Bool(false)})
	if err != nil {
		return fmt.Errorf("update start was not confirmed; AWS may be updating, rerun to inspect: %w", err)
	}
	fmt.Fprintln(out, "Updating", aws.ToString(stack.StackName))
	return nil
}
