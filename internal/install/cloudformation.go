package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/smithy-go"
)

var stackPollInterval = 10 * time.Second

type cloudFormationAPI interface {
	DescribeStacks(context.Context, *cloudformation.DescribeStacksInput, ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error)
	CreateStack(context.Context, *cloudformation.CreateStackInput, ...func(*cloudformation.Options)) (*cloudformation.CreateStackOutput, error)
	DescribeStackEvents(context.Context, *cloudformation.DescribeStackEventsInput, ...func(*cloudformation.Options)) (*cloudformation.DescribeStackEventsOutput, error)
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
	if tags["mar:managed-by"] != "mar" || tags["mar:release-id"] == "" {
		return &Error{Reason: "stack_not_owned", Message: fmt.Sprintf("stack %s is not owned by mar; refusing to adopt it", name), StackID: aws.ToString(stack.StackId)}
	}
	if stack.StackStatus == types.StackStatusCreateInProgress && releaseID(stack) != bundleID {
		return &Error{Reason: "stack_create_other_release", Message: fmt.Sprintf("stack %s is being created by another release; wait for it to finish", name), StackID: aws.ToString(stack.StackId)}
	}
	switch stack.StackStatus {
	case types.StackStatusCreateComplete, types.StackStatusUpdateComplete, types.StackStatusCreateInProgress, types.StackStatusUpdateInProgress, types.StackStatusUpdateCompleteCleanupInProgress, types.StackStatusUpdateRollbackInProgress, types.StackStatusUpdateRollbackCompleteCleanupInProgress, types.StackStatusUpdateRollbackComplete:
		return nil
	default:
		return &Error{Reason: "stack_failed_state", Message: fmt.Sprintf("stack %s is %s; inspect its CloudFormation events and resolve the failed deployment before rerunning (mar will not delete it)", name, statusLabel(stack.StackStatus)), StackID: aws.ToString(stack.StackId)}
	}
}

func ensureStack(ctx context.Context, api cloudFormationAPI, input *cloudformation.CreateStackInput, bundleID string, out io.Writer) (map[string]string, error) {
	stack, err := findStack(ctx, api, aws.ToString(input.StackName))
	if err != nil {
		return nil, err
	}
	initial := stack
	identity := ""
	if stack != nil {
		identity = aws.ToString(stack.StackId)
	}
	startedUpdate := false
	if stack == nil {
		input.Tags = []types.Tag{{Key: aws.String("mar:managed-by"), Value: aws.String("mar")}, {Key: aws.String("mar:release-id"), Value: aws.String(bundleID)}}
		fmt.Fprintln(out, "Creating", aws.ToString(input.StackName))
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
	} else if !updating(stack) && releaseID(stack) != bundleID {
		if err = updateStack(ctx, api, stack, input, bundleID, out); err != nil {
			return nil, withStack(err, identity, "")
		}
		startedUpdate = true
	}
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
			fmt.Fprintln(out, aws.ToString(input.StackName), stack.StackStatus)
			slog.InfoContext(ctx, "stack_status", "stack", name, "stack_id", aws.ToString(stack.StackId), "status", statusLabel(stack.StackStatus), "release_id", releaseID(stack), "change_set", aws.ToString(stack.ChangeSetId))
			previous = stack.StackStatus
		}
		err = checkStack(stack, bundleID)
		if identity != "" && aws.ToString(stack.StackId) != identity {
			err = fail("stack_replaced", fmt.Sprintf("stack %s was replaced during deployment; refusing to report its outputs", name), nil)
		} else if identity == "" {
			identity = aws.ToString(stack.StackId)
		}
		staleObservation := startedUpdate && initial != nil && stack.StackStatus == initial.StackStatus && aws.ToTime(stack.LastUpdatedTime).Equal(aws.ToTime(initial.LastUpdatedTime)) && aws.ToString(stack.ChangeSetId) == aws.ToString(initial.ChangeSetId) && releaseID(stack) == releaseID(initial)
		if err == nil && updating(stack) {
			err = checkPendingUpdate(ctx, api, stack, bundleID)
		}
		if !staleObservation && stack.StackStatus == types.StackStatusUpdateRollbackComplete && releaseID(stack) != bundleID {
			err = fail("stack_rolled_back", fmt.Sprintf("stack %s update rolled back; requested release is not installed", name), nil)
		}
		if initial != nil && releaseID(stack) != bundleID && releaseID(stack) != releaseID(initial) {
			err = fail("stack_update_other_release", fmt.Sprintf("stack %s now belongs to a different release; refusing to claim update success", name), nil)
		}
		if err != nil {
			// CloudFormation's failure reasons are shown to the operator, whose
			// account produced them; they are not copied into logs or errors.
			events, eventErr := api.DescribeStackEvents(ctx, &cloudformation.DescribeStackEventsInput{StackName: stack.StackId})
			if eventErr != nil {
				eventErr = awsFailure(ctx, "stack_events_unavailable", "stack failure events could not be retrieved", "CloudFormation", "DescribeStackEvents", name, eventErr)
				fmt.Fprintln(out, "Could not retrieve failure events:", eventErr)
			} else {
				for _, event := range events.StackEvents {
					if strings.HasSuffix(string(event.ResourceStatus), "FAILED") {
						fmt.Fprintf(out, "%s: %s\n", aws.ToString(event.LogicalResourceId), aws.ToString(event.ResourceStatusReason))
					}
				}
			}
			return nil, withStack(err, aws.ToString(stack.StackId), aws.ToString(stack.ChangeSetId))
		}
		if (stack.StackStatus == types.StackStatusCreateComplete || stack.StackStatus == types.StackStatusUpdateComplete || stack.StackStatus == types.StackStatusUpdateRollbackComplete) && releaseID(stack) == bundleID {
			if initial != nil && aws.ToString(stack.StackName) == "MultiAgentReviewer" {
				lifecycle, ok := api.(releaseLifecycle)
				if !ok {
					return nil, withStack(fail("release_reporting_unavailable", "application release requires interruption reporting support", nil), identity, "")
				}
				if err := lifecycle.reportInterruptions(ctx, stack, out); err != nil {
					return nil, withStack(err, identity, aws.ToString(stack.ChangeSetId))
				}
			}
			result := map[string]string{}
			for _, v := range stack.Outputs {
				result[aws.ToString(v.OutputKey)] = aws.ToString(v.OutputValue)
			}
			return result, nil
		}
		select {
		case <-ctx.Done():
			return nil, &Error{Reason: "local_wait_interrupted", Message: "local wait interrupted; AWS deployment continues", StackID: identity, Cause: ctx.Err()}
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
