package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"regexp"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sfntypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubonboarding"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func main() {
	// Structured records go to stderr; stdout stays the operator's progress text.
	slog.SetDefault(newLogger(os.Stderr))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "mar:", reviewer.FailureMessage(err))
		os.Exit(1)
	}
}

func newLogger(w io.Writer) *slog.Logger {
	return logctx.NewJSONLogger(w)
}

// invocation carries the correlation fields known so far for the one
// structured failure record a command emits.
type invocation struct {
	command, account, region, releaseID, executionARN, runID string
	// executionStatus and executionError are the fixture execution's Step
	// Functions status and error name, when observed (never its Cause).
	executionStatus, executionError string
	// waitEnd is why a fixture wait ended before a terminal status.
	waitEnd string
}

// categorized attaches a stable log reason to a CLI failure without changing
// its text. Messages come from the wrapped error (see reviewer.FailureMessage).
type categorized struct {
	reason string
	err    error
}

func (e *categorized) Error() string { return e.err.Error() }
func (e *categorized) Unwrap() error { return e.err }

func categorize(reason string, err error) error { return &categorized{reason: reason, err: err} }

func usage(message string) error { return categorize("invalid_arguments", failure.New(message)) }

// flagError replaces the flag package's text (which can echo argument
// values) with a fixed message; the flag package already printed the detail.
func flagError(err error) error {
	return categorize("invalid_arguments", failure.Wrap("invalid command-line arguments; run mar help", err))
}

