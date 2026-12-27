package install

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/releaseidentity"
)

var stackPollInterval = 10 * time.Second

type cloudFormationAPI interface {
	DescribeStacks(context.Context, *cloudformation.DescribeStacksInput, ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error)
	CreateStack(context.Context, *cloudformation.CreateStackInput, ...func(*cloudformation.Options)) (*cloudformation.CreateStackOutput, error)
}

func findStack(ctx context.Context, api cloudFormationAPI, name string) (*types.Stack, error) {
	out, err := api.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: aws.String(name)})
	if err != nil {
		var ae smithy.APIError
		if errors.As(err, &ae) && ae.ErrorCode() == "ValidationError" && strings.Contains(ae.ErrorMessage(), "does not exist") {
			return nil, nil
		}
		return nil, awsFailure(ctx, "stack_inspect_failed", "inspect stack "+stackLabel(name), "CloudFormation", "DescribeStacks", stackLabel(name), err)
	}
	if len(out.Stacks) != 1 {
		return nil, fail("stack_inspect_failed", "expected one stack for "+stackLabel(name), nil)
	}
	return &out.Stacks[0], nil
}

func checkStack(stack *types.Stack, bundleID string) error {
	tags := map[string]string{}
	for _, t := range stack.Tags {
		tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	name := stackLabel(aws.ToString(stack.StackName))
	if tags["mar:managed-by"] != "mar" {
		return &Error{Reason: "stack_not_owned", Message: fmt.Sprintf("stack %s is not tagged as a MAR stack, so MAR will not change it", name), StackID: aws.ToString(stack.StackId)}
	}
	if _, err := readReleaseID(stack.Parameters); err != nil {
		return withStack(err, aws.ToString(stack.StackId), "")
	}
	if stack.StackStatus == types.StackStatusCreateInProgress && releaseID(stack) != bundleID {
		return &Error{Reason: "stack_create_other_release", Message: fmt.Sprintf("stack %s is being created by another release; wait for it to finish", name), StackID: aws.ToString(stack.StackId)}
	}
	switch stack.StackStatus {
	case types.StackStatusCreateComplete, types.StackStatusUpdateComplete, types.StackStatusCreateInProgress, types.StackStatusUpdateInProgress, types.StackStatusUpdateCompleteCleanupInProgress, types.StackStatusUpdateRollbackInProgress, types.StackStatusUpdateRollbackCompleteCleanupInProgress, types.StackStatusUpdateRollbackComplete:
		return nil
	default:
		return &Error{Reason: "stack_failed_state", Message: fmt.Sprintf("stack %s is %s; inspect its CloudFormation events and resolve the failed deployment before rerunning (browser setup will not delete it)", name, statusLabel(stack.StackStatus)), StackID: aws.ToString(stack.StackId)}
	}
}

func ensureStack(ctx context.Context, api cloudFormationAPI, input *cloudformation.CreateStackInput, bundleID string, completing bool, onCreate ...types.Parameter) (map[string]string, error) {
	return ensureStackObserved(ctx, api, input, bundleID, completing, nil, onCreate...)
}

// Carry the browser's first observation into the join, including failures that
// finish before this function takes its own snapshot.
func ensureStackObserved(ctx context.Context, api cloudFormationAPI, input *cloudformation.CreateStackInput, bundleID string, completing bool, observed *types.Stack, onCreate ...types.Parameter) (map[string]string, error) {
	if !releaseidentity.Valid(bundleID) {
		return nil, fail("release_identity_invalid", "the requested release ID must be a lowercase SHA-256 value", nil)
	}
	stack, err := findStack(ctx, api, aws.ToString(input.StackName))
	if err != nil {
		return nil, err
	}
	if err := checkJoinedUpdate(observed, stack); err != nil {
		return nil, err
	}
	request := *input
	input = &request
	initial := stack
	identity := ""
	if stack != nil {
		identity = aws.ToString(stack.StackId)
	}
	observedUpdate := stack != nil && updating(stack) || observed != nil && updating(observed)
	startedUpdate := false
	if stack == nil {
		// Apply initial settings only after confirming the stack is absent.
		parameters := append(append([]types.Parameter(nil), input.Parameters...), onCreate...)
		input.Parameters = updateParameters(nil, append(parameters, releaseParameter(bundleID)))
		input.Tags = []types.Tag{{Key: aws.String("mar:managed-by"), Value: aws.String("mar")}}
		logctx.Phase(ctx, "create_stack", "stack", logctx.Token(aws.ToString(input.StackName)))
		created, createErr := api.CreateStack(ctx, input)
		if createErr != nil {
			return nil, awsFailure(ctx, "stack_create_failed", "create stack "+stackLabel(aws.ToString(input.StackName)), "CloudFormation", "CreateStack", stackLabel(aws.ToString(input.StackName)), createErr)
		}
		if created != nil {
			identity = aws.ToString(created.StackId)
		}
	} else if err = checkStack(stack, bundleID); err != nil {
		return nil, err
	} else if err = checkPendingUpdate(ctx, api, stack, bundleID); err != nil {
		return nil, withStack(err, identity, aws.ToString(stack.ChangeSetId))
	} else if !updating(stack) && (releaseID(stack) != bundleID || completing && isBootstrap(stack)) {
		if err = updateStack(ctx, api, stack, input, bundleID); err != nil {
			return nil, withStack(err, identity, "")
		}
		startedUpdate = true
	}
	observedUpdate = observedUpdate || startedUpdate
	previous := types.StackStatus("")
	for {
		lookup := aws.ToString(input.StackName)
		if identity != "" {
			lookup = identity
		}
		stack, err = findStack(ctx, api, lookup)
		if err != nil {
			return nil, err
		}
		if stack == nil {
			return nil, &Error{Reason: "stack_disappeared", Message: "stack disappeared during deployment", StackID: identity}
		}
		name := stackLabel(aws.ToString(input.StackName))
		if stack.StackStatus != previous {
			slog.DebugContext(ctx, "stack_status", "stack", name, "stack_id", aws.ToString(stack.StackId), "status", statusLabel(stack.StackStatus), "release_id", releaseID(stack), "change_set", aws.ToString(stack.ChangeSetId))
			previous = stack.StackStatus
		}
		err = checkStack(stack, bundleID)
		if identity != "" && aws.ToString(stack.StackId) != identity {
			err = fail("stack_replaced", fmt.Sprintf("stack %s was replaced by another stack during setup; check it in CloudFormation before retrying", name), nil)
		} else if identity == "" {
			identity = aws.ToString(stack.StackId)
		}
		staleObservation := startedUpdate && initial != nil && stack.StackStatus == initial.StackStatus && aws.ToTime(stack.LastUpdatedTime).Equal(aws.ToTime(initial.LastUpdatedTime)) && aws.ToString(stack.ChangeSetId) == aws.ToString(initial.ChangeSetId) && releaseID(stack) == releaseID(initial)
		observedUpdate = observedUpdate || updating(stack)
		if err == nil && updating(stack) {
			err = checkPendingUpdate(ctx, api, stack, bundleID)
		}
		if !staleObservation && stack.StackStatus == types.StackStatusUpdateRollbackComplete && (observedUpdate || releaseID(stack) != bundleID || completing && isBootstrap(stack)) {
			err = fail("stack_rolled_back", fmt.Sprintf("stack %s update rolled back; inspect its CloudFormation events before retrying", name), nil)
		}
		if initial != nil && releaseID(stack) != bundleID && releaseID(stack) != releaseID(initial) {
			err = fail("stack_update_other_release", fmt.Sprintf("stack %s was changed to a different MAR release during the update; check it in CloudFormation before retrying", name), nil)
		}
		if err != nil {
			// Raw AWS failure reasons remain in private CloudFormation events.
			return nil, withStack(err, aws.ToString(stack.StackId), aws.ToString(stack.ChangeSetId))
		}
		if (stack.StackStatus == types.StackStatusCreateComplete || stack.StackStatus == types.StackStatusUpdateComplete || stack.StackStatus == types.StackStatusUpdateRollbackComplete) && releaseID(stack) == bundleID && !staleObservation && (!completing || !isBootstrap(stack)) {
			if initial != nil && !sameTags(initial.Tags, stack.Tags) {
				return nil, withStack(fail("stack_tags_changed", "stack tags changed during deployment", nil), identity, aws.ToString(stack.ChangeSetId))
			}
			if err := preserveBootstrapOutputs(observed, stackOutputs(stack)); err != nil {
				return nil, withStack(err, identity, aws.ToString(stack.ChangeSetId))
			}
			if err := preserveBootstrapOutputs(initial, stackOutputs(stack)); err != nil {
				return nil, withStack(err, identity, aws.ToString(stack.ChangeSetId))
			}
			return stackOutputs(stack), nil
		}
		select {
		case <-ctx.Done():
			return nil, &Error{Reason: "local_wait_interrupted", Message: "setup stopped waiting, but AWS is still working; retry setup to check the result", StackID: identity, Cause: ctx.Err()}
		case <-time.After(stackPollInterval):
		}
	}
}

// stackLabel and statusLabel keep CloudFormation-supplied names in messages
// and logs only when they have the documented shape.
func stackLabel(name string) string {
	if safeName(name, 256) {
		return name
	}
	return "(unrecognized stack)"
}

func statusLabel(status types.StackStatus) string {
	if safeName(string(status), 64) {
		return string(status)
	}
	return "UNRECOGNIZED"
}

func safeName(value string, max int) bool {
	return value != "" && len(value) <= max && strings.IndexFunc(value, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_-:/.", r))
	}) < 0
}

