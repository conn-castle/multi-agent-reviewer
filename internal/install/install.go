package install

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/google/go-containerregistry/pkg/authn"
	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// Error is a MAR-authored installer failure. Error() is only Message, which
// never embeds SDK, CloudFormation or registry text. Reason is the stable
// snake_case category for the structured failure record; StackID and
// ChangeSet correlate it with CloudFormation when known. A release image
// failure names its ImageTarget, the Registry side that failed ("source" or
// "destination"), the RegistryOperation and the registry HTTPStatus when one
// was received. Cause stays reachable through errors.Is/As.
type Error struct {
	Reason            string
	Message           string
	StackID           string
	ChangeSet         string
	ImageTarget       string
	Registry          string
	RegistryOperation string
	HTTPStatus        int
	Cause             error
}

func (e *Error) Error() string {
	if e == nil || e.Message == "" {
		return "installation failed"
	}
	return e.Message
}

func (e *Error) Unwrap() error { return e.Cause }

// AuthoredFailure marks the text as MAR-authored (see reviewer.FailureMessage).
func (e *Error) AuthoredFailure() {}

func fail(reason, message string, cause error) error {
	return &Error{Reason: reason, Message: message, Cause: cause}
}

// awsFailure keeps only allowlisted SDK metadata (artifacts.ServiceFailure);
// message is followed by the sanitized AWS error code.
func awsFailure(ctx context.Context, reason, message, service, operation, target string, err error) error {
	cause := artifacts.ServiceFailure(ctx, service, operation, target, err)
	d, _ := artifacts.ServiceDetails(cause)
	return &Error{Reason: reason, Message: fmt.Sprintf("%s (%s)", message, d.Code), Cause: cause}
}

// withStack records stack correlation on an installer failure.
func withStack(err error, stackID, changeSet string) error {
	var typed *Error
	if errors.As(err, &typed) {
		if typed.StackID == "" {
			typed.StackID = stackID
		}
		if typed.ChangeSet == "" {
			typed.ChangeSet = changeSet
		}
	}
	return err
}

// prefixed names the release image target in a failure from that target.
func prefixed(target string, err error) error {
	var typed *Error
	if errors.As(err, &typed) {
		copied := *typed
		copied.Message, copied.Cause, copied.ImageTarget = target+": "+typed.Message, err, target
		return &copied
	}
	return &Error{Reason: "image_failed", Message: target + ": release image operation failed", ImageTarget: target, Cause: err}
}

var accountPattern = regexp.MustCompile(`^[0-9]{12}$`)

type Options struct {
	Profile, Region, Account      string
	ReleaseUsername, ReleaseToken string
	Yes                           bool
	ImageDirectory                string
	bootstrap, browser            bool
}

func AWSConfig(ctx context.Context, opts Options) (aws.Config, error) {
	if !accountPattern.MatchString(opts.Account) {
		return aws.Config{}, fail("invalid_arguments", "--account must explicitly name the expected 12-digit AWS account", nil)
	}
	if !regexp.MustCompile(`^[a-z]{2}-[a-z]+-[0-9]+$`).MatchString(opts.Region) {
		return aws.Config{}, fail("invalid_arguments", "--region must name an AWS region", nil)
	}
	load := []func(*config.LoadOptions) error{config.WithRegion(opts.Region)}
	if opts.Profile != "" {
		load = append(load, config.WithSharedConfigProfile(opts.Profile))
	}
	cfg, err := config.LoadDefaultConfig(ctx, load...)
	if err != nil {
		return cfg, fail("aws_config_unavailable", "AWS configuration could not be loaded; check --profile and the shared AWS configuration", err)
	}
	identity, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return cfg, awsFailure(ctx, "aws_identity_unverified", "AWS identity could not be verified; for SSO use aws sso login --profile <profile> --use-device-code --no-browser", "STS", "GetCallerIdentity", "caller", err)
	}
	if actual := aws.ToString(identity.Account); actual != opts.Account {
		if !accountPattern.MatchString(actual) {
			actual = "(unrecognized)"
		}
		return cfg, fail("aws_account_mismatch", fmt.Sprintf("authenticated AWS account %s does not match requested account %s; no changes made", actual, opts.Account), nil)
	}
	if !strings.HasPrefix(aws.ToString(identity.Arn), "arn:aws:") {
		return cfg, fail("aws_partition_unsupported", "this release supports the commercial AWS partition only", nil)
	}
	return cfg, nil
}

