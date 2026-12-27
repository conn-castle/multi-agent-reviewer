package install

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/releaseidentity"
)

var logicalSuffix = regexp.MustCompile(`^[A-F0-9]{8}$`)

func logicalResource(id, construct string) bool {
	return strings.HasPrefix(id, construct) && logicalSuffix.MatchString(strings.TrimPrefix(id, construct))
}

type updateAPI interface {
	cloudFormationAPI
	CreateChangeSet(context.Context, *cloudformation.CreateChangeSetInput, ...func(*cloudformation.Options)) (*cloudformation.CreateChangeSetOutput, error)
	DescribeChangeSet(context.Context, *cloudformation.DescribeChangeSetInput, ...func(*cloudformation.Options)) (*cloudformation.DescribeChangeSetOutput, error)
	ExecuteChangeSet(context.Context, *cloudformation.ExecuteChangeSetInput, ...func(*cloudformation.Options)) (*cloudformation.ExecuteChangeSetOutput, error)
	DeleteChangeSet(context.Context, *cloudformation.DeleteChangeSetInput, ...func(*cloudformation.Options)) (*cloudformation.DeleteChangeSetOutput, error)
}

// readReleaseID reads the required native parameter. Tags never identify a release.
func readReleaseID(parameters []types.Parameter) (string, error) {
	id, err := releaseidentity.Read(parameters)
	if err != nil {
		return "", fail("release_identity_invalid", err.Error(), nil)
	}
	return id, nil
}

func releaseID(stack *types.Stack) string {
	id, _ := readReleaseID(stack.Parameters)
	return id
}

// executionProgresses allows native execution to advance while pages are read.
func executionProgresses(before, after types.ExecutionStatus) bool {
	return before == after || before == types.ExecutionStatusAvailable && (after == types.ExecutionStatusExecuteInProgress || after == types.ExecutionStatusExecuteComplete) || before == types.ExecutionStatusExecuteInProgress && after == types.ExecutionStatusExecuteComplete
}
func executionObserved(status types.ExecutionStatus) bool {
	return status == types.ExecutionStatusExecuteInProgress || status == types.ExecutionStatusExecuteComplete
}

func sameTags(a, b []types.Tag) bool {
	if len(a) != len(b) {
		return false
	}
	values := map[string]string{}
	for _, tag := range a {
		key := aws.ToString(tag.Key)
		if _, exists := values[key]; exists {
			return false
		}
		values[key] = aws.ToString(tag.Value)
	}
	for _, tag := range b {
		key := aws.ToString(tag.Key)
		value, exists := values[key]
		if !exists || value != aws.ToString(tag.Value) {
			return false
		}
		delete(values, key)
	}
	return len(values) == 0
}

func releaseParameter(id string) types.Parameter {
	return types.Parameter{ParameterKey: aws.String("ReleaseID"), ParameterValue: aws.String(id)}
}

func updating(stack *types.Stack) bool {
	return stack.StackStatus == types.StackStatusUpdateInProgress || stack.StackStatus == types.StackStatusUpdateCompleteCleanupInProgress || stack.StackStatus == types.StackStatusUpdateRollbackInProgress || stack.StackStatus == types.StackStatusUpdateRollbackCompleteCleanupInProgress
}

