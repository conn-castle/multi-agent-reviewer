package install

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
)

type Options struct {
	Profile, Region, Account      string
	ReleaseUsername, ReleaseToken string
	Yes                           bool
}

func AWSConfig(ctx context.Context, opts Options) (aws.Config, error) {
	if !regexp.MustCompile(`^[0-9]{12}$`).MatchString(opts.Account) {
		return aws.Config{}, fmt.Errorf("--account must explicitly name the expected 12-digit AWS account")
	}
	if !regexp.MustCompile(`^[a-z]{2}-[a-z]+-[0-9]+$`).MatchString(opts.Region) {
		return aws.Config{}, fmt.Errorf("--region must name an AWS region")
	}
	load := []func(*config.LoadOptions) error{config.WithRegion(opts.Region)}
	if opts.Profile != "" {
		load = append(load, config.WithSharedConfigProfile(opts.Profile))
	}
	cfg, err := config.LoadDefaultConfig(ctx, load...)
	if err != nil {
		return cfg, fmt.Errorf("load AWS configuration: %w", err)
	}
	identity, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return cfg, fmt.Errorf("verify AWS identity: %w; for SSO use aws sso login --profile <profile> --use-device-code --no-browser", err)
	}
	if aws.ToString(identity.Account) != opts.Account {
		return cfg, fmt.Errorf("authenticated AWS account %s does not match requested account %s; no changes made", aws.ToString(identity.Account), opts.Account)
	}
	if !strings.HasPrefix(aws.ToString(identity.Arn), "arn:aws:") {
		return cfg, fmt.Errorf("this release supports the commercial AWS partition only")
	}
	return cfg, nil
}

