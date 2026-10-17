package install

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/layout"
)

// BrowserPhase uses the same release and guarded installer. The bootstrap
// transition is allowed only for the endpoint-only resource inventory of this
// exact release; existing complete installations retain normal interruption.
func BrowserPhase(ctx context.Context, b Bundle, opts Options, bootstrap bool, out io.Writer) error {
	opts.browser, opts.bootstrap, opts.Yes = true, bootstrap, true
	return Install(ctx, b, opts, nil, out)
}

func phaseOutputs(outputs map[string]string, bootstrap bool) error {
	if !bootstrap {
		return requiredApplicationOutputs(outputs)
	}
	if outputs["InstallPhase"] != "bootstrap" || outputs["ManagementUrl"] == "" || outputs["WebhookUrl"] == "" {
		return fail("bootstrap_outputs_missing", "bootstrap did not establish both permanent endpoints", nil)
	}
	return nil
}

func readCachedImage(directory, target, source string) (v1.Image, error) {
	ref, err := name.NewDigest(source, name.StrictValidation)
	if err != nil {
		return nil, fail("image_reference_invalid", "cached release image reference is invalid", err)
	}
	p, err := layout.FromPath(filepath.Join(directory, target))
	if err != nil {
		return nil, fail("image_cache_invalid", "cached release image is unavailable", err)
	}
	hash, err := v1.NewHash(ref.DigestStr())
	if err != nil {
		return nil, err
	}
	img, err := p.Image(hash)
	if err != nil {
		return nil, fail("image_cache_invalid", "cached release image digest is unavailable", err)
	}
	actual, err := img.Digest()
	if err != nil || actual != hash {
		return nil, fail("image_cache_invalid", "cached image digest does not match release", err)
	}
	config, err := img.ConfigFile()
	if err != nil || config.OS != "linux" || config.Architecture != "amd64" {
		return nil, fail("image_platform", "cached release image must be linux/amd64", err)
	}
	// Layout's lazy layers validate their digests while copying to ECR.
	return img, nil
}

type bootstrapCloud struct {
	*releaseCloud
	release            string
	template           []byte
	completedBootstrap bool
}

func (c *bootstrapCloud) interruptWork(ctx context.Context, stack *cfntypes.Stack, target string, out io.Writer) error {
	if releaseID(stack) != c.release+"-bootstrap" {
		return c.releaseCloud.interruptWork(ctx, stack, target, out)
	}
	// The only exception to interruption is a verified new endpoint-only stack.
	// The change-set safety rules still run unchanged before this method.
	if target != c.release {
		return fail("bootstrap_release_mismatch", "bootstrap must complete its exact release", nil)
	}
	var full struct {
		Resources map[string]struct{ Type string }
	}
	// The installed bootstrap's allowed inventory comes from the verified bundle.
	if json.Unmarshal(c.template, &full) != nil || len(full.Resources) == 0 {
		return fail("bootstrap_inventory_invalid", "bootstrap resource inventory is unavailable", nil)
	}
	seen := map[string]bool{}
	tokens := map[string]bool{}
	var token *string
	for {
		result, err := c.resources.ListStackResources(ctx, &cloudformation.ListStackResourcesInput{StackName: stack.StackId, NextToken: token})
		if err != nil || result == nil {
			return fail("bootstrap_inventory_invalid", "bootstrap resources could not be verified", err)
		}
		for _, r := range result.StackResourceSummaries {
			id := aws.ToString(r.LogicalResourceId)
			expected, ok := full.Resources[id]
			if !ok || expected.Type != aws.ToString(r.ResourceType) || seen[id] {
				return fail("bootstrap_inventory_invalid", "bootstrap contains unexpected resources; refusing to bypass release interruption", nil)
			}
			seen[id] = true
		}
		if aws.ToString(result.NextToken) == "" {
			break
		}
		if tokens[*result.NextToken] {
			return fail("bootstrap_inventory_invalid", "AWS repeated a bootstrap inventory page token", nil)
		}
		tokens[*result.NextToken] = true
		token = result.NextToken
	}
	if len(seen) != len(full.Resources) {
		return fail("bootstrap_inventory_invalid", "bootstrap resource inventory is incomplete", nil)
	}
	c.completedBootstrap = true
	return nil
}
func (c *bootstrapCloud) reportInterruptions(ctx context.Context, stack *cfntypes.Stack, out io.Writer) error {
	if c.completedBootstrap || releaseID(stack) == c.release+"-bootstrap" {
		return nil
	}
	return c.releaseCloud.reportInterruptions(ctx, stack, out)
}
