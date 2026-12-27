package browserinstall

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubonboarding"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
)

// authoredFailure gives browser_install_failed its explanation. An error that
// already carries a MAR-authored installer failure is returned unchanged. Any
// other error is wrapped, for the log only, with:
//   - MAR's text for its sentinels management.ErrMissing and
//     management.ErrExists, matched with errors.Is;
//   - for a MAR account service error, licensing.Explanation of its code,
//     which never contains the code (the screened code is on
//     browser_install_stopped);
//   - otherwise lifecycle.SafeDiagnostic(err), main's rendering of lifecycle
//     and installer failures, with an AWS code that fails logctx.Token
//     withheld and a fixed note when the data ended early
//     (io.ErrUnexpectedEOF).
//
// The account service's own message is never copied. browser_install_failed
// also gets the typed cause fields from logctx.CauseOf.
func authoredFailure(err error) error {
	if err == nil || logctx.CauseOf(err).Detail != "" {
		return err
	}
	for _, sentinel := range []error{management.ErrMissing, management.ErrExists} {
		if errors.Is(err, sentinel) {
			return failure.Wrap(sentinel.Error(), err)
		}
	}
	var remote *licensing.Error
	if errors.As(err, &remote) {
		return failure.Wrap(licensing.Explanation(remote.Code), err)
	}
	explanation := lifecycle.SafeDiagnostic(err)
	// SafeDiagnostic shows an AWS code as given; this log line writes it only
	// when it passes logctx.Token (the code field is screened the same way).
	var api smithy.APIError
	if errors.As(err, &api) && logctx.Token(api.ErrorCode()) == "" {
		explanation = strings.ReplaceAll(explanation, "AWS "+api.ErrorCode(), "AWS error")
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		explanation += "; the data ended before its expected end"
	}
	return failure.Wrap(explanation, err)
}

// LogFailure writes browser_install_failed for an error Run returned. Run
// passes every failure through authoredFailure, so the cause fields carry the
// explanation.
func LogFailure(ctx context.Context, err error) {
	slog.ErrorContext(ctx, "browser_install_failed", "reason", "installation_failed", logctx.CauseOf(err).Attr())
}

// Keep the approved setup message separate from the actionable structured
// failure. Installer fields are authored metadata; never log raw registry text.
func logInstallFailure(ctx context.Context, attrs []any, result error) {
	attrs = append(attrs, "preparation_code", install.NativeFailureCode(result))
	var detail *install.Error
	if errors.As(result, &detail) {
		if detail.ImageTarget != "" {
			attrs = append(attrs, "image_target", detail.ImageTarget)
		}
		if detail.Registry != "" {
			attrs = append(attrs, "registry", detail.Registry)
		}
		if detail.RegistryOperation != "" {
			attrs = append(attrs, "registry_operation", detail.RegistryOperation)
		}
		if detail.HTTPStatus != 0 {
			attrs = append(attrs, "service_http_status", detail.HTTPStatus)
		}
	}
	slog.ErrorContext(ctx, "browser_install_stopped", attrs...)
}

type Options struct {
	LogLevel                                                                                               string
	Installation, Account, Region, ReleaseID, Token, SetupToken, ReleaseSHA, WorkerSHA, Phase, CacheBucket string
	AdminID                                                                                                int64
	Callback                                                                                               Callback
	// LambdaArchives are the Lambda packages the running worker carries.
	LambdaArchives install.LambdaArchives
}
type Callback struct{ RequestID string }
type Cache struct {
	InstallerInterface                                             int
	Bucket, Release, WorkerKey, ManifestKey, WorkerSHA, ReleaseSHA string
}