func run(ctx context.Context, args []string, in io.Reader, out io.Writer) (err error) {
	inv := &invocation{command: "help"}
	if len(args) > 0 {
		inv.command = commandName(args[0])
	}
	ctx = logctx.With(ctx, "command", inv.command)
	defer func() {
		if err != nil {
			logFailure(ctx, inv, err)
		}
	}()
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintln(out, `mar — install Multi-Agent Reviewer in your AWS account

Usage:
  mar version
  mar install --account <12 digits> --region <region> [--profile <profile>] [--github-personal <user> | --github-organization <org> --github-admin <user>] [--yes]
  mar verify  --account <12 digits> --region <region> [--profile <profile>]
  mar github connect (--personal <GitHub username> | --organization <GitHub organization>) [--admin <GitHub username>] --account <account> --region <region> [--profile <profile>]
  mar access configure --owner <GitHub username> --client-id <App client ID> --account <account> --region <region> [--profile <profile>] [--replace]

Install uses a packaged release, not a source checkout or local Docker/CDK.
Private images require MAR_RELEASE_USERNAME and MAR_RELEASE_TOKEN in the environment.
Verify runs a credential-free hosted fixture; AWS usage charges apply.
GitHub connect creates and configures the App; the user only approves GitHub's creation and installation screens.
Access configure sets or recovers management sign-in only (owner and OAuth client secret, read from stdin); it does not connect an App for reviews.
Install also updates existing MAR-owned deployments while preserving configuration.
Destructive migrations and uninstallation are not supported.`)
		return nil
	}
	if args[0] == "version" || args[0] == "--version" {
		b, err := install.Embedded()
		if err != nil {
			fmt.Fprintln(out, "mar development (not an installable release)")
		} else {
			fmt.Fprintln(out, "mar", b.Version)
		}
		return nil
	}
	if args[0] == "access" {
		return access(ctx, inv, args[1:], in, out)
	}
	if args[0] == "github" {
		return github(ctx, inv, args[1:], in, out)
	}
	if args[0] != "install" && args[0] != "verify" {
		if commandPattern.MatchString(args[0]) {
			return usage(fmt.Sprintf("unknown command %q; run mar help", args[0]))
		}
		return usage("unknown command; run mar help")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(out)
	var opts install.Options
	var githubPersonal, githubOrganization, githubAdmin string
	flags.StringVar(&opts.Account, "account", "", "expected AWS account (required)")
	flags.StringVar(&opts.Region, "region", "", "AWS region (required)")
	flags.StringVar(&opts.Profile, "profile", "", "AWS shared configuration profile")
	if args[0] == "install" {
		flags.BoolVar(&opts.Yes, "yes", false, "confirm resource creation and AWS charges without a prompt")
		flags.StringVar(&githubPersonal, "github-personal", "", "create and install the GitHub App for this user")
		flags.StringVar(&githubOrganization, "github-organization", "", "create and install the GitHub App for this organization")
		flags.StringVar(&githubAdmin, "github-admin", "", "initial management administrator (defaults to --github-personal user)")
	}
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return flagError(err)
	}
	if flags.NArg() != 0 {
		return usage("unexpected positional arguments")
	}
	if opts.Account == "" || opts.Region == "" {
		return usage("--account and --region are required")
	}
	inv.account, inv.region = opts.Account, opts.Region
	ctx = logctx.With(ctx, "account", safeToken(opts.Account), "region", safeToken(opts.Region))
	if args[0] == "verify" {
		// Verification sets its own wait from the deployed workflow deadline.
		setupCtx, cancel := context.WithTimeout(ctx, verifySetupTimeout)
		defer cancel()
		cfg, err := install.AWSConfig(setupCtx, opts)
		if err != nil {
			return err
		}
		clients := hosted.Clients{Store: &artifacts.S3{Client: s3.NewFromConfig(cfg)}, SSM: ssm.NewFromConfig(cfg), SFN: sfn.NewFromConfig(cfg), ECS: ecs.NewFromConfig(cfg)}
		return verify(ctx, inv, clients, out)
	}
	timeout := 2 * time.Hour
	if githubPersonal != "" || githubOrganization != "" {
		timeout = 24 * time.Hour
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if githubPersonal != "" && githubOrganization != "" {
		return usage("choose only one of --github-personal or --github-organization")
	}
	if githubOrganization != "" && githubAdmin == "" {
		return usage("--github-admin is required with --github-organization")
	}
	if githubAdmin != "" && githubPersonal == "" && githubOrganization == "" {
		return usage("--github-admin requires --github-personal or --github-organization")
	}
	if githubPersonal != "" && githubAdmin == "" {
		githubAdmin = githubPersonal
	}
	b, err := install.Embedded()
	if err != nil {
		return err
	}
	inv.releaseID = b.ID()
	opts.ReleaseUsername = os.Getenv("MAR_RELEASE_USERNAME")
	opts.ReleaseToken = os.Getenv("MAR_RELEASE_TOKEN")
	if err = install.Install(ctx, b, opts, in, out); err != nil {
		return err
	}
	if githubPersonal == "" && githubOrganization == "" {
		return nil
	}
	owner, ownerType := githubPersonal, "User"
	if githubOrganization != "" {
		owner, ownerType = githubOrganization, "Organization"
	}
	return githubConnect(ctx, opts, owner, ownerType, githubAdmin, b.ID(), out)
}

// verifySetupTimeout bounds verification's AWS identity check and
// configuration reads, before the fixture wait starts.
const verifySetupTimeout = 5 * time.Minute

// verifyWaitMargin is how long mar verify waits beyond the deployed workflow
// deadline, so a slow but valid fixture is observed to its own end.
const verifyWaitMargin = 10 * time.Minute

// verify runs the hosted fixture and waits until the deployed workflow
// deadline (deployment snapshot Workflow.TimeoutSeconds) plus a margin. It
// fails explicitly when the deadline cannot be read rather than guessing one.
func verify(ctx context.Context, inv *invocation, clients hosted.Clients, out io.Writer) error {
	setupCtx, cancel := context.WithTimeout(ctx, verifySetupTimeout)
	defer cancel()
	outputs, err := hosted.LoadOutputs(setupCtx, clients.SSM)
	if err != nil {
		return categorize("hosted_outputs_unavailable", err)
	}
	if outputs.DeploymentParameter == "" {
		return categorize("deployment_snapshot_unavailable", failure.New("the installed release does not publish its deployed workflow deadline (hosted outputs have no deploymentParameter); update it with mar install, then rerun mar verify"))
	}
	snapshot, err := hosted.LoadDeployment(setupCtx, clients.SSM, outputs.DeploymentParameter)
	if err != nil {
		return categorize("deployment_snapshot_unavailable", failure.Wrap("the deployed workflow deadline could not be read from the deployment snapshot: "+reviewer.FailureMessage(err), err))
	}
	wait := time.Duration(snapshot.Workflow.TimeoutSeconds)*time.Second + verifyWaitMargin
	ctx, cancelWait := context.WithTimeout(ctx, wait)
	defer cancelWait()
	return verifyFixture(ctx, inv, clients, outputs, out)
}

