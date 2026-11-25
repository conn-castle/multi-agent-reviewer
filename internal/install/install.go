package install

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/google/go-containerregistry/pkg/authn"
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
	// LogLevel seeds new stacks. Empty uses the template default.
	LogLevel string
	// CatalogURL overrides the release catalog only when creating fresh stacks.
	// Empty uses the template default. A partial setup's retained lifecycle catalog
	// also governs its missing application; completion and updates retain values.
	CatalogURL              string
	LifecycleTemplateBucket string
	Region, Account         string
	NativeProgress          func(string) error
	// ApplicationBaseline is the retained lifecycle identity from GitHub setup.
	// It supplies permanent bindings when an in-progress stack omits outputs.
	ApplicationBaseline *StackIdentity
}

func AWSConfig(ctx context.Context, opts Options) (aws.Config, error) {
	if !accountPattern.MatchString(opts.Account) {
		return aws.Config{}, fail("invalid_arguments", "the expected 12-digit AWS account must be explicit", nil)
	}
	if !regexp.MustCompile(`^[a-z]{2}-[a-z]+-[0-9]+$`).MatchString(opts.Region) {
		return aws.Config{}, fail("invalid_arguments", "an AWS region must be explicit", nil)
	}
	cfg, err := awsbody.LoadConfig(ctx, config.WithRegion(opts.Region))
	if err != nil {
		return cfg, fail("aws_config_unavailable", "AWS configuration could not be loaded; check the AWS credential and region configuration", err)
	}
	identity, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return cfg, awsFailure(ctx, "aws_identity_unverified", "AWS identity could not be verified; check the browser setup credentials", "STS", "GetCallerIdentity", "caller", err)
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

// BrowserPhase installs or resumes the exact browser setup release. Existing
// installations use the independent guarded lifecycle for upgrades.
func BrowserPhase(ctx context.Context, b Bundle, opts Options, bootstrap bool) error {
	if err := b.validateTemplates(); err != nil {
		return err
	}
	cfg, err := AWSConfig(ctx, opts)
	if err != nil {
		return err
	}
	cfnClient := cloudformation.NewFromConfig(cfg)
	cfn := &bootstrapCloud{updateAPI: cfnClient, resources: cfnClient, release: b.ID(), template: b.BootstrapTemplate}
	applicationID := b.ID()
	template := b.ApplicationTemplate
	if bootstrap {
		if len(b.BootstrapTemplate) == 0 {
			return fail("bootstrap_unavailable", "release has no browser bootstrap template", nil)
		}
		template = b.BootstrapTemplate
	}
	var assetsStack, bootstrapBaseline *cfntypes.Stack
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
		if stackName == "MultiAgentReviewer" {
			bootstrapBaseline = stack
		}
		if stackName == "MarAssets" {
			assetsStack = stack
		}
	}
	existing, err := findStack(ctx, cfn, "MultiAgentReviewer")
	if err != nil {
		return err
	}
	if err = checkJoinedUpdate(bootstrapBaseline, existing); err != nil {
		return err
	}
	if !bootstrap && existing != nil && releaseID(existing) != b.ID() {
		return fail("browser_release_mismatch", "browser completion cannot replace a different installed release; use the guarded update process", nil)
	}
	if bootstrap && existing != nil && (releaseID(existing) != applicationID || !isBootstrap(existing) && existing.StackStatus != cfntypes.StackStatusCreateInProgress) {
		return fail("bootstrap_existing_installation", "browser bootstrap cannot replace an existing installation or another release; use the existing dashboard or guarded update", nil)
	}
	if existing != nil {
		if err = checkAssetBindings(assetsStack, existing); err != nil {
			return err
		}
	}
	var selectedTemplate struct{ Parameters map[string]json.RawMessage }
	if err = json.Unmarshal(template, &selectedTemplate); err != nil {
		return fail("release_invalid", "selected application template parameters could not be read", err)
	}
	_, supportsCatalog := selectedTemplate.Parameters["CatalogURL"]
	lifecycleSupportsCatalog := false
	if len(b.LifecycleTemplate) > 0 {
		var lifecycleTemplate struct{ Parameters map[string]json.RawMessage }
		if err = json.Unmarshal(b.LifecycleTemplate, &lifecycleTemplate); err != nil {
			return fail("release_invalid", "lifecycle template parameters could not be read", err)
		}
		_, lifecycleSupportsCatalog = lifecycleTemplate.Parameters["CatalogURL"]
		if supportsCatalog != lifecycleSupportsCatalog {
			return fail("release_invalid", "selected application and lifecycle templates must declare CatalogURL together", nil)
		}
	}
	if existing == nil && opts.CatalogURL != "" && len(b.LifecycleTemplate) == 0 && !supportsCatalog {
		return fail("catalog_override_unsupported", "selected application template does not declare CatalogURL; no application stack created", nil)
	}
	var initialLogging []cfntypes.Parameter
	if opts.LogLevel != "" {
		initialLogging = []cfntypes.Parameter{{ParameterKey: aws.String("LogLevel"), ParameterValue: aws.String(opts.LogLevel)}}
	}
	if opts.ApplicationBaseline != nil {
		baseline := opts.ApplicationBaseline
		if bootstrap || existing == nil || baseline.ID != aws.ToString(existing.StackId) || baseline.Release != applicationID {
			return fail("bootstrap_baseline_mismatch", "retained setup identity does not match the application stack/release; preserve setup records and inspect the original installation", nil)
		}
		for _, key := range []string{"ManagementUrl", "WebhookUrl", "ManagementAuthTable"} {
			value := stackOutputs(existing)[key]
			if value != "" && strings.TrimRight(value, "/") != strings.TrimRight(baseline.Outputs[key], "/") {
				return fail("bootstrap_endpoint_changed", "retained setup permanent bindings do not match the application stack", nil)
			}
			if baseline.Outputs[key] == "" {
				return fail("bootstrap_baseline_missing", "retained setup has no complete permanent binding baseline; preserve setup records and inspect the original installation", nil)
			}
		}
	} else if existing != nil && existing.StackStatus != cfntypes.StackStatusCreateInProgress && !bootstrap {
		if bootstrapBaseline == nil {
			return fail("bootstrap_baseline_missing", "application appeared after the first inspection; resume with its retained lifecycle setup record", nil)
		}
		for _, key := range []string{"ManagementUrl", "WebhookUrl", "ManagementAuthTable"} {
			if stackOutputs(bootstrapBaseline)[key] == "" {
				return fail("bootstrap_baseline_missing", "application outputs cannot establish the original permanent bindings; resume with the retained lifecycle setup record", nil)
			}
		}
	}
	validateOutputs := func(outputs map[string]string) error {
		if opts.ApplicationBaseline != nil {
			if err := preservePermanentOutputs(opts.ApplicationBaseline.Outputs, outputs); err != nil {
				return err
			}
		}
		return preserveBootstrapOutputs(bootstrapBaseline, outputs)
	}
	if existing != nil && assetsStack != nil && releaseID(assetsStack) == b.ID() && (releaseID(existing) == applicationID && (isBootstrap(existing) == bootstrap || existing.StackStatus == cfntypes.StackStatusCreateInProgress) || updating(existing)) {
		// Join the current operation first. A bootstrap create/update may finish
		// during completion; only then can its full template be planned below.
		outputs, waitErr := ensureStackObserved(ctx, cfn, &cloudformation.CreateStackInput{StackName: aws.String("MultiAgentReviewer")}, applicationID, false, bootstrapBaseline)
		if waitErr != nil {
			return waitErr
		}
		if err = validateOutputs(outputs); err != nil {
			return err
		}

		if bootstrap || outputs["InstallPhase"] != "bootstrap" {
			return phaseOutputs(outputs, bootstrap)
		}
		existing, err = findStack(ctx, cfn, aws.ToString(existing.StackId))
		if err != nil {
			return err
		}
		if existing == nil || releaseID(existing) != applicationID || !isBootstrap(existing) {
			return fail("browser_release_mismatch", "bootstrap changed after its operation completed; rerun to inspect the installation", nil)
		}
		if err = checkAssetBindings(assetsStack, existing); err != nil {
			return err
		}
	}
	if !bootstrap && assetsStack == nil {
		return fail("image_cache_missing", "prepared private images require existing asset storage", nil)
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
	assets, err := ensureStack(ctx, cfn, &cloudformation.CreateStackInput{StackName: aws.String("MarAssets"), TemplateBody: aws.String(string(b.AssetsTemplate)), Capabilities: []cfntypes.Capability{cfntypes.CapabilityCapabilityIam}}, b.ID(), false)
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
	if opts.NativeProgress != nil {
		if err = opts.NativeProgress("Preparing review tools"); err != nil {
			return err
		}
	}
	authorization, err := ecr.NewFromConfig(cfg).GetAuthorizationToken(ctx, &ecr.GetAuthorizationTokenInput{})
	if err != nil {
		failure := awsFailure(ctx, "ecr_authorization_failed", "authorize destination ECR", "ECR", "GetAuthorizationToken", "registry", err)
		if bootstrap {
			return preparationFailure(failure)
		}
		return failure
	}
	destinationAuth, err := ecrAuthenticator(authorization)
	if err != nil {
		if bootstrap {
			return preparationFailure(err)
		}
		return err
	}
	prepareDeadline := time.Now().Add(26 * time.Minute)
	if parent, ok := ctx.Deadline(); ok && parent.Add(-12*time.Minute).Before(prepareDeadline) {
		prepareDeadline = parent.Add(-12 * time.Minute)
	}
	if !prepareDeadline.After(time.Now()) {
		return fail("native_tool_preparation_failed", "Couldn’t prepare review tools. Your setup progress is saved.", context.DeadlineExceeded)
	}
	prepareCtx, cancelPrepare := context.WithDeadline(ctx, prepareDeadline)
	defer cancelPrepare()
	var sourceAuth authn.Authenticator
	source := func() (authn.Authenticator, error) {
		if sourceAuth == nil {
			var e error
			sourceAuth, e = publicECRAuthenticator(prepareCtx, cfg)
			if e != nil {
				return nil, e
			}
		}
		return sourceAuth, nil
	}
	if bootstrap {
		if err = prepareTargets(prepareCtx, b, expectedURI, source, destinationAuth, opts.NativeProgress); err != nil {
			return err
		}
	} else {
		for _, target := range Targets {
			ready, err := inspectPrepared(ctx, expectedURI+":"+b.Version+"-"+target, b.DeploymentDigest(target), destinationAuth)
			if err == nil && !ready {
				err = fail("image_cache_missing", "prepared private image is missing", nil)
			}
			if err != nil {
				return prefixed(target, err)
			}
		}
	}
	if bootstrap && opts.NativeProgress != nil {
		if err = opts.NativeProgress("Installing the permanent dashboard and webhook endpoints in your AWS account."); err != nil {
			return err
		}
	}
	catalogURL := opts.CatalogURL
	if len(b.LifecycleTemplate) > 0 && (bootstrap || existing == nil) {
		existingLifecycle, inspectErr := findStack(ctx, cfn, "MultiAgentReviewerLifecycle")
		if inspectErr != nil {
			return inspectErr
		}
		if !bootstrap && existing == nil && existingLifecycle == nil {
			return fail("lifecycle_catalog_unverified", "independent lifecycle controls are missing; resume the original bootstrap before creating the application", nil)
		}
		if existingLifecycle != nil && releaseID(existingLifecycle) != b.ID() {
			return fail("lifecycle_exists", "independent lifecycle controls already exist for another release; preserve them and resume the original setup", nil)
		}
		if bootstrap {
			templateURL, e := retainInitialTemplate(ctx, s3.NewFromConfig(cfg), opts.LifecycleTemplateBucket, opts.Account, opts.Region, b.ID(), b.LifecycleTemplate)
			if e != nil {
				return e
			}
			parameters := []cfntypes.Parameter{{ParameterKey: aws.String("ImageRepositoryName"), ParameterValue: aws.String(assets["RepositoryName"])}, {ParameterKey: aws.String("ControllerDigest"), ParameterValue: aws.String(strings.Split(b.Images["management"], "@")[1])}}
			if opts.CatalogURL != "" {
				parameters = append(parameters, cfntypes.Parameter{ParameterKey: aws.String("CatalogURL"), ParameterValue: aws.String(opts.CatalogURL)})
			}
			if _, err = ensureStack(ctx, cfn, &cloudformation.CreateStackInput{StackName: aws.String("MultiAgentReviewerLifecycle"), TemplateURL: aws.String(templateURL), Parameters: parameters, Capabilities: []cfntypes.Capability{cfntypes.CapabilityCapabilityIam}}, b.ID(), false, initialLogging...); err != nil {
				return err
			}
		}
		if existing == nil && (bootstrap || existingLifecycle != nil) {
			// Read the controls actually created or joined, including a same-release
			// concurrent create after the initial lookup reported absence.
			name := "MultiAgentReviewerLifecycle"
			if existingLifecycle != nil {
				name = aws.ToString(existingLifecycle.StackId)
			}
			retained, e := findStack(ctx, cfn, name)
			if e != nil {
				return e
			}
			if retained == nil || existingLifecycle != nil && aws.ToString(retained.StackId) != aws.ToString(existingLifecycle.StackId) || releaseID(retained) != b.ID() || stackOutputs(retained)["ReleaseID"] != b.ID() {
				return fail("lifecycle_catalog_unverified", "retained lifecycle identity changed; preserve setup and inspect the original controls before creating the application", nil)
			}
			if e = checkStack(retained, b.ID()); e != nil {
				return e
			}
			if updating(retained) || retained.StackStatus == cfntypes.StackStatusCreateInProgress {
				return fail("lifecycle_catalog_unverified", "wait for the retained lifecycle stack to finish before creating the application", nil)
			}
			// Continuing controls without this parameter retains their original
			// template behavior, regardless of a newer caller's optional override.
			catalogURL = ""
			if lifecycleSupportsCatalog {
				count := 0
				for _, p := range retained.Parameters {
					if aws.ToString(p.ParameterKey) == "CatalogURL" {
						count++
						catalogURL = aws.ToString(p.ParameterValue)
					}
				}
				if count != 1 || catalogURL == "" {
					return fail("lifecycle_catalog_unverified", "retained lifecycle CatalogURL is missing or ambiguous; preserve setup and inspect its native parameters before creating the application", nil)
				}
			}
		}
	}
	key := "releases/" + applicationID + "/application.json"
	if bootstrap {
		key = "releases/" + applicationID + "/bootstrap.json"
	}
	store := s3.NewFromConfig(cfg)
	sum := sha256.Sum256(template)
	_, err = store.PutObject(ctx, &s3.PutObjectInput{
		Bucket:              aws.String(assets["Bucket"]),
		Key:                 aws.String(key),
		ExpectedBucketOwner: aws.String(opts.Account),
		Body:                bytes.NewReader(template),
		ContentType:         aws.String("application/json"),
		ChecksumAlgorithm:   s3types.ChecksumAlgorithmSha256,
		ChecksumSHA256:      aws.String(base64.StdEncoding.EncodeToString(sum[:])),
	})
	if err != nil {
		return awsFailure(ctx, "template_upload_failed", "upload deployment template", "S3", "PutObject", key, err)
	}
	parameters := append(storageParameters, ImageParameters(b)...)
	if existing == nil && catalogURL != "" {
		parameters = append(parameters, cfntypes.Parameter{ParameterKey: aws.String("CatalogURL"), ParameterValue: aws.String(catalogURL)})
	}
	outputs, err := ensureStack(ctx, cfn, &cloudformation.CreateStackInput{
		StackName:   aws.String("MultiAgentReviewer"),
		TemplateURL: aws.String(fmt.Sprintf("https://%s.s3.%s.amazonaws.com/%s", assets["Bucket"], opts.Region, key)),
		Parameters:  parameters, Capabilities: []cfntypes.Capability{cfntypes.CapabilityCapabilityIam},
	}, applicationID, !bootstrap, initialLogging...)
	if err != nil {
		return err
	}
	if err = validateOutputs(outputs); err != nil {
		return err
	}
	if err = phaseOutputs(outputs, bootstrap); err != nil {
		return err
	}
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