func Run(ctx context.Context, opts Options) (result error) {
	defer func() { result = authoredFailure(result) }()
	owned := false
	failureReason := "setup_state_unavailable"
	if opts.Account == "" || opts.Region == "" || opts.AdminID <= 0 || len(opts.ReleaseID) != 64 || opts.CacheBucket == "" {
		return failure.New("AWS-approved installation parameters are invalid")
	}
	if opts.Phase != "bootstrap" && opts.Phase != "github" && opts.Phase != "complete" {
		return failure.New("installation phase is invalid")
	}
	cfg, err := install.AWSConfig(ctx, install.Options{Account: opts.Account, Region: opts.Region})
	if err != nil {
		return err
	}
	p := ssm.NewFromConfig(cfg)
	cfn := cloudformation.NewFromConfig(cfg)
	storage := s3.NewFromConfig(cfg)
	progress := func(phase, message string) error {
		return writeProgress(ctx, p, opts.ReleaseID, phase, message)
	}
	defer func() {
		if result != nil && owned {
			reportCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
			defer cancel()
			if opts.Phase == "bootstrap" {
				var current githubonboarding.BrowserProgress
				readErr := githubonboarding.ReadSetup(reportCtx, p, "progress", &current)
				if readErr != nil && !errors.Is(readErr, management.ErrMissing) {
					slog.ErrorContext(reportCtx, "browser_install_status_failed", "reason", "progress_read_failed", "error_type", fmt.Sprintf("%T", readErr), "message", "Saved installation progress could not be checked and was preserved. Inspect SSM access and workflow/build logs before retrying renewal.")
					return
				}
				if readErr == nil && current.Phase != "downloading" && current.Phase != "installing" && current.Phase != "failed" && current.Phase != "starting" && current.Phase != "verifying_administrator" && current.Phase != "waiting_github" && current.Phase != "paused" {
					// Renewal failures must not erase later setup or deployment
					// progress, including when the original approval was not used.
					slog.ErrorContext(reportCtx, "browser_install_renewal_failed", "reason", "later_progress_preserved", "saved_phase", current.Phase, "message", "Setup-link renewal failed; existing installation progress was preserved. Inspect the workflow/build logs and retry renewal using the original approval.")
					return
				}
			}
			reason := failureReason
			var installationError *install.Error
			if errors.As(result, &installationError) && installationError.Reason == "lambda_quota_insufficient" {
				reason = installationError.Reason
			}
			attrs := []any{"reason", reason, "phase", opts.Phase, "release_id", opts.ReleaseID, "execution_arn", os.Getenv("MAR_INSTALL_EXECUTION"), "error_type", fmt.Sprintf("%T", result)}
			var remote *licensing.Error
			if errors.As(result, &remote) {
				attrs = append(attrs, "service_http_status", remote.Status)
				if code := logctx.Token(remote.Code); code != "" {
					attrs = append(attrs, "service_error_code", code)
				}
				if id := logctx.Token(remote.RequestID); id != "" {
					attrs = append(attrs, "service_request_id", id)
				}
			}
			var transport *licensing.ClientError
			if errors.As(result, &transport) {
				attrs = append(attrs, "service_operation", transport.Operation, "service_failure", transport.Category, "service_http_status", transport.Status)
			}
			logInstallFailure(reportCtx, attrs, result)
			e := githubonboarding.WriteSetup(reportCtx, p, "progress", githubonboarding.BrowserProgress{Execution: os.Getenv("MAR_INSTALL_EXECUTION"), Phase: "failed", Message: githubonboarding.SetupFailureMessage(reason), Reason: reason, Release: opts.ReleaseID, Updated: time.Now().UTC()}, true)
			if e != nil {
				slog.ErrorContext(reportCtx, "browser_install_status_failed", "reason", "status_write_failed")
			}
		}
	}()
	if opts.Phase == "bootstrap" {
		var override struct {
			Token        string `json:"token"`
			Installation string `json:"installation_id"`
			Release      string `json:"release_id"`
			Expires      int64  `json:"expires_at"`
		}
		if e := githubonboarding.ReadSetup(ctx, p, "download-authorization", &override); e == nil {
			if override.Installation != opts.Installation || override.Release != opts.ReleaseID || len(override.Token) != 43 {
				return failure.New("fresh download authorization is invalid or expired; renew download access through ContinueSetup")
			}
			if override.Expires > time.Now().Unix() {
				opts.Token = override.Token
			}
		} else if !errors.Is(e, management.ErrMissing) {
			return e
		}
	}

	identity := githubonboarding.BrowserIdentity{Release: opts.ReleaseID, Account: opts.Account, Region: opts.Region}
	var saved githubonboarding.BrowserIdentity
	if err = githubonboarding.ReadSetup(ctx, p, "identity", &saved); errors.Is(err, management.ErrMissing) {
		if opts.Phase != "bootstrap" {
			return failure.New("installation identity is missing")
		}
		// Never adopt an existing full installation as a new browser installation.
		existing, lookupErr := cfn.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: aws.String("MultiAgentReviewer")})
		if lookupErr == nil && existing != nil && len(existing.Stacks) > 0 {
			return failure.New("an application already exists; use its existing dashboard and update process")
		}
		if lookupErr == nil {
			return failure.New("AWS did not establish application absence; refusing initial identity adoption")
		}
		if lookupErr != nil && !missingStack(lookupErr) {
			return failure.Wrap(fmt.Sprintf("existing application could not be inspected (%T)", lookupErr), lookupErr)
		}
		owned = true
		if err = progress("verifying_administrator", "Verifying the exact GitHub administrator approved in AWS."); err != nil {
			return err
		}
		failureReason = "administrator_verification_failed"
		identity.Admin, err = installationAdministrator(ctx, p, cfg, opts)
		if err != nil {
			return err
		}
		if err = githubonboarding.WriteSetup(ctx, p, "identity", identity, false); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if saved.Admin.ID != opts.AdminID || saved.Release != identity.Release || saved.Account != opts.Account || saved.Region != opts.Region {
		return failure.New("installation belongs to another administrator or release; refusing to replace it")
	} else if saved.Admin.Type != "User" || !management.ValidUsername(saved.Admin.Login) {
		return failure.New("saved GitHub administrator identity is invalid")
	} else {
		identity = saved
	}
	owned = true
	if opts.Phase == "bootstrap" {
		if err = management.SeedLicenseIdentity(ctx, p, opts.Installation); err != nil {
			return err
		}
	}
	if execution := os.Getenv("MAR_INSTALL_EXECUTION"); execution != "" {
		parts := strings.Split(execution, ":execution:")
		if len(parts) != 2 {
			return failure.New("installation workflow execution is invalid")
		}
		name, _, ok := strings.Cut(parts[1], ":")
		if !ok || name != "MultiAgentReviewerInstaller" {
			return failure.New("installation workflow execution is invalid")
		}
		machine := parts[0] + ":stateMachine:" + name
		if err = githubonboarding.WriteSetup(ctx, p, "workflow", machine, true); err != nil {
			return err
		}
		if err = githubonboarding.WriteSetup(ctx, p, "execution", execution, true); err != nil {
			return err
		}
	}
	if buildID := os.Getenv("CODEBUILD_BUILD_ID"); buildID != "" {
		if err = githubonboarding.WriteSetup(ctx, p, "build", buildID, true); err != nil {
			return err
		}
	}
	logctx.Phase(ctx, "load_installation_release")
	var bundle install.Bundle
	var directory string
	if opts.Phase == "bootstrap" {
		if len(opts.SetupToken) != 43 || len(opts.Token) != 43 || len(opts.ReleaseSHA) != 64 {
			return failure.New("limited installation authorization is invalid")
		}
		cache, cacheErr := readCache(ctx, p)
		if cacheErr == nil {
			if cache.Bucket != opts.CacheBucket || cache.Release != opts.ReleaseID || cache.WorkerSHA != opts.WorkerSHA || cache.ManifestKey == "" || cache.ReleaseSHA != opts.ReleaseSHA {
				return failure.New("cached installation does not match the requested release")
			}
			application, err := cfn.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: aws.String("MultiAgentReviewer")})
			if err != nil && !missingStack(err) {
				return failure.Wrap(fmt.Sprintf("existing application could not be inspected (%T)", err), err)
			}
			if output(application, "ManagementUrl") != "" && output(application, "WebhookUrl") != "" {
				attempt := githubonboarding.BrowserAttempt{Digest: githubonboarding.SetupDigest(opts.SetupToken), Expires: time.Now().Add(24 * time.Hour).Unix()}
				if err = writeAttempt(ctx, p, attempt); err != nil {
					return err
				}
				var previous githubonboarding.BrowserProgress
				progressErr := githubonboarding.ReadSetup(ctx, p, "progress", &previous)
				if progressErr != nil && !errors.Is(progressErr, management.ErrMissing) {
					return progressErr
				}
				// Renewal must repair an interrupted bootstrap's status without
				// rolling later GitHub/deployment work back to its initial step.
				if errors.Is(progressErr, management.ErrMissing) || previous.Phase == "failed" || previous.Phase == "paused" || previous.Phase == "downloading" || previous.Phase == "installing" {
					var connected string
					connectedErr := githubonboarding.ReadSetup(ctx, p, "github-connected", &connected)
					if connectedErr != nil && !errors.Is(connectedErr, management.ErrMissing) {
						return connectedErr
					}
					if connectedErr == nil {
						if connected != opts.ReleaseID {
							return failure.New("GitHub setup does not match the approved release")
						}
						err = progress("confirm_installation", "GitHub is connected. Sign in with your approved GitHub account to complete installation.")
					} else {
						err = progress("connect_github", "AWS endpoints are ready. Choose your GitHub App owner and connect GitHub.")
					}
					if err != nil {
						return err
					}
				}
				return saveBootstrapResult(ctx, p, opts.Callback.RequestID, output(application, "ManagementUrl"), opts.SetupToken)
			}

		} else if !errors.Is(cacheErr, management.ErrMissing) {
			return cacheErr
		}
		if err = progress("downloading", "Verifying and caching release metadata in AWS."); err != nil {
			return err
		}
		directory, err = os.MkdirTemp("", "mar-browser-")
		if err != nil {
			return err
		}
		defer func() {
			if cleanupErr := os.RemoveAll(directory); cleanupErr != nil {
				result = errors.Join(authoredFailure(result), failure.Wrap("private release temporary storage could not be removed", cleanupErr))
			}
		}()
		failureReason = "release_download_failed"
		manifest := filepath.Join(directory, "release.json")
		if cacheErr == nil {
			err = cachedRelease(ctx, storage, cache, opts.Account, manifest)
		} else {
			err = downloadRelease(ctx, opts.Token, opts.ReleaseSHA, manifest)
		}
		if err != nil {
			return err
		}
		failureReason = "release_verification_failed"
		raw, err := os.ReadFile(manifest)
		if err != nil {
			return err
		}
		bundle, err = install.DecodeBundle(raw)
		if err != nil {
			return err
		}
		if bundle.ID() != opts.ReleaseID || bundle.NativeWorkerSHA != opts.WorkerSHA {
			return failure.New("release identity does not match AWS approval")
		}
		failureReason = "release_cache_failed"
		if cacheErr != nil {
			prefix := "browser-releases/" + opts.ReleaseID + "/"
			cache = Cache{InstallerInterface: 5, Bucket: opts.CacheBucket, Release: opts.ReleaseID, WorkerKey: prefix + "worker", ManifestKey: prefix + "release.json", WorkerSHA: opts.WorkerSHA, ReleaseSHA: opts.ReleaseSHA}
			worker, e := os.Executable()
			if e != nil {
				return e
			}
			for key, fileName := range map[string]string{cache.WorkerKey: worker, cache.ManifestKey: manifest} {
				file, e := os.Open(fileName)
				if e != nil {
					return e
				}
				_, e = storage.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(cache.Bucket), ExpectedBucketOwner: aws.String(opts.Account), Key: aws.String(key), Body: file})
				file.Close()
				if e != nil {
					return failure.Wrap(fmt.Sprintf("verified release cache could not be saved (%T)", e), e)
				}
			}
			if err = githubonboarding.WriteSetup(ctx, p, "cache", cache, true); err != nil {
				return err
			}
		}
		// The cache is saved; a later approval or SSM failure is not a cache failure.
		failureReason = "setup_state_unavailable"

		// Only an AWS-authorized bootstrap build can renew this limited
		// attempt. The frozen administrator and App credentials never change.
		attempt := githubonboarding.BrowserAttempt{Digest: githubonboarding.SetupDigest(opts.SetupToken), Expires: time.Now().Add(24 * time.Hour).Unix()}

		if err = writeAttempt(ctx, p, attempt); err != nil {
			return err
		}
		if err = progress("installing", "Installing the permanent dashboard and webhook endpoints in your AWS account."); err != nil {
			return err
		}
		failureReason = "dashboard_deployment_failed"
		installOpts := install.Options{Account: opts.Account, Region: opts.Region, LifecycleTemplateBucket: opts.CacheBucket, LogLevel: opts.LogLevel, LambdaArchives: opts.LambdaArchives, NativeProgress: func(message string) error { return progress("installing", message) }}
		logctx.Phase(ctx, "plan_bootstrap_stack")
		if err = install.BrowserPhase(ctx, bundle, installOpts, true); err != nil {
			var native *install.Error
			if errors.As(err, &native) && (native.Reason == "native_tool_preparation_failed" || native.Reason == "native_runtime_mismatch" || native.Reason == "native_recipe_mismatch") {
				failureReason = "native_tool_preparation_failed"
			}
			return err
		}

		if err = progress("connect_github", "AWS endpoints are ready. Choose your GitHub App owner and connect GitHub."); err != nil {
			return err
		}
		application, err := cfn.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: aws.String("MultiAgentReviewer")})
		if err != nil {
			return failure.Wrap(fmt.Sprintf("application stack could not be read (%T)", err), err)
		}
		return saveBootstrapResult(ctx, p, opts.Callback.RequestID, output(application, "ManagementUrl"), opts.SetupToken)
	}
	cache, err := readCache(ctx, p)
	if err != nil {
		return err
	}
	if cache.Bucket != opts.CacheBucket || cache.Release != opts.ReleaseID || len(cache.ReleaseSHA) != 64 || cache.ManifestKey == "" {
		return failure.New("cached release is invalid")
	}
	object, err := storage.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(cache.Bucket), Key: aws.String(cache.ManifestKey), ExpectedBucketOwner: aws.String(opts.Account)})
	if err != nil {
		return failure.Wrap(fmt.Sprintf("cached release manifest could not be read (%T)", err), err)
	}
	raw, err := io.ReadAll(io.LimitReader(object.Body, maxReleaseBytes+1))
	object.Body.Close()
	if err != nil || len(raw) > int(maxReleaseBytes) || fmt.Sprintf("%x", sha256.Sum256(raw)) != cache.ReleaseSHA {
		return failure.Wrap("cached release checksum or size verification failed", err)
	}
	bundle, err = install.DecodeBundle(raw)
	if err != nil || bundle.ID() != opts.ReleaseID || bundle.NativeWorkerSHA != cache.WorkerSHA {
		return failure.Wrap("cached release manifest failed verification", err)
	}
	if opts.Phase == "github" {
		var previous githubonboarding.BrowserProgress
		if readErr := githubonboarding.ReadSetup(ctx, p, "progress", &previous); readErr != nil && !errors.Is(readErr, management.ErrMissing) {
			slog.WarnContext(ctx, "browser_install_previous_progress_unavailable", "phase", opts.Phase, "execution_arn", os.Getenv("MAR_INSTALL_EXECUTION"), "error_type", fmt.Sprintf("%T", readErr))
		}
		phase, message := "connecting_github", "Preparing or verifying your GitHub App connection in AWS."
		if previous.Release == opts.ReleaseID && (previous.Phase == string(githubonboarding.AwaitingRepositoryApproval) || previous.Phase == "verifying_github_repositories") {
			phase, message = "verifying_github_repositories", "Verifying your GitHub repository access."
		}
		if err = progress(phase, message); err != nil {
			return err
		}
		var owner githubonboarding.Owner
		if err = githubonboarding.ReadSetup(ctx, p, "selection", &owner); err != nil {
			return err
		}
		if owner.ID <= 0 {
			return failure.New("selected GitHub owner identity is invalid")
		}
		// Bound AWS and GitHub work. A run ends successfully at each approval
		// checkpoint so no build stays open while the owner is on GitHub.
		phaseCtx, cancel := context.WithTimeout(ctx, 20*time.Minute)
		defer cancel()
		failureReason = "github_connection_failed"
		controls, err := readLifecycle(ctx, p)
		if err != nil {
			return err
		}
		err = githubonboarding.Connect(phaseCtx, githubonboarding.ConnectOptions{LifecycleURL: controls.URL, Owner: owner.Login, OwnerType: owner.Type, OwnerID: owner.ID, Admin: identity.Admin.Login, AdminID: identity.Admin.ID, BundleID: bundle.ID(), OnRequest: func(req githubonboarding.Request) error {
			return githubonboarding.WriteSetup(ctx, p, "onboarding", req.State, true)
		}}, githubonboarding.ConnectClients{SSM: p, CFN: cfn})
		switch {
		case errors.Is(err, githubonboarding.AwaitingAppApproval):
			return progress(string(githubonboarding.AwaitingAppApproval), "Approve App creation on GitHub to continue.")
		case errors.Is(err, githubonboarding.AwaitingRepositoryApproval):
			if phase == "verifying_github_repositories" {
				return progress(string(githubonboarding.AwaitingRepositoryApproval), githubonboarding.RepositoryAccessNotFound)
			}
			return progress(string(githubonboarding.AwaitingRepositoryApproval), "Choose repositories on GitHub, then verify access from this setup page.")
		case err != nil:
			return err
		}
		if err = BindLifecycle(ctx, cfg, p, bundle, false); err != nil {
			return err
		}
		if err = githubonboarding.WriteSetup(ctx, p, "github-connected", bundle.ID(), true); err != nil {
			return err
		}
		return progress("confirm_installation", "GitHub is connected. Sign in with your approved GitHub account to complete installation.")
	}
	var connected string
	if err = githubonboarding.ReadSetup(ctx, p, "github-connected", &connected); err != nil || connected != bundle.ID() {
		return failure.Wrap("GitHub App installation has not completed", err)
	}
	var confirmation string
	if err = githubonboarding.ReadSetup(ctx, p, "complete", &confirmation); err != nil || confirmation != bundle.ID() {
		return failure.Wrap("the approved GitHub administrator has not confirmed deployment", err)
	}
	config, err := management.LoadConfig(ctx, p)
	if err != nil || config.Owner.ID != identity.Admin.ID {
		return failure.Wrap("GitHub sign-in is not bound to the AWS-approved administrator", err)
	}
	if err = progress("completing", "Completing review infrastructure behind your permanent endpoints. GitHub and provider settings are preserved."); err != nil {
		return err
	}
	failureReason = "review_infrastructure_failed"
	installOpts := install.Options{Account: opts.Account, Region: opts.Region, LambdaArchives: opts.LambdaArchives}
	controls, e := readLifecycle(ctx, p)
	if e != nil {
		return e
	}
	prior, e := (lifecycle.Store{API: dynamodb.NewFromConfig(cfg), Table: controls.Table}).Read(ctx)
	if e != nil {
		return failure.Wrap("original lifecycle setup binding is unavailable; preserve setup records", e)
	}
	binding := prior.Binding
	if binding.Account != opts.Account || binding.Region != opts.Region || binding.OwnerID != config.Owner.ID || binding.Installed != bundle.ID() {
		return failure.New("original lifecycle setup binding does not match this installation")
	}
	installOpts.ApplicationBaseline = &install.StackIdentity{ID: binding.AppStack, Release: binding.Installed, Outputs: map[string]string{"ManagementUrl": binding.ManagementOrigin, "WebhookUrl": binding.WebhookOrigin, "ManagementAuthTable": binding.AppTable}}
	logctx.Phase(ctx, "plan_application_stack")
	if err = install.BrowserPhase(ctx, bundle, installOpts, false); err != nil {
		return err
	}
	if err = BindLifecycle(ctx, cfg, p, bundle, true); err != nil {
		return err
	}
	failureReason = "account_connection_failed"
	if err := progress("linking_account", "AWS resources are ready. Securely linking the original MAR account."); err != nil {
		return err
	}
	application, err := cfn.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: aws.String("MultiAgentReviewer")})
	if err != nil {
		return failure.Wrap(fmt.Sprintf("application stack could not be read (%T)", err), err)
	}
	table := output(application, "ManagementAuthTable")
	if table == "" {
		return failure.New("the installation's account connection storage is missing")
	}
	connection := management.LicenseConnection{Store: management.DynamoStore{API: dynamodb.NewFromConfig(cfg), Table: table}, Parameters: p, Client: licensing.NewClient(), SignSetup: func(ctx context.Context, binding string) (map[string]string, error) {
		return setupAWSIdentity(ctx, cfg, binding)
	}}
	proof, err := p.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String("/multi-agent-reviewer/license/setup-link/" + opts.Installation), WithDecryption: aws.Bool(true)})
	if err != nil || proof == nil || proof.Parameter == nil || proof.Parameter.Type != ssmtypes.ParameterTypeSecureString || len(aws.ToString(proof.Parameter.Value)) != 43 {
		return failure.Wrap("private initial account-link authorization is unavailable", err)
	}
	if err := connection.ConnectSetup(ctx, opts.Installation, opts.ReleaseID, aws.ToString(proof.Parameter.Value), "AWS account "+opts.Account); err != nil {
		return err
	}
	if err := reportLifecycle(ctx, cfg, p, &connection); err != nil {
		return err
	}
	if err := progress("complete", "AWS resources are ready, GitHub is connected, and your MAR account is linked. Continue to your workspace to connect the required review providers."); err != nil {
		return err
	}
	cleanupInstallerRole(ctx, cfg)
	return nil
}

