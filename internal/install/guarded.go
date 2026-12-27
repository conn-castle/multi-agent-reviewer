package install

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
)

// GuardedAPI is the CloudFormation surface for reading an installed stack's
// identity.
type GuardedAPI interface {
	updateAPI
	ListStackResources(context.Context, *cloudformation.ListStackResourcesInput, ...func(*cloudformation.Options)) (*cloudformation.ListStackResourcesOutput, error)
}
type StackIdentity struct {
	ID         string            `json:"id"`
	Release    string            `json:"release"`
	Revision   string            `json:"revision"`
	Outputs    map[string]string `json:"outputs"`
	Resources  map[string]string `json:"resources"`
	Parameters []types.Parameter `json:"parameters"`
	Tags       []types.Tag       `json:"tags"`
}

func StackRevision(stack *types.Stack) string {
	stamp := aws.ToTime(stack.CreationTime)
	if stack.LastUpdatedTime != nil {
		stamp = *stack.LastUpdatedTime
	}
	return stamp.UTC().Format(time.RFC3339Nano)
}
func InspectIdentity(ctx context.Context, api GuardedAPI, id string) (StackIdentity, error) {
	stack, e := findStack(ctx, api, id)
	if e != nil {
		return StackIdentity{}, e
	}
	return inspectStackIdentity(ctx, api, id, stack)
}

// Use one native snapshot for status admission and identity inspection.
func inspectStackIdentity(ctx context.Context, api GuardedAPI, id string, stack *types.Stack) (StackIdentity, error) {
	if stack == nil || aws.ToString(stack.StackId) != id {
		return StackIdentity{}, fail("stack_identity_changed", "the installed stack no longer exists; MAR did not create a new one", nil)
	}
	if e := checkStack(stack, releaseID(stack)); e != nil {
		return StackIdentity{}, e
	}
	if updating(stack) || stack.StackStatus == types.StackStatusCreateInProgress {
		return StackIdentity{}, fail("stack_busy", "the stack has an update that has not finished; check it in CloudFormation", nil)
	}
	identity := StackIdentity{ID: id, Release: releaseID(stack), Revision: StackRevision(stack), Outputs: map[string]string{}, Resources: map[string]string{}, Parameters: stack.Parameters, Tags: stack.Tags}
	for _, o := range stack.Outputs {
		identity.Outputs[aws.ToString(o.OutputKey)] = aws.ToString(o.OutputValue)
	}
	in := &cloudformation.ListStackResourcesInput{StackName: aws.String(id)}
	for {
		out, e := api.ListStackResources(ctx, in)
		if e != nil {
			return identity, e
		}
		if out == nil {
			return identity, errors.New("AWS returned an empty list of stacks; retry shortly")
		}
		for _, r := range out.StackResourceSummaries {
			key := aws.ToString(r.LogicalResourceId) + "|" + aws.ToString(r.ResourceType)
			identity.Resources[key] = aws.ToString(r.PhysicalResourceId)
		}
		if aws.ToString(out.NextToken) == "" {
			break
		}
		in.NextToken = out.NextToken
	}
	sort.Slice(identity.Parameters, func(i, j int) bool {
		return aws.ToString(identity.Parameters[i].ParameterKey) < aws.ToString(identity.Parameters[j].ParameterKey)
	})
	sort.Slice(identity.Tags, func(i, j int) bool { return aws.ToString(identity.Tags[i].Key) < aws.ToString(identity.Tags[j].Key) })
	return identity, nil
}
func noChanges(reason string) bool {
	return strings.Contains(reason, "didn't contain changes") || strings.Contains(reason, "No updates are to be performed")
}