// verifyFixture passes only when the fixture execution SUCCEEDED and its
// committed normalization and provider manifests match the fixture contract
// (hosted.VerifyFixture). Step Functions' Cause is never printed or logged.
func verifyFixture(ctx context.Context, inv *invocation, clients hosted.Clients, outputs hosted.Outputs, out io.Writer) error {
	opts := hosted.StartOptions{Fixture: true, Stdout: out}
	started, err := hosted.Start(ctx, opts, clients, outputs)
	if started.RunID != "" {
		inv.runID = started.RunID
	}
	if err != nil {
		return categorize("fixture_start_failed", err)
	}
	inv.executionARN = started.ARN
	// Records that shared code logs while waiting and verifying (such as
	// service_failure) name this execution.
	ctx = logctx.With(ctx, "execution_arn", started.ARN, "run_id", started.RunID)
	slog.InfoContext(ctx, "fixture_started", "command", inv.command)
	result, err := hosted.Wait(ctx, clients.SFN, started.ARN)
	if result.Status != "" {
		inv.executionStatus, inv.executionError = safeToken(result.Status), safeToken(result.Error)
	}
	if err != nil {
		// Only a terminal status is the execution's verdict; a describe failure
		// or an ended local wait (possibly after observing RUNNING) is not.
		switch result.Status {
		case string(sfntypes.ExecutionStatusFailed), string(sfntypes.ExecutionStatusTimedOut), string(sfntypes.ExecutionStatusAborted):
			return categorize("fixture_execution_failed", failure.Wrap(fmt.Sprintf("fixture execution %s ended %s (error %s)", started.ARN, safeToken(result.Status), safeToken(result.Error)), err))
		}
		return unobserved(inv, started.ARN, err)
	}
	if err = hosted.VerifyFixture(ctx, clients.Store, started, result, opts); err != nil {
		return categorize("fixture_verification_failed", err)
	}
	fmt.Fprintln(out, "Hosted fixture succeeded. This verifies infrastructure, not native provider login or GitHub publication.")
	return nil
}

// unobserved reports a fixture execution whose local wait ended before a
// terminal status, naming why the wait ended (wait_end): the deployed
// workflow deadline passed, the operator interrupted it, or Step Functions
// could not describe the execution. The execution itself continues.
func unobserved(inv *invocation, arn string, err error) error {
	var message string
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		inv.waitEnd = "deadline"
		message = fmt.Sprintf("fixture execution %s was still running when the local wait ended at the deployed workflow deadline plus %d minutes; inspect it in Step Functions", arn, int(verifyWaitMargin.Minutes()))
	case errors.Is(err, context.Canceled):
		inv.waitEnd = "interrupted"
		message = "the local wait for fixture execution " + arn + " was interrupted before the execution finished; it continues in Step Functions, so inspect it there or rerun mar verify"
	default:
		inv.waitEnd = "describe_failed"
		message = "the result of fixture execution " + arn + " is unknown: " + reviewer.FailureMessage(err) + "; inspect it in Step Functions, then rerun mar verify"
	}
	return categorize("fixture_unobserved", failure.Wrap(message, err))
}

var tokenPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// commandPattern bounds an unknown command echoed into messages and logs.
var commandPattern = regexp.MustCompile(`^[a-z][a-z-]{0,31}$`)

// safeToken reports Step Functions status and error names only in their
// documented shape; anything else is external text and is withheld.
func safeToken(value string) string {
	if tokenPattern.MatchString(value) {
		return value
	}
	if value == "" {
		return "none"
	}
	return "unrecognized"
}

func commandName(arg string) string {
	switch arg {
	case "help", "--help", "-h":
		return "help"
	case "version", "--version":
		return "version"
	case "install", "verify", "access", "github":
		return arg
	}
	return "unknown"
}