const (
	installerRoleName       = "MultiAgentReviewerInstallation"
	installerRolePolicyName = "CustomerInstallation"
)

func iamEndpoint(cfg aws.Config) string {
	for _, key := range []string{"AWS_ENDPOINT_URL_IAM", "AWS_ENDPOINT_URL"} {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			return strings.TrimRight(value, "/")
		}
	}
	if cfg.BaseEndpoint != nil && strings.TrimSpace(*cfg.BaseEndpoint) != "" {
		return strings.TrimRight(*cfg.BaseEndpoint, "/")
	}
	return "https://iam.amazonaws.com"
}

func cleanupInstallerRole(ctx context.Context, cfg aws.Config) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	form := url.Values{
		"Action":     {"DeleteRolePolicy"},
		"PolicyName": {installerRolePolicyName},
		"RoleName":   {installerRoleName},
		"Version":    {"2010-05-08"},
	}.Encode()
	request, err := http.NewRequestWithContext(cleanupCtx, http.MethodPost, iamEndpoint(cfg)+"/", strings.NewReader(form))
	if err != nil {
		slog.WarnContext(ctx, "installer_role_policy_cleanup_failed", "reason", "request_build_failed", "error_type", fmt.Sprintf("%T", err))
		return
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	creds, err := cfg.Credentials.Retrieve(cleanupCtx)
	if err != nil {
		slog.WarnContext(ctx, "installer_role_policy_cleanup_failed", "reason", "credentials_unavailable", "error_type", fmt.Sprintf("%T", err))
		return
	}
	sum := sha256.Sum256([]byte(form))
	if err := v4.NewSigner().SignHTTP(cleanupCtx, creds, request, hex.EncodeToString(sum[:]), "iam", "us-east-1", time.Now()); err != nil {
		slog.WarnContext(ctx, "installer_role_policy_cleanup_failed", "reason", "request_sign_failed", "error_type", fmt.Sprintf("%T", err))
		return
	}
	client := cfg.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(request)
	if err != nil {
		slog.WarnContext(ctx, "installer_role_policy_cleanup_failed", "reason", "transport_failed", "error_type", fmt.Sprintf("%T", err))
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16384))
	if resp.StatusCode == http.StatusOK {
		slog.InfoContext(ctx, "installer_role_policy_deleted", "role", installerRoleName, "policy", installerRolePolicyName)
		return
	}
	var errResp struct {
		Error struct {
			Code string `xml:"Code"`
		} `xml:"Error"`
	}
	_ = xml.Unmarshal(body, &errResp)
	if errResp.Error.Code == "NoSuchEntity" {
		slog.InfoContext(ctx, "installer_role_policy_deleted", "role", installerRoleName, "policy", installerRolePolicyName, "already_absent", true)
		return
	}
	attrs := []any{"reason", "iam_rejected", "http_status", resp.StatusCode}
	if code := logctx.Token(errResp.Error.Code); code != "" {
		attrs = append(attrs, "error_code", code)
	}
	slog.WarnContext(ctx, "installer_role_policy_cleanup_failed", attrs...)
}

