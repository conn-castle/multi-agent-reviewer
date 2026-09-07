package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/smithy-go"
)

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
		return nil, fmt.Errorf("inspect stack %s: %w", name, err)
	}
	if len(out.Stacks) != 1 {
		return nil, fmt.Errorf("expected one stack for %s", name)
	}
	return &out.Stacks[0], nil
}

func checkStack(stack *types.Stack, bundleID string) error {
	tags := map[string]string{}
	for _, t := range stack.Tags {
		tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	if tags["mar:managed-by"] != "mar" || tags["mar:release-id"] != bundleID {
		return fmt.Errorf("stack %s is not owned by this exact mar release; refusing to adopt or upgrade it", aws.ToString(stack.StackName))
	}
	switch stack.StackStatus {
	case types.StackStatusCreateComplete, types.StackStatusUpdateComplete, types.StackStatusCreateInProgress:
		return nil
	default:
		return fmt.Errorf("stack %s is %s; inspect its CloudFormation events and resolve the failed deployment before rerunning (mar will not delete it)", aws.ToString(stack.StackName), stack.StackStatus)
	}
}

func ensureStack(ctx context.Context, api cloudFormationAPI, input *cloudformation.CreateStackInput, bundleID string, out io.Writer) (map[string]string, error) {
	stack, err := findStack(ctx, api, aws.ToString(input.StackName))
	if err != nil {
		return nil, err
	}
	if stack == nil {
		input.Tags = []types.Tag{{Key: aws.String("mar:managed-by"), Value: aws.String("mar")}, {Key: aws.String("mar:release-id"), Value: aws.String(bundleID)}}
		fmt.Fprintln(out, "Creating", aws.ToString(input.StackName))
		_, err = api.CreateStack(ctx, input)
		if err != nil {
			return nil, fmt.Errorf("create stack %s: %w", aws.ToString(input.StackName), err)
		}
	} else if err = checkStack(stack, bundleID); err != nil {
		return nil, err
	}
	previous := types.StackStatus("")
	for {
		stack, err = findStack(ctx, api, aws.ToString(input.StackName))
		if err != nil {
			return nil, err
		}
		if stack == nil {
			return nil, fmt.Errorf("stack disappeared during deployment")
		}
		if stack.StackStatus != previous {
			fmt.Fprintln(out, aws.ToString(input.StackName), stack.StackStatus)
			previous = stack.StackStatus
		}
		if err = checkStack(stack, bundleID); err != nil {
			events, eventErr := api.DescribeStackEvents(ctx, &cloudformation.DescribeStackEventsInput{StackName: stack.StackId})
			if eventErr != nil {
				fmt.Fprintln(out, "Could not retrieve failure events:", eventErr)
			} else {
				for _, event := range events.StackEvents {
					if strings.HasSuffix(string(event.ResourceStatus), "FAILED") {
						fmt.Fprintf(out, "%s: %s\n", aws.ToString(event.LogicalResourceId), aws.ToString(event.ResourceStatusReason))
					}
				}
			}
			return nil, err
		}
		if stack.StackStatus == types.StackStatusCreateComplete || stack.StackStatus == types.StackStatusUpdateComplete {
			result := map[string]string{}
			for _, v := range stack.Outputs {
				result[aws.ToString(v.OutputKey)] = aws.ToString(v.OutputValue)
			}
			return result, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("local wait interrupted; AWS deployment continues: %w", ctx.Err())
		case <-time.After(10 * time.Second):
		}
	}
}
