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
		}
	}
	existing, err := findStack(ctx, cfn, "MultiAgentReviewer")
	if err != nil {
		return err
	}
	if existing != nil {
		if _, err = ensureStack(ctx, cfn, &cloudformation.CreateStackInput{StackName: aws.String("MultiAgentReviewer")}, b.ID(), out); err != nil {
			return err
		}
		fmt.Fprintf(out, "This exact release is already installed. Run mar verify to exercise it. Connect GitHub next:\n  mar github connect --organization <github-org> --admin <github-user> --account %s --region %s", opts.Account, opts.Region)
		if opts.Profile != "" {
			fmt.Fprintf(out, " --profile %s", opts.Profile)
		}
		fmt.Fprintln(out)
		return nil
	}
	quota, err := lambda.NewFromConfig(cfg).GetAccountSettings(ctx, &lambda.GetAccountSettingsInput{})
	if err != nil {
		return fmt.Errorf("check Lambda concurrency: %w", err)
	}
	if quota.AccountLimit == nil || aws.ToInt32(quota.AccountLimit.UnreservedConcurrentExecutions) < 103 {
		return fmt.Errorf("Lambda needs 103 available unreserved concurrency slots before reserving one reporter and two management slots; request a regional concurrency quota increase (no resources created)")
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
	fmt.Fprintln(out, "This creates private S3/ECR storage, a VPC, EFS, Aurora, DynamoDB authentication storage, Fargate task definitions, workflows, and Lambda functions. AWS usage/storage charges apply. No GitHub or provider accounts are connected.")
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
	parameters := []cfntypes.Parameter{
		{ParameterKey: aws.String("ArtifactsBucket"), ParameterValue: aws.String(assets["Bucket"])},
		{ParameterKey: aws.String("ImageRepositoryName"), ParameterValue: aws.String(assets["RepositoryName"])},
	}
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
	fmt.Fprintln(out, "Infrastructure installed. GitHub and provider onboarding are not configured.")
	fmt.Fprintln(out, "Management:", outputs["ManagementUrl"], "(locked until GitHub is connected)")
	fmt.Fprintf(out, "Connect GitHub:\n  mar github connect --organization <github-org> --admin <github-user> --account %s --region %s", opts.Account, opts.Region)
	if opts.Profile != "" {
		fmt.Fprintf(out, " --profile %s", opts.Profile)
	}
	fmt.Fprintln(out)
	fmt.Fprintf(out, "Verify: mar verify --account %s --region %s", opts.Account, opts.Region)
	if opts.Profile != "" {
		fmt.Fprintf(out, " --profile %s", opts.Profile)
	}
	fmt.Fprintln(out)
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