// writeProgress saves the phase the wizard shows. Phases that start automatic
// AWS work are logged at Info before the work; completion is logged once saved.
func writeProgress(ctx context.Context, p githubonboarding.Parameters, release, phase, message string) error {
	log := func() {
		slog.InfoContext(ctx, "browser_install_progress", "phase", phase, "release_id", release, "execution_arn", os.Getenv("MAR_INSTALL_EXECUTION"))
	}
	switch phase {
	case "verifying_administrator", "downloading", "connecting_github", "verifying_github_repositories", "linking_account":
		log()
	}
	err := githubonboarding.WriteSetup(ctx, p, "progress", githubonboarding.BrowserProgress{Execution: os.Getenv("MAR_INSTALL_EXECUTION"), Phase: phase, Message: message, Release: release, Updated: time.Now().UTC()}, true)
	if err == nil && phase == "complete" {
		log()
	}
	return err
}

func output(result *cloudformation.DescribeStacksOutput, key string) string {
	if result == nil || len(result.Stacks) != 1 {
		return ""
	}
	for _, o := range result.Stacks[0].Outputs {
		if aws.ToString(o.OutputKey) == key {
			return aws.ToString(o.OutputValue)
		}
	}
	return ""
}

// Persist verified endpoint readiness for installation progress.
// Only the private starter responds to CloudFormation; workers never do.
func saveBootstrapResult(ctx context.Context, p management.Parameters, requestID, managementURL, token string) error {
	logctx.Phase(ctx, "commit_bootstrap_result")
	if requestID == "" || strings.ContainsAny(requestID, "/\\") || managementURL == "" {
		return failure.New("bootstrap confirmation identity is invalid")
	}
	if err := githubonboarding.WriteSetup(ctx, p, "bootstrap-result/"+requestID, map[string]string{"RequestId": requestID, "SetupURL": strings.TrimRight(managementURL, "/") + "/setup?token=" + token}, true); err != nil {
		return err
	}
	var frozen struct {
		Installation string `json:"installation"`
		Release      string `json:"release"`
	}
	if err := githubonboarding.ReadSetup(ctx, p, "control", &frozen); err != nil {
		return err
	}
	outcome := map[string]string{"installation": frozen.Installation, "release": frozen.Release, "management_url": managementURL}
	// Encrypt the dashboard URL for the browser that generated this setup token,
	// valid as long as the current setup attempt.
	var attempt githubonboarding.BrowserAttempt
	if err := githubonboarding.ReadSetup(ctx, p, "attempt", &attempt); err != nil {
		return err
	}
	if attempt.Digest != githubonboarding.SetupDigest(token) {
		return failure.New("setup authorization differs from the existing approval")
	}
	if attempt.Expires > time.Now().Unix() {
		handoff, err := sealSetupHandoff(token, frozen.Installation, frozen.Release, managementURL, attempt.Expires)
		if err != nil {
			return err
		}
		outcome["handoff"] = handoff
	}

	return githubonboarding.WriteSetup(ctx, p, "bootstrap-outcome", outcome, true)
}

