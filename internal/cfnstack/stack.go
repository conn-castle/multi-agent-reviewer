// Package cfnstack provides read-only CloudFormation stack access.
package cfnstack

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/smithy-go"
)

type Reader interface {
	DescribeStacks(context.Context, *cloudformation.DescribeStacksInput, ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error)
}

// Describe preserves service errors for caller-specific diagnostics and retries.
// A nil stack without an error means the response did not identify exactly one stack.
func Describe(ctx context.Context, api Reader, name string) (*types.Stack, error) {
	out, err := api.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: aws.String(name)})
	if out == nil || len(out.Stacks) != 1 {
		return nil, err
	}
	return &out.Stacks[0], err
}

func Missing(err error) bool {
	var api smithy.APIError
	return errors.As(err, &api) && api.ErrorCode() == "ValidationError" && strings.Contains(api.ErrorMessage(), "does not exist")
}

func Managed(stack *types.Stack) bool {
	return stack != nil && slices.ContainsFunc(stack.Tags, func(tag types.Tag) bool {
		return aws.ToString(tag.Key) == "mar:managed-by" && aws.ToString(tag.Value) == "mar"
	})
}

// Outputs is empty for a nil stack.
func Outputs(stack *types.Stack) map[string]string {
	values := map[string]string{}
	if stack != nil {
		for _, o := range stack.Outputs {
			values[aws.ToString(o.OutputKey)] = aws.ToString(o.OutputValue)
		}
	}
	return values
}

// Parameters is empty for a nil stack.
func Parameters(stack *types.Stack) map[string]string {
	values := map[string]string{}
	if stack != nil {
		for _, p := range stack.Parameters {
			values[aws.ToString(p.ParameterKey)] = aws.ToString(p.ParameterValue)
		}
	}
	return values
}