// logFailure emits the command's one structured failure record: a stable
// reason, the MAR-authored message, the category of the underlying failure
// (cause_reason) and every correlation identity known.
func logFailure(ctx context.Context, inv *invocation, err error) {
	reason := "unclassified"
	var c *categorized
	var installErr *install.Error
	var onboardingErr *githubonboarding.Error
	switch {
	case errors.As(err, &c):
		reason = c.reason
	case errors.As(err, &installErr):
		reason = installErr.Reason
	case errors.As(err, &onboardingErr):
		reason = onboardingErr.Reason
	}
	attrs := []any{"command", inv.command, "reason", reason, "message", reviewer.FailureMessage(err)}
	var verification interface{ VerificationPhase() string }
	if errors.As(err, &verification) {
		attrs = append(attrs, "phase", verification.VerificationPhase())
	}
	for _, field := range [][2]string{{"account", inv.account}, {"region", inv.region}, {"release_id", inv.releaseID}, {"execution_arn", inv.executionARN}, {"run_id", inv.runID}, {"execution_status", inv.executionStatus}, {"execution_error", inv.executionError}, {"wait_end", inv.waitEnd}} {
		if field[1] != "" {
			attrs = append(attrs, field[0], field[1])
		}
	}
	httpStatus := 0
	if errors.As(err, &installErr) {
		for _, field := range [][2]string{{"stack_id", installErr.StackID}, {"change_set", installErr.ChangeSet}, {"image_target", installErr.ImageTarget}, {"registry", installErr.Registry}, {"registry_operation", installErr.RegistryOperation}} {
			if field[1] != "" {
				attrs = append(attrs, field[0], field[1])
			}
		}
		httpStatus = installErr.HTTPStatus
	}
	var managementErr *management.GitHubError
	githubCall := false
	if errors.As(err, &onboardingErr) {
		if onboardingErr.StateDigest != "" {
			attrs = append(attrs, "state_digest", onboardingErr.StateDigest)
		}
		if onboardingErr.Operation != "" {
			attrs = append(attrs, "github_operation", onboardingErr.Operation, "github_request_id", onboardingErr.GitHubRequestID)
			httpStatus, githubCall = onboardingErr.HTTPStatus, true
		}
	}
	if !githubCall && errors.As(err, &managementErr) {
		// A GitHub account lookup (access configure, or the connect
		// administrator check) keeps its GitHub call identity.
		httpStatus = managementErr.Status
		if managementErr.RequestID != "" {
			attrs = append(attrs, "github_request_id", managementErr.RequestID)
		}
	}
	// The underlying category: a management failure (configuration read or
	// write, GitHub account lookup) or a re-categorized onboarding failure.
	if cause, ok := management.Reason(err); ok && cause != reason {
		attrs = append(attrs, "cause_reason", cause)
	} else if inner := innerOnboardingReason(err); inner != "" && inner != reason {
		attrs = append(attrs, "cause_reason", inner)
	}
	if d, ok := artifacts.ServiceDetails(err); ok {
		attrs = append(attrs, "aws_service", d.Service, "aws_operation", d.Operation, "error_code", d.Code, "service_request_id", d.RequestID, "transport", d.Transport)
		if httpStatus == 0 {
			httpStatus = d.HTTPStatus
		}
	}
	if httpStatus != 0 {
		attrs = append(attrs, "http_status", httpStatus)
	}
	var types []string
	for cause := err; cause != nil && len(types) < 8; cause = errors.Unwrap(cause) {
		types = append(types, fmt.Sprintf("%T", cause))
	}
	attrs = append(attrs, "error_types", types)
	level := slog.LevelError
	if reason == "invalid_arguments" || reason == "installation_not_confirmed" {
		level = slog.LevelWarn
	}
	slog.Log(ctx, level, "mar_command_failed", attrs...)
}

// innerOnboardingReason is the reason of an onboarding failure that another
// onboarding failure re-categorized, if any.
func innerOnboardingReason(err error) string {
	var outer *githubonboarding.Error
	if !errors.As(err, &outer) {
		return ""
	}
	var inner *githubonboarding.Error
	if errors.As(outer.Cause, &inner) {
		return inner.Reason
	}
	return ""
}