// Direct worker fallback uses the same vendor-authenticated boundary as the
// short preflight. It never sleeps or calls unauthenticated GitHub.
func installationAdministrator(ctx context.Context, p management.Parameters, cfg aws.Config, opts Options) (management.User, error) {
	proof, err := prepareConnectionProof(ctx, p, opts.Installation)
	if err != nil {
		return management.User{}, err
	}
	digest := sha256.Sum256([]byte(proof))
	awsIdentity, err := setupAWSIdentity(ctx, cfg, opts.Installation+":"+opts.ReleaseID+":"+hex.EncodeToString(digest[:]))
	if err != nil {
		return management.User{}, err
	}
	raw, _ := json.Marshal(map[string]any{"installation_id": opts.Installation, "release_id": opts.ReleaseID, "admin_id": opts.AdminID, "connection_hash": hex.EncodeToString(digest[:]), "aws_identity": awsIdentity})
	req, err := http.NewRequestWithContext(ctx, "POST", vendorOrigin+"/api/installation-downloads/profile", bytes.NewReader(raw))
	if err != nil {
		return management.User{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+opts.Token)
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		return management.User{}, failure.Wrap(fmt.Sprintf("administrator profile transport is unavailable (%T); resume through ContinueSetup", err), err)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return management.User{}, failure.New(fmt.Sprintf("administrator profile verification paused (HTTP %d); open ContinueSetup for retry timing, download renewal and diagnostics", response.StatusCode))
	}
	var profile struct {
		ID           int64  `json:"id"`
		Login        string `json:"login"`
		Type         string `json:"type"`
		Installation string `json:"installation_id"`
		Release      string `json:"release_id"`
		Expires      int64  `json:"expires_at"`
	}
	if json.NewDecoder(io.LimitReader(response.Body, 16384)).Decode(&profile) != nil || profile.ID != opts.AdminID || profile.Type != "User" || !management.ValidUsername(profile.Login) || profile.Installation != opts.Installation || profile.Release != opts.ReleaseID || profile.Expires <= time.Now().Unix() {
		return management.User{}, failure.New("administrator profile does not match the exact AWS-approved ID, type and release")
	}
	// Atomic create only: an existing record is this token, the starter's marker
	// or a renewal published during this check. Only renewal replaces it.
	if err := githubonboarding.CreateSetup(ctx, p, "download-authorization", map[string]any{"token": opts.Token, "installation_id": opts.Installation, "release_id": opts.ReleaseID, "expires_at": profile.Expires}); err != nil {
		return management.User{}, err
	}
	return management.User{ID: profile.ID, Login: profile.Login, Type: profile.Type}, nil
}
func writeAttempt(ctx context.Context, p management.Parameters, next githubonboarding.BrowserAttempt) error {
	var current githubonboarding.BrowserAttempt
	err := githubonboarding.ReadSetup(ctx, p, "attempt", &current)
	if err == nil {
		if current.Digest != next.Digest {
			return failure.New("setup authorization differs from the existing approval")
		}
		return nil
	} else if !errors.Is(err, management.ErrMissing) {
		return err
	}
	return githubonboarding.WriteSetup(ctx, p, "attempt", next, err == nil)
}