func stackOutputs(stack *types.Stack) map[string]string {
	outputs := map[string]string{}
	for _, output := range stack.Outputs {
		outputs[aws.ToString(output.OutputKey)] = aws.ToString(output.OutputValue)
	}
	return outputs
}
func preserveBootstrapOutputs(initial *types.Stack, after map[string]string) error {
	if initial == nil {
		return nil
	}
	return preservePermanentOutputs(stackOutputs(initial), after)
}

func preservePermanentOutputs(before, after map[string]string) error {
	for _, key := range []string{"ManagementUrl", "WebhookUrl", "ManagementAuthTable"} {
		if before[key] != "" && strings.TrimRight(before[key], "/") != strings.TrimRight(after[key], "/") {
			return fail("bootstrap_endpoint_changed", "setup changed a dashboard address, webhook address or sign-in table that must stay the same; keep the saved setup records and check the original installation", nil)
		}
	}
	return nil
}

// Preserve failures observed across the browser's initial inspection and join.
func checkJoinedUpdate(initial, current *types.Stack) error {
	if initial == nil || !updating(initial) {
		return nil
	}
	if current == nil || aws.ToString(current.StackId) != aws.ToString(initial.StackId) {
		return withStack(fail("stack_replaced", "the application stack was removed or replaced while MAR was waiting for its update; check it in CloudFormation", nil), aws.ToString(initial.StackId), "")
	}
	if err := checkStack(current, releaseID(initial)); err != nil {
		return err
	}
	if current.StackStatus == types.StackStatusUpdateRollbackComplete {
		return withStack(fail("stack_rolled_back", "the application update failed and CloudFormation restored the previous version; check the stack events before retrying", nil), aws.ToString(current.StackId), aws.ToString(current.ChangeSetId))
	}
	return nil
}