func Install(ctx context.Context, b Bundle, opts Options, in io.Reader, out io.Writer) error {
	cfg, err := AWSConfig(ctx, opts)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Release %s → AWS account %s, region %s\n", b.Version, opts.Account, opts.Region)
	cfn := cloudformation.NewFromConfig(cfg)
	var assetsStack *cfntypes.Stack
	// Inspect both names before creating anything. Never adopt existing resources
	// just because they happen to have the expected names.
	for _, stackName := range []string{"MarAssets", "MultiAgentReviewer"} {
		stack, err := findStack(ctx, cfn, stackName)
		if err != nil {
			return err
		}
		if stack != nil {
			if err = checkStack(stack, b.ID()); err != nil {
				return err
			}
			if err = checkPendingUpdate(ctx, cfn, stack, b.ID()); err != nil {
				return err
			}
		}
		if stackName == "MarAssets" {
			assetsStack = stack
		}
	}
	existing, err := findStack(ctx, cfn, "MultiAgentReviewer")
	if err != nil {
		return err
	}
	if existing != nil {
		if err = checkAssetBindings(assetsStack, existing); err != nil {
			return err
		}
	}
	if existing != nil && assetsStack != nil && releaseID(assetsStack) == b.ID() && (releaseID(existing) == b.ID() || updating(existing)) {
		outputs, waitErr := ensureStack(ctx, cfn, &cloudformation.CreateStackInput{StackName: aws.String("MultiAgentReviewer")}, b.ID(), out)
		if waitErr != nil {
			return waitErr
		}
		if err = requiredApplicationOutputs(outputs); err != nil {
			return err
		}
		fmt.Fprintln(out, "This exact release is already installed.")
		printInstallNextSteps(out, opts, outputs, existing)
		return nil
	}
	if existing == nil {
		quota, err := lambda.NewFromConfig(cfg).GetAccountSettings(ctx, &lambda.GetAccountSettingsInput{})
		if err != nil {
			return fmt.Errorf("check Lambda concurrency: %w", err)
		}
		if quota.AccountLimit == nil || aws.ToInt32(quota.AccountLimit.UnreservedConcurrentExecutions) < 103 {
			return fmt.Errorf("Lambda needs 103 available unreserved concurrency slots before reserving one reporter and two management slots; request a regional concurrency quota increase (no resources created)")
		}
	}
	sourceAuth, err := releaseAuth(opts.ReleaseUsername, opts.ReleaseToken)
	if err != nil {
		return err
	}
	images := map[string]v1.Image{}
	for _, target := range Targets {
		fmt.Fprintln(out, "Checking release image", target)
		images[target], err = readImage(ctx, b.Images[target], sourceAuth)
		if err != nil {
			return fmt.Errorf("%s: %w", target, err)
		}
	}
	if existing == nil {
		fmt.Fprintln(out, "This creates private S3/ECR storage, a VPC, EFS, Aurora, DynamoDB authentication storage, Fargate task definitions, workflows, and Lambda functions. AWS usage/storage charges apply. No GitHub or provider accounts are connected.")
	} else {
		fmt.Fprintln(out, "This updates the existing MAR installation using inspected CloudFormation change sets. Existing GitHub configuration and stored credentials are preserved. Resource removal and persistent-resource replacement are refused. AWS usage/storage charges apply.")
	}
	if !opts.Yes {
		fmt.Fprintf(out, "Type %s to install into this account: ", opts.Account)
		response, err := bufio.NewReader(in).ReadString('\n')
		if err != nil || strings.TrimSpace(response) != opts.Account {
			return fmt.Errorf("installation not confirmed; no resources created")
		}
	}
	assets, err := ensureStack(ctx, cfn, &cloudformation.CreateStackInput{StackName: aws.String("MarAssets"), TemplateBody: aws.String(string(b.AssetsTemplate))}, b.ID(), out)
	if err != nil {
		return err
	}
	for _, key := range []string{"Bucket", "RepositoryName", "RepositoryUri"} {
		if assets[key] == "" {
			return fmt.Errorf("asset stack is missing %s output", key)
		}
	}
	storageParameters, err := applicationStorageParameters(existing, assets)
	if err != nil {
		return err
	}
	expectedURI := fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com/%s", opts.Account, opts.Region, assets["RepositoryName"])
	if assets["RepositoryUri"] != expectedURI {
		return fmt.Errorf("asset repository does not belong to expected destination account/region")
	}
	authorization, err := ecr.NewFromConfig(cfg).GetAuthorizationToken(ctx, &ecr.GetAuthorizationTokenInput{})
	if err != nil {
		return fmt.Errorf("authorize destination ECR: %w", err)
	}
	if len(authorization.AuthorizationData) != 1 {
		return fmt.Errorf("expected one ECR authorization result")
	}
	credentials, err := base64.StdEncoding.DecodeString(aws.ToString(authorization.AuthorizationData[0].AuthorizationToken))
	if err != nil {
		return fmt.Errorf("invalid ECR authorization encoding")
	}
	username, password, ok := strings.Cut(string(credentials), ":")
	if !ok || username != "AWS" || password == "" {
		return fmt.Errorf("invalid ECR authorization")
	}
	destinationAuth := authn.FromConfig(authn.AuthConfig{Username: username, Password: password})
	for _, target := range Targets {
		fmt.Fprintln(out, "Copying image to destination ECR:", target)
		if err = copyImage(ctx, images[target], expectedURI+":"+b.Version+"-"+target, destinationAuth); err != nil {
			return fmt.Errorf("%s: %w", target, err)
		}
	}
	key := "releases/" + b.ID() + "/application.json"
	store := s3.NewFromConfig(cfg)
	_, err = store.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(assets["Bucket"]), Key: aws.String(key), ExpectedBucketOwner: aws.String(opts.Account), Body: bytes.NewReader(b.ApplicationTemplate), ContentType: aws.String("application/json")})
	if err != nil {
		return fmt.Errorf("upload deployment template: %w", err)
	}
	parameters := storageParameters
	for _, target := range Targets {
		ref, _ := name.NewDigest(b.Images[target], name.StrictValidation)
		parts := strings.Split(target, "-")
		for i, p := range parts {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
		parameters = append(parameters, cfntypes.Parameter{ParameterKey: aws.String(strings.Join(parts, "") + "Digest"), ParameterValue: aws.String(ref.DigestStr())})
	}
	outputs, err := ensureStack(ctx, cfn, &cloudformation.CreateStackInput{
		StackName:   aws.String("MultiAgentReviewer"),
		TemplateURL: aws.String(fmt.Sprintf("https://%s.s3.%s.amazonaws.com/%s", assets["Bucket"], opts.Region, key)),
		Parameters:  parameters, Capabilities: []cfntypes.Capability{cfntypes.CapabilityCapabilityIam},
	}, b.ID(), out)
	if err != nil {
		return err
	}
	if err = requiredApplicationOutputs(outputs); err != nil {
		return err
	}
	if existing == nil {
		fmt.Fprintln(out, "Infrastructure installed. GitHub and provider onboarding are not configured.")
	} else {
		fmt.Fprintln(out, "Infrastructure updated. Existing GitHub configuration and stored credentials were preserved; run verification to check the updated installation.")
	}
	printInstallNextSteps(out, opts, outputs, existing)
	return nil
}