// The change set is the authoritative target while CloudFormation may still
// expose a requested parameter before it has applied during an asynchronous update.
func checkPendingUpdate(ctx context.Context, api cloudFormationAPI, stack *types.Stack, id string) error {
	if !updating(stack) {
		return nil
	}
	u, ok := api.(updateAPI)
	name := stackLabel(aws.ToString(stack.StackName))
	if !ok || aws.ToString(stack.ChangeSetId) == "" {
		return fail("stack_update_unidentified", fmt.Sprintf("stack %s has an update in progress that this installer cannot identify; wait for it to finish", name), nil)
	}
	in := &cloudformation.DescribeChangeSetInput{StackName: stack.StackId, ChangeSetName: stack.ChangeSetId}
	tokens := map[string]bool{}
	for {
		change, err := u.DescribeChangeSet(ctx, in)
		if err != nil {
			return awsFailure(ctx, "change_set_inspect_failed", "inspect active update", "CloudFormation", "DescribeChangeSet", name, err)
		}
		if change == nil || aws.ToString(change.ChangeSetId) != aws.ToString(stack.ChangeSetId) || aws.ToString(change.StackId) != aws.ToString(stack.StackId) || releaseID(&types.Stack{Parameters: change.Parameters}) != id || !sameTags(change.Tags, stack.Tags) {
			return fail("stack_update_other_release", fmt.Sprintf("stack %s is updating to another release or changed tags; wait for that operation before installing", name), nil)
		}
		token := aws.ToString(change.NextToken)
		if token == "" {
			break
		}
		if tokens[token] {
			return fail("change_set_invalid", "active update repeated a page token", nil)
		}
		tokens[token] = true
		in.NextToken = change.NextToken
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

// Initial attachment Adds are allowed only on the endpoint-only bootstrap path,
// whose exact-release inventory admission must still pass. Rotation is refused.
func safeSetupChanges(changes []types.Change, bootstrapCompletion bool) error {
	for _, change := range changes {
		r := change.ResourceChange
		if r == nil || !safeName(aws.ToString(r.ResourceType), 256) || !safeName(aws.ToString(r.LogicalResourceId), 256) || !safeName(string(r.Action), 64) {
			return fail("change_set_unsafe", "change set contains an unrecognized resource change; no update executed", nil)
		}
		kind, name := aws.ToString(r.ResourceType), aws.ToString(r.LogicalResourceId)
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
		if kind == "AWS::Lambda::Url" && r.Action == types.ChangeActionModify && !StableFunctionURL(r, changes) {
			return fail("change_set_unsafe", fmt.Sprintf("update could change the Function URL configuration/identity (%s); a separately reviewed migration is required", name), nil)
		}
		if kind == "AWS::SecretsManager::RotationSchedule" || (kind == "AWS::SecretsManager::SecretTargetAttachment" && !(bootstrapCompletion && r.Action == types.ChangeActionAdd)) {
			return fail("change_set_unsafe", fmt.Sprintf("update could write an existing secret through %s (%s); a separately reviewed migration is required", kind, name), nil)
		}
		if kind == "AWS::SecretsManager::Secret" && r.Action == types.ChangeActionModify && !preservesSecretValue(r) {
			return fail("change_set_unsafe", fmt.Sprintf("update could change the existing secret value (%s); a separately reviewed migration is required", name), nil)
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

// Secret value updates create a new version even without resource replacement.
// Require enough detail to rule out credential changes; scope alone identifies
// only resource attributes, not which properties will change.
func preservesSecretValue(r *types.ResourceChange) bool {
	if len(r.Details) == 0 && len(r.Scope) == 0 {
		return false
	}
	properties := false
	for _, detail := range r.Details {
		if detail.Target == nil || detail.Target.Attribute == "" {
			return false
		}
		if detail.Target.Attribute != types.ResourceAttributeProperties {
			continue
		}
		properties = true
		switch aws.ToString(detail.Target.Name) {
		case "", "SecretString", "GenerateSecretString":
			return false
		}
	}
	for _, scope := range r.Scope {
		if scope == types.ResourceAttributeProperties && !properties {
			return false
		}
	}
	return true
}

// StableFunctionURL reports a planned URL change that keeps its address.
// CloudFormation marks a URL conditional when the referenced function's tags
// or code change. A non-replaced Lambda function retains its unqualified ARN.
// Resolve only that exact dependency; reject all other URL property changes.
func StableFunctionURL(url *types.ResourceChange, changes []types.Change) bool {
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

func updateStack(ctx context.Context, api cloudFormationAPI, stack *types.Stack, input *cloudformation.CreateStackInput, id string) error {
	u, ok := api.(updateAPI)
	label := stackLabel(aws.ToString(stack.StackName))
	if !ok || (aws.ToString(input.TemplateBody) == "" && aws.ToString(input.TemplateURL) == "") {
		return fail("update_template_missing", fmt.Sprintf("updating %s requires a complete release template and change-set support", label), nil)
	}
	bootstrap, setup := api.(*bootstrapCloud)
	bootstrapCompletion := setup && aws.ToString(stack.StackName) == "MultiAgentReviewer" && isBootstrap(stack) && releaseID(stack) == id && bootstrap.release == id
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
		Parameters: updateParameters(stack.Parameters, append(append([]types.Parameter(nil), input.Parameters...), releaseParameter(id))), Tags: stack.Tags,
	})
	var exists *types.AlreadyExistsException
	if err != nil && !errors.As(err, &exists) {
		return planFailure(awsFailure(ctx, "change_set_create_failed", fmt.Sprintf("prepare update for %s (rerun to resume an uncertain request)", label), "CloudFormation", "CreateChangeSet", name, err))
	}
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
			return planFailure(fail("local_wait_interrupted", "setup stopped waiting for CloudFormation; retry setup with the same release to continue", ctx.Err()))
		case <-time.After(5 * time.Second):
		}
	}
	if aws.ToString(change.ChangeSetId) == "" {
		return planFailure(fail("change_set_invalid", "CloudFormation returned an update plan without an ID; retry setup", nil))
	}
	if aws.ToString(change.StackId) != aws.ToString(stack.StackId) {
		return planFailure(fail("change_set_mismatch", "update plan does not match the requested stack/release", nil))
	}
	// A rejected executable plan must not remain available for a console/API
	// execution that bypasses this installer's bootstrap admission checks.
	// The first page is protected by its status below; retain later-page evidence.
	executed := false
	rejectPlan := func(reason error) error {
		if executed {
			return planFailure(reason)
		}
		if change.ExecutionStatus != types.ExecutionStatusAvailable && change.ExecutionStatus != types.ExecutionStatusUnavailable {
			return planFailure(reason)
		}
		// Refusal must clear the executable plan even when the caller canceled
		// bootstrap validation. Retain correlation values, with a separate short bound.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if _, err := u.DeleteChangeSet(cleanupCtx, &cloudformation.DeleteChangeSetInput{StackName: stack.StackId, ChangeSetName: change.ChangeSetId}); err != nil {
			cleanup := awsFailure(cleanupCtx, "change_set_delete_failed", "delete rejected update plan", "CloudFormation", "DeleteChangeSet", name, err)
			return planFailure(fail("change_set_cleanup_failed", "update refused, but its unexecuted change set could not be deleted; do not execute it; inspect the change set and validation errors before retrying", errors.Join(reason, cleanup)))
		}
		return planFailure(reason)
	}
	if releaseID(&types.Stack{Parameters: change.Parameters}) != id || !sameTags(change.Tags, stack.Tags) {
		return rejectPlan(fail("change_set_mismatch", "update plan does not match the requested stack/release", nil))
	}
	changes := append([]types.Change(nil), change.Changes...)
	tokens := map[string]bool{}
	// Reconcile the latest valid observation, retaining any evidence of execution.
	firstExecuting := executionObserved(change.ExecutionStatus)
	executionStatus := change.ExecutionStatus
	for token := change.NextToken; token != nil && *token != ""; {
		if tokens[*token] {
			return rejectPlan(fail("change_set_invalid", "update plan repeated a page token", nil))
		}
		tokens[*token] = true
		page, err := u.DescribeChangeSet(ctx, &cloudformation.DescribeChangeSetInput{StackName: stack.StackId, ChangeSetName: aws.String(name), NextToken: token})
		if err != nil {
			return rejectPlan(awsFailure(ctx, "change_set_inspect_failed", "could not read the complete update plan", "CloudFormation", "DescribeChangeSet", name, err))
		}
		if page != nil && aws.ToString(page.ChangeSetId) == aws.ToString(change.ChangeSetId) && aws.ToString(page.StackId) == aws.ToString(stack.StackId) && executionObserved(page.ExecutionStatus) {
			executed = true
		}
		if page == nil || aws.ToString(page.ChangeSetId) != aws.ToString(change.ChangeSetId) || aws.ToString(page.StackId) != aws.ToString(stack.StackId) || releaseID(&types.Stack{Parameters: page.Parameters}) != id || !sameTags(page.Tags, stack.Tags) || page.Status != change.Status || !executionProgresses(executionStatus, page.ExecutionStatus) {
			return rejectPlan(fail("change_set_invalid", "CloudFormation returned a mismatched update-plan page", nil))
		}
		executionStatus = page.ExecutionStatus
		changes = append(changes, page.Changes...)
		token = page.NextToken
	}
	change.ExecutionStatus = executionStatus
	// Raw service reasons stay private. Use stack/change-set correlation to
	// inspect the owning account's CloudFormation events.
	reason := aws.ToString(change.StatusReason)
	if change.Status == types.ChangeSetStatusFailed && change.ExecutionStatus == types.ExecutionStatusUnavailable {
		// Delete only this unexecuted, identified failed plan. Never delete an
		// executing change set or a stack. A future retry can recreate the plan.
		if _, err := u.DeleteChangeSet(ctx, &cloudformation.DeleteChangeSetInput{StackName: stack.StackId, ChangeSetName: change.ChangeSetId}); err != nil {
			return planFailure(awsFailure(ctx, "change_set_delete_failed", "failed update plan could not be cleared for retry", "CloudFormation", "DeleteChangeSet", name, err))
		}
		if noChanges(reason) && len(changes) == 0 {
			current, err := findStack(ctx, api, aws.ToString(stack.StackId))
			if err != nil {
				return planFailure(err)
			}
			if releaseID(stack) == id && current != nil && sameTags(current.Tags, stack.Tags) && aws.ToString(current.StackId) == aws.ToString(stack.StackId) && !isBootstrap(current) && releaseID(current) == id && (current.StackStatus == types.StackStatusCreateComplete || current.StackStatus == types.StackStatusUpdateComplete || current.StackStatus == types.StackStatusUpdateRollbackComplete) {
				return nil
			}
			return planFailure(fail("change_set_empty_unconfirmed", "CloudFormation found nothing to update, but the stack is not at the requested release; nothing was changed, so you can retry", nil))
		}
		return planFailure(fail("change_set_failed", "CloudFormation could not plan the update; nothing was changed. Check the stack's change set events in CloudFormation, then retry", nil))
	}
	if change.Status == types.ChangeSetStatusCreateComplete && executionObserved(change.ExecutionStatus) {
		if !firstExecuting {
			if err := safeSetupChanges(changes, bootstrapCompletion); err != nil {
				return rejectPlan(err)
			}
			if aws.ToString(stack.StackName) == "MultiAgentReviewer" {
				if !setup {
					return rejectPlan(fail("bootstrap_completion_unavailable", "setup can only finish the MAR release it started; update an installed release from the MAR update page", nil))
				}
				if err := bootstrap.validateCompletion(ctx, stack, id); err != nil {
					return rejectPlan(err)
				}
			}
		}
		return nil
	}
	if change.Status != types.ChangeSetStatusCreateComplete || change.ExecutionStatus != types.ExecutionStatusAvailable {
		return planFailure(fail("change_set_not_executable", fmt.Sprintf("update plan is not executable (%s/%s); inspect the current stack operation", statusLabel(types.StackStatus(change.Status)), statusLabel(types.StackStatus(change.ExecutionStatus))), nil))
	}
	if err = safeSetupChanges(changes, bootstrapCompletion); err != nil {
		return rejectPlan(err)
	}
	// Refuse a plan if another operation changed the base stack while it built.
	current, err := findStack(ctx, api, aws.ToString(stack.StackId))
	if err != nil {
		return rejectPlan(err)
	}
	if current == nil || aws.ToString(current.StackId) != aws.ToString(stack.StackId) || current.StackStatus != stack.StackStatus || !aws.ToTime(current.LastUpdatedTime).Equal(aws.ToTime(stack.LastUpdatedTime)) || releaseID(current) != releaseID(stack) || isBootstrap(current) != isBootstrap(stack) || !sameTags(current.Tags, stack.Tags) {
		return rejectPlan(fail("stack_changed_during_plan", "the stack changed while MAR was preparing its update; retry setup", nil))
	}
	if aws.ToString(stack.StackName) == "MultiAgentReviewer" {
		if !setup {
			return rejectPlan(fail("bootstrap_completion_unavailable", "setup can only finish the MAR release it started; update an installed release from the MAR update page", nil))
		}
		if err := bootstrap.validateCompletion(ctx, stack, id); err != nil {
			return rejectPlan(err)
		}
		// Inventory reads can race another operation. Recheck the base before execution.
		latest, err := findStack(ctx, api, aws.ToString(stack.StackId))
		if err != nil {
			return rejectPlan(err)
		}
		if latest == nil || aws.ToString(latest.StackId) != aws.ToString(stack.StackId) || latest.StackStatus != stack.StackStatus || !aws.ToTime(latest.LastUpdatedTime).Equal(aws.ToTime(stack.LastUpdatedTime)) || releaseID(latest) != releaseID(stack) || isBootstrap(latest) != isBootstrap(stack) || !sameTags(latest.Tags, stack.Tags) {
			return rejectPlan(fail("stack_changed_during_validation", "the stack changed while MAR was checking it; nothing was updated, so retry setup", nil))
		}
	}
	logctx.Phase(ctx, "apply_change_set", "stack", logctx.CloudFormationID(aws.ToString(stack.StackId)), "change_set", logctx.CloudFormationID(aws.ToString(change.ChangeSetId)), "release_id", logctx.Token(id))
	_, err = u.ExecuteChangeSet(ctx, &cloudformation.ExecuteChangeSetInput{StackName: stack.StackId, ChangeSetName: change.ChangeSetId, ClientRequestToken: aws.String(name), DisableRollback: aws.Bool(false)})
	if err == nil {
		slog.InfoContext(ctx, "stack_apply_receipt", "operation", "apply_change_set", "outcome", "accepted", "stack", logctx.CloudFormationID(aws.ToString(stack.StackId)),
			"change_set", logctx.CloudFormationID(aws.ToString(change.ChangeSetId)), "release_id", logctx.Token(id))
	}
	if err != nil {
		return planFailure(awsFailure(ctx, "change_set_execute_unconfirmed", "AWS did not confirm that the update started, and it may be running; retry setup to check", "CloudFormation", "ExecuteChangeSet", name, err))
	}
	slog.InfoContext(ctx, "stack_update_started", "stack", label, "stack_id", aws.ToString(stack.StackId), "change_set", name, "release_id", id)
	return nil
}

func templateHasParameter(raw []byte, name string) bool {
	var parsed struct {
		Parameters map[string]json.RawMessage
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return false
	}
	_, ok := parsed.Parameters[name]
	return ok
}

func stackParameterValue(stack *types.Stack, name string) string {
	for _, p := range stack.Parameters {
		if aws.ToString(p.ParameterKey) == name {
			return aws.ToString(p.ParameterValue)
		}
	}
	return ""
}

func safeHistoryProtectionChanges(changes []types.Change) error {
	for _, change := range changes {
		r := change.ResourceChange
		if r == nil || aws.ToString(r.ResourceType) != "AWS::RDS::DBCluster" || r.Action != types.ChangeActionModify || r.Replacement != types.ReplacementFalse {
			return fail("change_set_unsafe", "enabling history deletion protection may only modify the Aurora cluster in place; inspect the change set before retrying", nil)
		}
	}
	return nil
}

func ensureHistoryDeletionProtection(ctx context.Context, api cloudFormationAPI, applicationTemplate []byte, bundleID string) error {
	if !templateHasParameter(applicationTemplate, "HistoryDeletionProtection") {
		return nil
	}
	stack, err := findStack(ctx, api, "MultiAgentReviewer")
	if err != nil {
		return err
	}
	if stack == nil {
		return fail("stack_disappeared", "application stack disappeared before enabling history deletion protection", nil)
	}
	if err = checkStack(stack, bundleID); err != nil {
		return err
	}
	if updating(stack) {
		if err = checkPendingUpdate(ctx, api, stack, bundleID); err != nil {
			return withStack(err, aws.ToString(stack.StackId), aws.ToString(stack.ChangeSetId))
		}
		if stack, err = waitForProtectionUpdate(ctx, api, stack, bundleID, false); err != nil {
			return err
		}
	}
	if isBootstrap(stack) {
		return fail("bootstrap_incomplete", "the first setup step has not finished creating the application; retry setup", nil)
	}
	if stackParameterValue(stack, "HistoryDeletionProtection") != "false" {
		return nil
	}
	u, ok := api.(updateAPI)
	if !ok {
		return fail("update_template_missing", "enabling history deletion protection requires CloudFormation change-set support", nil)
	}
	stamp := aws.ToTime(stack.CreationTime)
	if stack.LastUpdatedTime != nil {
		stamp = *stack.LastUpdatedTime
	}
	sum := sha256.Sum256([]byte("protect-history" + bundleID + aws.ToString(stack.StackId) + stamp.UTC().Format(time.RFC3339Nano)))
	name := fmt.Sprintf("mar-%x", sum)
	planFailure := func(err error) error {
		return withStack(err, aws.ToString(stack.StackId), name)
	}
	_, err = u.CreateChangeSet(ctx, &cloudformation.CreateChangeSetInput{
		StackName:           stack.StackId,
		ChangeSetName:       aws.String(name),
		ChangeSetType:       types.ChangeSetTypeUpdate,
		Description:         aws.String("mar history deletion protection " + bundleID),
		UsePreviousTemplate: aws.Bool(true),
		Capabilities:        []types.Capability{types.CapabilityCapabilityIam},
		Parameters: updateParameters(stack.Parameters, []types.Parameter{
			{ParameterKey: aws.String("HistoryDeletionProtection"), ParameterValue: aws.String("true")},
			releaseParameter(bundleID),
		}),
		Tags: stack.Tags,
	})
	var exists *types.AlreadyExistsException
	if err != nil && !errors.As(err, &exists) {
		return planFailure(awsFailure(ctx, "change_set_create_failed", "prepare history deletion protection update (rerun to resume an uncertain request)", "CloudFormation", "CreateChangeSet", name, err))
	}
	var change *cloudformation.DescribeChangeSetOutput
	for {
		change, err = u.DescribeChangeSet(ctx, &cloudformation.DescribeChangeSetInput{StackName: stack.StackId, ChangeSetName: aws.String(name)})
		if err != nil {
			return planFailure(awsFailure(ctx, "change_set_inspect_failed", "inspect history deletion protection plan", "CloudFormation", "DescribeChangeSet", name, err))
		}
		if change == nil {
			return planFailure(fail("change_set_invalid", "CloudFormation returned no history deletion protection plan", nil))
		}
		if change.Status != types.ChangeSetStatusCreatePending && change.Status != types.ChangeSetStatusCreateInProgress {
			break
		}
		select {
		case <-ctx.Done():
			return planFailure(fail("local_wait_interrupted", "setup stopped waiting for CloudFormation; retry setup with the same release to continue", ctx.Err()))
		case <-time.After(5 * time.Second):
		}
	}
	if aws.ToString(change.ChangeSetId) == "" || aws.ToString(change.StackId) != aws.ToString(stack.StackId) {
		return planFailure(fail("change_set_mismatch", "history deletion protection plan does not match the application stack", nil))
	}
	executed := executionObserved(change.ExecutionStatus)
	changes := append([]types.Change(nil), change.Changes...)
	executionStatus := change.ExecutionStatus
	tokens := map[string]bool{}
	rejectPlan := func(reason error) error {
		if executed || (change.ExecutionStatus != types.ExecutionStatusAvailable && change.ExecutionStatus != types.ExecutionStatusUnavailable) {
			return planFailure(reason)
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if _, err := u.DeleteChangeSet(cleanupCtx, &cloudformation.DeleteChangeSetInput{StackName: stack.StackId, ChangeSetName: change.ChangeSetId}); err != nil {
			cleanup := awsFailure(cleanupCtx, "change_set_delete_failed", "delete rejected history deletion protection plan", "CloudFormation", "DeleteChangeSet", name, err)
			return planFailure(fail("change_set_cleanup_failed", "history deletion protection plan was refused, and its unexecuted change set could not be deleted", errors.Join(reason, cleanup)))
		}
		return planFailure(reason)
	}
	for token := change.NextToken; token != nil && *token != ""; {
		if tokens[*token] {
			return rejectPlan(fail("change_set_invalid", "history deletion protection plan repeated a page token", nil))
		}
		tokens[*token] = true
		page, err := u.DescribeChangeSet(ctx, &cloudformation.DescribeChangeSetInput{StackName: stack.StackId, ChangeSetName: aws.String(name), NextToken: token})
		if err != nil {
			return rejectPlan(awsFailure(ctx, "change_set_inspect_failed", "could not read the complete history deletion protection plan", "CloudFormation", "DescribeChangeSet", name, err))
		}
		if page != nil && executionObserved(page.ExecutionStatus) {
			executed = true
		}
		if page == nil || aws.ToString(page.ChangeSetId) != aws.ToString(change.ChangeSetId) || aws.ToString(page.StackId) != aws.ToString(stack.StackId) || page.Status != change.Status || !executionProgresses(executionStatus, page.ExecutionStatus) {
			return rejectPlan(fail("change_set_invalid", "CloudFormation returned a mismatched history deletion protection page", nil))
		}
		executionStatus = page.ExecutionStatus
		changes = append(changes, page.Changes...)
		token = page.NextToken
	}
	change.ExecutionStatus = executionStatus
	if change.Status == types.ChangeSetStatusFailed && change.ExecutionStatus == types.ExecutionStatusUnavailable {
		if _, err := u.DeleteChangeSet(ctx, &cloudformation.DeleteChangeSetInput{StackName: stack.StackId, ChangeSetName: change.ChangeSetId}); err != nil {
			return planFailure(awsFailure(ctx, "change_set_delete_failed", "failed history deletion protection plan could not be cleared", "CloudFormation", "DeleteChangeSet", name, err))
		}
		if noChanges(aws.ToString(change.StatusReason)) && len(changes) == 0 {
			current, err := findStack(ctx, api, aws.ToString(stack.StackId))
			if err != nil {
				return planFailure(err)
			}
			if current != nil && stackParameterValue(current, "HistoryDeletionProtection") == "true" {
				return nil
			}
		}
		return planFailure(fail("change_set_failed", "history deletion protection update failed; inspect CloudFormation events before retrying", nil))
	}
	if err = safeSetupChanges(changes, false); err != nil {
		return rejectPlan(err)
	}
	if err = safeHistoryProtectionChanges(changes); err != nil {
		return rejectPlan(err)
	}
	if !executionObserved(change.ExecutionStatus) {
		if change.Status != types.ChangeSetStatusCreateComplete || change.ExecutionStatus != types.ExecutionStatusAvailable {
			return planFailure(fail("change_set_not_executable", "history deletion protection plan is not executable; inspect CloudFormation", nil))
		}
		if _, err = u.ExecuteChangeSet(ctx, &cloudformation.ExecuteChangeSetInput{StackName: stack.StackId, ChangeSetName: change.ChangeSetId, ClientRequestToken: aws.String(name), DisableRollback: aws.Bool(false)}); err != nil {
			return planFailure(awsFailure(ctx, "change_set_execute_unconfirmed", "AWS did not confirm that turning on deletion protection for review history started; retry setup to check", "CloudFormation", "ExecuteChangeSet", name, err))
		}
	}
	updated, err := waitForProtectionUpdate(ctx, api, stack, bundleID, true)
	if err != nil {
		return err
	}
	if stackParameterValue(updated, "HistoryDeletionProtection") == "false" {
		return planFailure(fail("history_deletion_protection_not_enabled", "history deletion protection remained disabled after updating the application stack", nil))
	}
	return nil
}

func waitForProtectionUpdate(ctx context.Context, api cloudFormationAPI, initial *types.Stack, bundleID string, started bool) (*types.Stack, error) {
	identity := aws.ToString(initial.StackId)
	for {
		current, err := findStack(ctx, api, identity)
		if err != nil {
			return nil, err
		}
		if current == nil {
			return nil, &Error{Reason: "stack_disappeared", Message: "application stack disappeared during history deletion protection update", StackID: identity}
		}
		if err = checkStack(current, bundleID); err != nil {
			return nil, withStack(err, identity, aws.ToString(current.ChangeSetId))
		}
		if updating(current) {
			if err = checkPendingUpdate(ctx, api, current, bundleID); err != nil {
				return nil, withStack(err, identity, aws.ToString(current.ChangeSetId))
			}
		} else {
			stale := started && current.StackStatus == initial.StackStatus && aws.ToTime(current.LastUpdatedTime).Equal(aws.ToTime(initial.LastUpdatedTime)) && aws.ToString(current.ChangeSetId) == aws.ToString(initial.ChangeSetId) && stackParameterValue(current, "HistoryDeletionProtection") == stackParameterValue(initial, "HistoryDeletionProtection")
			if !stale {
				if current.StackStatus == types.StackStatusUpdateRollbackComplete {
					return nil, withStack(fail("stack_rolled_back", "history deletion protection update rolled back; inspect CloudFormation events before retrying", nil), identity, aws.ToString(current.ChangeSetId))
				}
				if current.StackStatus == types.StackStatusCreateComplete || current.StackStatus == types.StackStatusUpdateComplete {
					return current, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil, &Error{Reason: "local_wait_interrupted", Message: "setup stopped waiting, but AWS is still working; retry setup to check the result", StackID: identity, Cause: ctx.Err()}
		case <-time.After(stackPollInterval):
		}
	}
}
