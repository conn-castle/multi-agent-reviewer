package install

import (
	"context"
	"encoding/json"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
)

func phaseOutputs(outputs map[string]string, bootstrap bool) error {
	if !bootstrap {
		if outputs["InstallPhase"] == "bootstrap" {
			return fail("bootstrap_incomplete", "the first setup step has not finished creating the application; retry setup", nil)
		}
		return requiredApplicationOutputs(outputs)
	}
	if outputs["InstallPhase"] != "bootstrap" || outputs["ManagementUrl"] == "" || outputs["WebhookUrl"] == "" {
		return fail("bootstrap_outputs_missing", "the first setup step did not create both the dashboard and webhook addresses; check the MultiAgentReviewer stack in CloudFormation", nil)
	}
	return nil
}

type stackResources interface {
	ListStackResources(context.Context, *cloudformation.ListStackResourcesInput, ...func(*cloudformation.Options)) (*cloudformation.ListStackResourcesOutput, error)
}

type bootstrapCloud struct {
	updateAPI
	resources stackResources
	release   string
	template  []byte
}

func (c *bootstrapCloud) validateCompletion(ctx context.Context, stack *cfntypes.Stack, target string) error {
	if releaseID(stack) != c.release || !isBootstrap(stack) {
		return fail("browser_release_mismatch", "MAR is already installed; update it from the MAR update page instead of the installation page", nil)
	}
	// Only a verified new endpoint-only stack can transition during setup.
	// The change-set safety rules still run unchanged before this method.
	if target != c.release {
		return fail("bootstrap_release_mismatch", "setup must finish with the same MAR release it started with", nil)
	}
	var full struct {
		Resources map[string]struct{ Type string }
	}
	// The installed bootstrap's allowed inventory comes from the verified bundle.
	if json.Unmarshal(c.template, &full) != nil || len(full.Resources) == 0 {
		return fail("bootstrap_inventory_invalid", "MAR could not read the list of resources that setup should create; the release may be damaged", nil)
	}
	seen := map[string]bool{}
	tokens := map[string]bool{}
	var token *string
	for {
		result, err := c.resources.ListStackResources(ctx, &cloudformation.ListStackResourcesInput{StackName: stack.StackId, NextToken: token})
		if err != nil || result == nil {
			return fail("bootstrap_inventory_invalid", "MAR could not check the resources that setup created; retry setup", err)
		}
		for _, r := range result.StackResourceSummaries {
			id := aws.ToString(r.LogicalResourceId)
			expected, ok := full.Resources[id]
			if !ok || expected.Type != aws.ToString(r.ResourceType) || seen[id] {
				return fail("bootstrap_inventory_invalid", "the MultiAgentReviewer stack contains resources that setup did not create, so MAR stopped; check the stack in CloudFormation", nil)
			}
			seen[id] = true
		}
		if aws.ToString(result.NextToken) == "" {
			break
		}
		if tokens[*result.NextToken] {
			return fail("bootstrap_inventory_invalid", "AWS returned the same page of resources twice; retry setup", nil)
		}
		tokens[*result.NextToken] = true
		token = result.NextToken
	}
	if len(seen) != len(full.Resources) {
		return fail("bootstrap_inventory_invalid", "some resources that setup should have created are missing; check the MultiAgentReviewer stack in CloudFormation", nil)
	}
	return nil
}

func isBootstrap(stack *cfntypes.Stack) bool {
	for _, output := range stack.Outputs {
		if aws.ToString(output.OutputKey) == "InstallPhase" {
			return aws.ToString(output.OutputValue) == "bootstrap"
		}
	}
	return false
}