func printInstallNextSteps(out io.Writer, opts Options, outputs map[string]string, existing *cfntypes.Stack) {
	fmt.Fprintln(out, "Management:", outputs["ManagementUrl"])
	configured := map[string]bool{}
	if existing != nil {
		for _, p := range existing.Parameters {
			configured[aws.ToString(p.ParameterKey)] = aws.ToString(p.ParameterValue) != "" && aws.ToString(p.ParameterValue) != "0"
		}
	}
	if !configured["GitHubAppId"] || !configured["GitHubInstallationId"] {
		fmt.Fprintf(out, "Connect GitHub:\n  mar github connect --organization <github-org> --admin <github-user> --account %s --region %s", opts.Account, opts.Region)
		if opts.Profile != "" {
			fmt.Fprintf(out, " --profile %s", opts.Profile)
		}
		fmt.Fprintln(out)
	}
	fmt.Fprintf(out, "Verify: mar verify --account %s --region %s", opts.Account, opts.Region)
	if opts.Profile != "" {
		fmt.Fprintf(out, " --profile %s", opts.Profile)
	}
	fmt.Fprintln(out)
}

func applicationStorageParameters(existing *cfntypes.Stack, assets map[string]string) ([]cfntypes.Parameter, error) {
	if existing != nil {
		// Recheck AFTER assets update, before copying images or constructing the
		// application plan. Adding a bucket and changing an output is not a
		// CloudFormation replacement, but must not redirect an existing app.
		stack := &cfntypes.Stack{Outputs: []cfntypes.Output{
			{OutputKey: aws.String("Bucket"), OutputValue: aws.String(assets["Bucket"])},
			{OutputKey: aws.String("RepositoryName"), OutputValue: aws.String(assets["RepositoryName"])},
		}}
		if err := checkAssetBindings(stack, existing); err != nil {
			return nil, err
		}
		return nil, nil // updateParameters uses the prior storage values.
	}
	return []cfntypes.Parameter{
		{ParameterKey: aws.String("ArtifactsBucket"), ParameterValue: aws.String(assets["Bucket"])},
		{ParameterKey: aws.String("ImageRepositoryName"), ParameterValue: aws.String(assets["RepositoryName"])},
	}, nil
}

func checkAssetBindings(assets, application *cfntypes.Stack) error {
	if assets == nil {
		return fmt.Errorf("existing application has no MAR asset stack; refusing to create replacement storage")
	}
	outputs := map[string]string{}
	for _, value := range assets.Outputs {
		outputs[aws.ToString(value.OutputKey)] = aws.ToString(value.OutputValue)
	}
	parameters := map[string]string{}
	for _, value := range application.Parameters {
		parameters[aws.ToString(value.ParameterKey)] = aws.ToString(value.ParameterValue)
	}
	if outputs["Bucket"] == "" || outputs["RepositoryName"] == "" || parameters["ArtifactsBucket"] != outputs["Bucket"] || parameters["ImageRepositoryName"] != outputs["RepositoryName"] {
		return fmt.Errorf("existing application's storage references do not match MarAssets; refusing to redirect existing data")
	}
	return nil
}

func requiredApplicationOutputs(outputs map[string]string) error {
	if outputs["FixtureStateMachineArn"] == "" {
		return fmt.Errorf("deployment completed without fixture workflow output")
	}
	if outputs["ManagementUrl"] == "" {
		return fmt.Errorf("deployment completed without management URL output")
	}
	return nil
}
