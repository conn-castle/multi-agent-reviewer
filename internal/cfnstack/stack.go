// Package cfnstack provides read-only CloudFormation stack access.
package cfnstack

import (
	"context"
	"errors"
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

const managedBy = "mar:managed-by"

func ManagedTag(tag types.Tag) bool {
	return aws.ToString(tag.Key) == managedBy && aws.ToString(tag.Value) == "mar"
}

func Managed(stack *types.Stack) bool {
	for i := len(stack.Tags) - 1; i >= 0; i-- {
		if aws.ToString(stack.Tags[i].Key) == managedBy {
			return ManagedTag(stack.Tags[i])
		}
	}
	return false
}

func Output(stack *types.Stack, key string) string {
	if stack != nil {
		for _, o := range stack.Outputs {
			if aws.ToString(o.OutputKey) == key {
				return aws.ToString(o.OutputValue)
			}
		}
	}
	return ""
}

func Outputs(stack *types.Stack) map[string]string {
	values := map[string]string{}
	for _, o := range stack.Outputs {
		values[aws.ToString(o.OutputKey)] = aws.ToString(o.OutputValue)
	}
	return values
}

func Parameter(stack *types.Stack, key string) string {
	for _, p := range stack.Parameters {
		if aws.ToString(p.ParameterKey) == key {
			return aws.ToString(p.ParameterValue)
		}
	}
	return ""
}

func Parameters(stack *types.Stack) map[string]string {
	values := map[string]string{}
	for _, p := range stack.Parameters {
		values[aws.ToString(p.ParameterKey)] = aws.ToString(p.ParameterValue)
	}
	return values
}