func Install(ctx context.Context, b Bundle, opts Options, in io.Reader, out io.Writer) error {
	cfg, err := AWSConfig(ctx, opts)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Release %s → AWS account %s, region %s\n", b.Version, opts.Account, opts.Region)
	cfnClient := cloudformation.NewFromConfig(cfg)
	runtime := &releaseCloud{updateAPI: cfnClient, resources: cfnClient, workflows: sfn.NewFromConfig(cfg), tasks: ecs.NewFromConfig(cfg), sender: sqs.NewFromConfig(cfg), receipts: &artifacts.S3{Client: s3.NewFromConfig(cfg)}}
	var cfn cloudFormationAPI = runtime
	if opts.browser {
		cfn = &bootstrapCloud{releaseCloud: runtime, release: b.ID(), template: b.BootstrapTemplate}
	}
	applicationID := b.ID()
	template := b.ApplicationTemplate
	if opts.bootstrap {
		if len(b.BootstrapTemplate) == 0 {
			return fail("bootstrap_unavailable", "release has no browser bootstrap template", nil)
		}
		applicationID += "-bootstrap"
		template = b.BootstrapTemplate
	}
	var assetsStack *cfntypes.Stack
	// Inspect both names before creating anything. Never adopt existing resources
	// just because they happen to have the expected names.
	for _, stackName := range []string{"MarAssets", "MultiAgentReviewer"} {
		stack, err := findStack(ctx, cfn, stackName)
		if err != nil {
			return err
		}
		if stack != nil {
			expectedID := b.ID()
			if stackName == "MultiAgentReviewer" {
				expectedID = applicationID
			}
			if err = checkStack(stack, expectedID); err != nil {
				return err
			}
			if err = checkPendingUpdate(ctx, cfn, stack, expectedID); err != nil {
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
	if opts.browser && !opts.bootstrap && existing != nil && releaseID(existing) != b.ID() && releaseID(existing) != b.ID()+"-bootstrap" {
		return fail("browser_release_mismatch", "browser completion cannot replace a different installed release; use the guarded update process", nil)
	}
	if opts.bootstrap && existing != nil && releaseID(existing) != applicationID {
		return fail("bootstrap_existing_installation", "browser bootstrap cannot replace an existing installation or another release; use the existing dashboard or guarded update", nil)
	}
	if existing != nil {
		if err = checkAssetBindings(assetsStack, existing); err != nil {
			return err
		}
	}
	if existing != nil && assetsStack != nil && releaseID(assetsStack) == b.ID() && (releaseID(existing) == applicationID || updating(existing)) {
		outputs, waitErr := ensureStack(ctx, cfn, &cloudformation.CreateStackInput{StackName: aws.String("MultiAgentReviewer")}, applicationID, out)
		if waitErr != nil {
			return waitErr
		}
		if err = phaseOutputs(outputs, opts.bootstrap); err != nil {
			return err
		}
		fmt.Fprintln(out, "This exact release is already installed.")
		printInstallNextSteps(out, opts, outputs, existing)
		return nil
	}
	// Reject unsupported ordinary updates before changing assets or copying
	// images. Browser completion intentionally begins with a partial bootstrap
	// inventory, and has its own exact-release checks above.
	if existing != nil && !opts.browser && releaseID(existing) != applicationID {
		if _, err := runtime.inventory(ctx, existing); err != nil {
			return err
		}
	}
	if existing == nil {
		quota, err := lambda.NewFromConfig(cfg).GetAccountSettings(ctx, &lambda.GetAccountSettingsInput{})
		if err != nil {
			return awsFailure(ctx, "lambda_quota_unavailable", "Lambda concurrency could not be checked; no resources created", "Lambda", "GetAccountSettings", "account", err)
		}
		if quota == nil || quota.AccountLimit == nil || aws.ToInt32(quota.AccountLimit.UnreservedConcurrentExecutions) < 10 {
			return fail("lambda_quota_insufficient", "Lambda needs at least 10 available unreserved concurrency slots; verify regional capacity before retrying (no resources created)", nil)
		}
	}
	if existing == nil {
		fmt.Fprintln(out, "MAR shares Lambda capacity with other account functions. Background status work can queue; an optional concurrency quota increase improves throughput.")
	}
	sourceAuth, err := releaseAuth(opts.ReleaseUsername, opts.ReleaseToken)
	if err != nil {
		return err
	}
	sourceRepository := ""
	if opts.browser && !opts.bootstrap {
		if assetsStack == nil {
			return fail("image_cache_missing", "browser completion requires its existing asset storage", nil)
		}
		for _, output := range assetsStack.Outputs {
			if aws.ToString(output.OutputKey) == "RepositoryUri" {
				sourceRepository = aws.ToString(output.OutputValue)
			}
		}
		prefix := fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com/", opts.Account, opts.Region)
		if !strings.HasPrefix(sourceRepository, prefix) || sourceRepository == prefix {
			return fail("ecr_destination_mismatch", "browser image cache does not belong to the approved account/region", nil)
		}
		authorization, authErr := ecr.NewFromConfig(cfg).GetAuthorizationToken(ctx, &ecr.GetAuthorizationTokenInput{})
		if authErr != nil {
			return awsFailure(ctx, "ecr_authorization_failed", "authorize cached destination images", "ECR", "GetAuthorizationToken", "registry", authErr)
		}
		sourceAuth, err = ecrAuthenticator(authorization)
		if err != nil {
			return err
		}
	}
	images := map[string]v1.Image{}
	for _, target := range Targets {
		fmt.Fprintln(out, "Checking release image", target)
		if opts.ImageDirectory != "" {
			images[target], err = readCachedImage(opts.ImageDirectory, target, b.Images[target])
		} else {
			source := b.Images[target]
			if sourceRepository != "" {
				source = sourceRepository + "@" + strings.Split(source, "@")[1]
			}
			images[target], err = readImage(ctx, source, sourceAuth)
		}
		if err != nil {
			return prefixed(target, err)
		}
	}
	if existing == nil {
		fmt.Fprintln(out, "This creates private S3/ECR storage, a VPC, EFS, Aurora, DynamoDB authentication storage, Fargate task definitions, workflows, and Lambda functions. AWS usage/storage charges apply. No GitHub or provider accounts are connected.")
	} else {
		fmt.Fprintln(out, "This updates the existing MAR installation using inspected CloudFormation change sets. Existing GitHub configuration and stored credentials are preserved. Resource removal and persistent-resource replacement are refused. Application updates stop ongoing reviews, fixtures, and login tasks. Set reserved concurrency to 0 on the Webhook and Management Lambda functions and pause CLI starts until installation and interruption reporting finish; Management also admits automatic model catalog refreshes. Verify the change sets leave both reserved-concurrency settings unchanged; otherwise arrange a maintenance plan that keeps admission disabled throughout the update. AWS usage/storage charges apply.")
	}
	if !opts.Yes {
		fmt.Fprintf(out, "Type %s to install into this account: ", opts.Account)
		response, err := bufio.NewReader(in).ReadString('\n')
		if err != nil || strings.TrimSpace(response) != opts.Account {
			return fail("installation_not_confirmed", "installation not confirmed; no resources created", nil)
		}
	}
	assets, err := ensureStack(ctx, cfn, &cloudformation.CreateStackInput{StackName: aws.String("MarAssets"), TemplateBody: aws.String(string(b.AssetsTemplate))}, b.ID(), out)
	if err != nil {
		return err
	}
	for _, key := range []string{"Bucket", "RepositoryName", "RepositoryUri"} {
		if assets[key] == "" {
			return fail("asset_outputs_missing", fmt.Sprintf("asset stack is missing %s output", key), nil)
		}
	}
	storageParameters, err := applicationStorageParameters(existing, assets)
	if err != nil {
		return err
	}
	expectedURI := fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com/%s", opts.Account, opts.Region, assets["RepositoryName"])
	if assets["RepositoryUri"] != expectedURI {
		return fail("ecr_destination_mismatch", "asset repository does not belong to expected destination account/region", nil)
	}
	authorization, err := ecr.NewFromConfig(cfg).GetAuthorizationToken(ctx, &ecr.GetAuthorizationTokenInput{})
	if err != nil {
		return awsFailure(ctx, "ecr_authorization_failed", "authorize destination ECR", "ECR", "GetAuthorizationToken", "registry", err)
	}
	destinationAuth, err := ecrAuthenticator(authorization)
	if err != nil {
		return err
	}
	for _, target := range Targets {
		fmt.Fprintln(out, "Copying image to destination ECR:", target)
		if err = copyImage(ctx, images[target], expectedURI+":"+b.Version+"-"+target, destinationAuth); err != nil {
			return prefixed(target, err)
		}
	}
	key := "releases/" + applicationID + "/application.json"
	store := s3.NewFromConfig(cfg)
	_, err = store.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(assets["Bucket"]), Key: aws.String(key), ExpectedBucketOwner: aws.String(opts.Account), Body: bytes.NewReader(template), ContentType: aws.String("application/json")})
	if err != nil {
		return awsFailure(ctx, "template_upload_failed", "upload deployment template", "S3", "PutObject", key, err)
	}
	parameters := append(storageParameters, imageParameters(b)...)
	outputs, err := ensureStack(ctx, cfn, &cloudformation.CreateStackInput{
		StackName:   aws.String("MultiAgentReviewer"),
		TemplateURL: aws.String(fmt.Sprintf("https://%s.s3.%s.amazonaws.com/%s", assets["Bucket"], opts.Region, key)),
		Parameters:  parameters, Capabilities: []cfntypes.Capability{cfntypes.CapabilityCapabilityIam},
	}, applicationID, out)
	if err != nil {
		return err
	}
	if err = phaseOutputs(outputs, opts.bootstrap); err != nil {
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

// ecrAuthenticator decodes the single destination-registry credential.
func ecrAuthenticator(authorization *ecr.GetAuthorizationTokenOutput) (authn.Authenticator, error) {
	if authorization == nil || len(authorization.AuthorizationData) != 1 {
		return nil, fail("ecr_authorization_invalid", "expected one ECR authorization result", nil)
	}
	credentials, err := base64.StdEncoding.DecodeString(aws.ToString(authorization.AuthorizationData[0].AuthorizationToken))
	if err != nil {
		return nil, fail("ecr_authorization_invalid", "invalid ECR authorization encoding", nil)
	}
	username, password, ok := strings.Cut(string(credentials), ":")
	if !ok || username != "AWS" || password == "" {
		return nil, fail("ecr_authorization_invalid", "invalid ECR authorization", nil)
	}
	return authn.FromConfig(authn.AuthConfig{Username: username, Password: password}), nil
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
	params := []cfntypes.Parameter{
		{ParameterKey: aws.String("ArtifactsBucket"), ParameterValue: aws.String(assets["Bucket"])},
		{ParameterKey: aws.String("ImageRepositoryName"), ParameterValue: aws.String(assets["RepositoryName"])},
	}
	if existing == nil {
		return params, nil
	}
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
	return params, nil
}

func checkAssetBindings(assets, application *cfntypes.Stack) error {
	if assets == nil {
		return fail("assets_stack_missing", "existing application has no MAR asset stack; refusing to create replacement storage", nil)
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
		return fail("storage_binding_mismatch", "existing application's storage references do not match MarAssets; refusing to redirect existing data", nil)
	}
	return nil
}

func requiredApplicationOutputs(outputs map[string]string) error {
	if outputs["FixtureStateMachineArn"] == "" {
		return fail("application_outputs_missing", "deployment completed without fixture workflow output", nil)
	}
	if outputs["ManagementUrl"] == "" {
		return fail("application_outputs_missing", "deployment completed without management URL output", nil)
	}
	return nil
}