func missingStack(err error) bool {
	var api smithy.APIError
	return errors.As(err, &api) && api.ErrorCode() == "ValidationError" && strings.Contains(api.ErrorMessage(), "does not exist")
}

// Only the trusted preflight/installer can read this write-once secret. Public
// setup/control and progress roles never receive it or permission to read it.
func prepareConnectionProof(ctx context.Context, p management.Parameters, installation string) (string, error) {
	name := "/multi-agent-reviewer/license/setup-link/" + installation
	read := func() (string, error) {
		out, err := p.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(name), WithDecryption: aws.Bool(true)})
		if err != nil {
			return "", failure.Wrap(fmt.Sprintf("private initial account-link authorization could not be read (%T)", err), err)
		}
		if out == nil || out.Parameter == nil || out.Parameter.Type != ssmtypes.ParameterTypeSecureString || len(aws.ToString(out.Parameter.Value)) != 43 {
			return "", failure.New("private initial account-link authorization is invalid")
		}
		return aws.ToString(out.Parameter.Value), nil
	}
	if proof, err := read(); err == nil {
		return proof, nil
	} else {
		var missing *ssmtypes.ParameterNotFound
		if !errors.As(err, &missing) {
			return "", failure.Wrap(fmt.Sprintf("private initial account-link authorization could not be read (%T)", err), err)
		}
	}
	var bytes [32]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return "", err
	}
	proof := base64.RawURLEncoding.EncodeToString(bytes[:])
	if _, err := p.PutParameter(ctx, &ssm.PutParameterInput{Name: aws.String(name), Value: aws.String(proof), Type: ssmtypes.ParameterTypeSecureString, Overwrite: aws.Bool(false)}); err != nil {
		return read()
	}
	return proof, nil
}

func setupAWSIdentity(ctx context.Context, cfg aws.Config, binding string) (map[string]string, error) {
	request, err := http.NewRequestWithContext(ctx, "GET", "https://sts."+cfg.Region+".amazonaws.com/?Action=GetCallerIdentity&Version=2011-06-15", nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("X-Mar-Installation", binding)
	credentials, err := cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return nil, failure.Wrap(fmt.Sprintf("AWS setup identity could not be signed (%T)", err), err)
	}
	empty := sha256.Sum256(nil)
	if err := v4.NewSigner().SignHTTP(ctx, credentials, request, hex.EncodeToString(empty[:]), "sts", cfg.Region, time.Now()); err != nil {
		return nil, failure.Wrap(fmt.Sprintf("AWS setup identity could not be signed (%T)", err), err)
	}
	headers := map[string]string{}
	for name, values := range request.Header {
		headers[strings.ToLower(name)] = strings.Join(values, ",")
	}
	return headers, nil
}
