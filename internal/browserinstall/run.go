package browserinstall

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubonboarding"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
)

type Options struct {
	Installation, Account, Region, ReleaseID, Token, SetupToken, BundleSHA, WorkerSHA, Phase string
	AdminID                                                                                  int64
	Callback                                                                                 Callback
}
type Callback struct{ RequestID string }
type Cache struct{ Bucket, Release, WorkerKey, ManifestKey, WorkerSHA string }

func Run(ctx context.Context, opts Options) (result error) {
	owned := false
	if opts.Account == "" || opts.Region == "" || opts.AdminID <= 0 || len(opts.ReleaseID) != 64 {
		return fmt.Errorf("AWS-approved installation parameters are invalid")
	}
	if opts.Phase != "bootstrap" && opts.Phase != "github" && opts.Phase != "complete" {
		return fmt.Errorf("installation phase is invalid")
	}
	cfg, err := install.AWSConfig(ctx, install.Options{Account: opts.Account, Region: opts.Region})
	if err != nil {
		return err
	}
	p := ssm.NewFromConfig(cfg)
	cfn := cloudformation.NewFromConfig(cfg)
	storage := s3.NewFromConfig(cfg)
	progress := func(phase, message string) error {
		slog.InfoContext(ctx, "browser_install_progress", "phase", phase, "release_id", opts.ReleaseID)
		return githubonboarding.WriteSetup(ctx, p, "progress", githubonboarding.BrowserProgress{Phase: phase, Message: message, Release: opts.ReleaseID, Updated: time.Now().UTC()}, true)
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
				if readErr == nil && current.Phase != "downloading" && current.Phase != "installing" && current.Phase != "failed" {
					// Renewal failures must not erase later setup or deployment
					// progress, including when the original approval was not used.
					slog.ErrorContext(reportCtx, "browser_install_renewal_failed", "reason", "later_progress_preserved", "saved_phase", current.Phase, "message", "Setup-link renewal failed; existing installation progress was preserved. Inspect the workflow/build logs and retry renewal using the original approval.")
					return
				}
			}
			message := "Installation stopped. Inspect the workflow and build logs in AWS. Resume GitHub setup or Complete installation from the dashboard; if the setup stack is ROLLBACK_COMPLETE, delete only that rolled-back setup stack (MultiAgentReviewerSetup, or MarBrowserSetup for an older release), then open your saved installation in MAR and choose Retry installation. Keep a successful setup stack and the separate application and storage stacks. Completed configuration is retained."
			var installationError *install.Error
			if errors.As(result, &installationError) && installationError.Reason == "lambda_quota_insufficient" {
				message = "AWS Lambda concurrency is insufficient. Ensure at least 10 available unreserved concurrency slots in this region, then resume the affected step from the dashboard, or, if the setup stack is ROLLBACK_COMPLETE, delete only that rolled-back setup stack (MultiAgentReviewerSetup, or MarBrowserSetup for an older release), then open your saved installation in MAR and choose Retry installation. Keep a successful setup stack and the separate application and storage stacks. Completed configuration is retained."
			}
			e := githubonboarding.WriteSetup(reportCtx, p, "progress", githubonboarding.BrowserProgress{Phase: "failed", Message: message, Release: opts.ReleaseID, Updated: time.Now().UTC()}, true)
			if e != nil {
				slog.ErrorContext(reportCtx, "browser_install_status_failed", "reason", "status_write_failed")
			}
		}
	}()
	identity := githubonboarding.BrowserIdentity{Release: opts.ReleaseID}
	var saved githubonboarding.BrowserIdentity
	if err = githubonboarding.ReadSetup(ctx, p, "identity", &saved); errors.Is(err, management.ErrMissing) {
		if opts.Phase != "bootstrap" {
			return fmt.Errorf("installation identity is missing")
		}
		// Never adopt an existing full installation as a new browser installation.
		existing, lookupErr := cfn.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: aws.String("MultiAgentReviewer")})
		if lookupErr == nil && existing != nil && len(existing.Stacks) > 0 {
			return fmt.Errorf("an application already exists; use its existing dashboard and update process")
		}
		if lookupErr != nil && !missingStack(lookupErr) {
			return fmt.Errorf("existing application could not be inspected (%T)", lookupErr)
		}
		identity.Admin, err = installationAdministrator(ctx, opts.AdminID)
		if err != nil {
			return err
		}
		if err = githubonboarding.WriteSetup(ctx, p, "identity", identity, false); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if saved.Admin.ID != opts.AdminID || saved.Release != identity.Release {
		return fmt.Errorf("installation belongs to another administrator or release; refusing to replace it")
	} else if saved.Admin.Type != "User" || !management.ValidUsername(saved.Admin.Login) {
		return fmt.Errorf("saved GitHub administrator identity is invalid")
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
			return fmt.Errorf("installation workflow execution is invalid")
		}
		name, _, ok := strings.Cut(parts[1], ":")
		if !ok || (name != "MultiAgentReviewerInstaller" && name != "MarBrowserInstaller") {
			return fmt.Errorf("installation workflow execution is invalid")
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
	var bundle install.Bundle
	var directory string
	if opts.Phase == "bootstrap" {
		if len(opts.SetupToken) != 43 || len(opts.Token) != 43 || len(opts.BundleSHA) != 64 {
			return fmt.Errorf("limited installation authorization is invalid")
		}
		var cache Cache
		cacheErr := githubonboarding.ReadSetup(ctx, p, "cache", &cache)
		if cacheErr == nil {
			if cache.Release != opts.ReleaseID || cache.WorkerSHA != opts.WorkerSHA {
				return fmt.Errorf("cached installation does not match AWS approval")
			}
			application, err := cfn.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: aws.String("MultiAgentReviewer")})
			if err != nil {
				return fmt.Errorf("existing application could not be inspected (%T)", err)
			}
			if output(application, "ManagementUrl") == "" || output(application, "WebhookUrl") == "" {
				return fmt.Errorf("existing endpoint outputs are missing")
			}
			attempt := githubonboarding.BrowserAttempt{Digest: githubonboarding.SetupDigest(opts.SetupToken), Expires: time.Now().Add(24 * time.Hour).Unix()}
			if err = githubonboarding.WriteSetup(ctx, p, "attempt", attempt, true); err != nil {
				return err
			}
			var previous githubonboarding.BrowserProgress
			progressErr := githubonboarding.ReadSetup(ctx, p, "progress", &previous)
			if progressErr != nil && !errors.Is(progressErr, management.ErrMissing) {
				return progressErr
			}
			// Renewal must repair an interrupted bootstrap's status without
			// rolling later GitHub/deployment work back to its initial step.
			if errors.Is(progressErr, management.ErrMissing) || previous.Phase == "failed" || previous.Phase == "downloading" || previous.Phase == "installing" {
				var connected string
				connectedErr := githubonboarding.ReadSetup(ctx, p, "github-connected", &connected)
				if connectedErr != nil && !errors.Is(connectedErr, management.ErrMissing) {
					return connectedErr
				}
				if connectedErr == nil {
					if connected != opts.ReleaseID {
						return fmt.Errorf("GitHub setup does not match the approved release")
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
		} else if !errors.Is(cacheErr, management.ErrMissing) {
			return cacheErr
		}
		if err = progress("downloading", "Verifying and caching your private release in AWS."); err != nil {
			return err
		}
		directory, err = os.MkdirTemp("", "mar-browser-")
		if err != nil {
			return err
		}
		defer func() {
			if cleanupErr := os.RemoveAll(directory); cleanupErr != nil {
				result = errors.Join(result, fmt.Errorf("private release temporary storage could not be removed: %w", cleanupErr))
			}
		}()
		archive := filepath.Join(directory, "bundle.tar")
		if err = downloadBundle(ctx, opts.Token, opts.BundleSHA, archive); err != nil {
			return err
		}
		content := filepath.Join(directory, "content")
		if err = os.Mkdir(content, 0700); err != nil {
			return err
		}
		if err = extractBundle(archive, content); err != nil {
			return err
		}
		if err = os.Remove(archive); err != nil {
			return fmt.Errorf("private release archive could not be removed: %w", err)
		}
		raw, err := os.ReadFile(filepath.Join(content, "release.json"))
		if err != nil {
			return err
		}
		bundle, err = install.DecodeBundle(raw)
		if err != nil {
			return err
		}
		if bundle.ID() != opts.ReleaseID {
			return fmt.Errorf("release identity does not match AWS approval")
		}
		// Only an AWS-authorized bootstrap build can renew this limited
		// attempt. The frozen administrator and App credentials never change.
		attempt := githubonboarding.BrowserAttempt{Digest: githubonboarding.SetupDigest(opts.SetupToken), Expires: time.Now().Add(24 * time.Hour).Unix()}

		if err = githubonboarding.WriteSetup(ctx, p, "attempt", attempt, true); err != nil {
			return err
		}
		if err = progress("installing", "Installing the permanent dashboard and webhook endpoints in your AWS account."); err != nil {
			return err
		}
		installOpts := install.Options{Account: opts.Account, Region: opts.Region, ImageDirectory: filepath.Join(content, "images")}
		if err = install.BrowserPhase(ctx, bundle, installOpts, true, io.Discard); err != nil {
			return err
		}
		assets, err := cfn.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: aws.String("MarAssets")})
		if err != nil || len(assets.Stacks) != 1 {
			return fmt.Errorf("installed private asset storage could not be located")
		}
		bucket := output(assets, "Bucket")
		prefix := "browser-releases/" + bundle.ID() + "/"
		cache = Cache{Bucket: bucket, Release: bundle.ID(), WorkerKey: prefix + "worker", ManifestKey: prefix + "release.json", WorkerSHA: opts.WorkerSHA}
		worker, err := os.Executable()
		if err != nil {
			return err
		}
		file, err := os.Open(worker)
		if err != nil {
			return err
		}
		_, err = storage.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), ExpectedBucketOwner: aws.String(opts.Account), Key: aws.String(cache.WorkerKey), Body: file})
		file.Close()
		if err != nil {
			return fmt.Errorf("installation worker cache could not be saved (%T)", err)
		}
		_, err = storage.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), ExpectedBucketOwner: aws.String(opts.Account), Key: aws.String(cache.ManifestKey), Body: bytes.NewReader(raw)})
		if err != nil {
			return fmt.Errorf("verified release manifest could not be saved (%T)", err)
		}
		if err = githubonboarding.WriteSetup(ctx, p, "cache", cache, true); err != nil {
			return err
		}
		if err = progress("connect_github", "AWS endpoints are ready. Choose your GitHub App owner and connect GitHub."); err != nil {
			return err
		}
		application, err := cfn.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: aws.String("MultiAgentReviewer")})
		if err != nil {
			return err
		}
		return saveBootstrapResult(ctx, p, opts.Callback.RequestID, output(application, "ManagementUrl"), opts.SetupToken)
	}
	var cache Cache
	if err = githubonboarding.ReadSetup(ctx, p, "cache", &cache); err != nil {
		return err
	}
	if cache.Release != opts.ReleaseID {
		return fmt.Errorf("cached release does not match installation")
	}
	object, err := storage.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(cache.Bucket), Key: aws.String(cache.ManifestKey), ExpectedBucketOwner: aws.String(opts.Account)})
	if err != nil {
		return fmt.Errorf("cached release manifest could not be read (%T)", err)
	}
	raw, err := io.ReadAll(io.LimitReader(object.Body, 2<<20))
	object.Body.Close()
	if err != nil {
		return err
	}
	bundle, err = install.DecodeBundle(raw)
	if err != nil || bundle.ID() != opts.ReleaseID {
		return fmt.Errorf("cached release manifest failed verification")
	}
	if opts.Phase == "github" {
		if err = progress("connecting_github", "Create your GitHub App and select its repositories. Credentials are delivered directly to this AWS installation."); err != nil {
			return err
		}
		var owner githubonboarding.Owner
		if err = githubonboarding.ReadSetup(ctx, p, "selection", &owner); err != nil {
			return err
		}
		if owner.ID <= 0 {
			return fmt.Errorf("selected GitHub owner identity is invalid")
		}
		// All bounded HTTP operations remain separate from this durable coordinator.
		phaseCtx, cancel := context.WithTimeout(ctx, 20*time.Minute)
		defer cancel()
		err = githubonboarding.Connect(phaseCtx, githubonboarding.ConnectOptions{Owner: owner.Login, OwnerType: owner.Type, OwnerID: owner.ID, Admin: identity.Admin.Login, AdminID: identity.Admin.ID, BundleID: bundle.ID() + "-bootstrap", Out: io.Discard, OnRequest: func(req githubonboarding.Request) error {
			return githubonboarding.WriteSetup(ctx, p, "onboarding", req.State, true)
		}}, githubonboarding.ConnectClients{SSM: p, CFN: cfn, ManagementGitHub: management.NewGitHub()})
		if err != nil {
			return err
		}
		if err = githubonboarding.WriteSetup(ctx, p, "github-connected", bundle.ID(), true); err != nil {
			return err
		}
		return progress("confirm_installation", "GitHub is connected. Sign in with your approved GitHub account to complete installation.")
	}
	var connected string
	if err = githubonboarding.ReadSetup(ctx, p, "github-connected", &connected); err != nil || connected != bundle.ID() {
		return fmt.Errorf("GitHub App installation has not completed")
	}
	var confirmation string
	if err = githubonboarding.ReadSetup(ctx, p, "complete", &confirmation); err != nil || confirmation != bundle.ID() {
		return fmt.Errorf("the approved GitHub administrator has not confirmed deployment")
	}
	config, err := management.LoadConfig(ctx, p)
	if err != nil || config.Owner.ID != identity.Admin.ID {
		return fmt.Errorf("GitHub sign-in is not bound to the AWS-approved administrator")
	}
	if err = progress("completing", "Completing review infrastructure behind your permanent endpoints. GitHub and provider settings are preserved."); err != nil {
		return err
	}
	if err = install.BrowserPhase(ctx, bundle, install.Options{Account: opts.Account, Region: opts.Region}, false, io.Discard); err != nil {
		return err
	}
	return progress("complete", "AWS installation complete. Sign in to connect reviewers, configure both stage agents and connect your MAR account.")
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

// The workflow is the only CloudFormation response sender. Persist the verified
// outcome first so a lost response can only replay the same logical result.
func saveBootstrapResult(ctx context.Context, p management.Parameters, requestID, managementURL, token string) error {
	if requestID == "" || strings.ContainsAny(requestID, "/\\") || managementURL == "" {
		return fmt.Errorf("bootstrap confirmation identity is invalid")
	}
	return githubonboarding.WriteSetup(ctx, p, "bootstrap-result/"+requestID, map[string]string{"RequestId": requestID, "SetupURL": strings.TrimRight(managementURL, "/") + "/setup?token=" + token}, true)
}

// Initial verification is bounded independently of the overall AWS build.
// A required wait that exceeds the budget ends this attempt instead of
// retrying early, and the latest failure's earliest retry time is reported.
func installationAdministrator(ctx context.Context, id int64) (management.User, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var last error
	var wait time.Duration
	var retryAt time.Time
lookup:
	for attempt := 0; attempt < 3; attempt++ {
		user, err := management.NewGitHub().LookupID(ctx, id)
		if err == nil {
			return user, nil
		}
		var upstream *management.GitHubError
		if !errors.As(err, &upstream) || !upstream.Upstream {
			return management.User{}, fmt.Errorf("GitHub administrator could not be verified; return to MAR and confirm the GitHub account before retrying: %w", err)
		}
		// Only the latest failure's required wait applies; local backoff is not reported.
		last, wait, retryAt = err, upstream.RetryAfter, time.Now().Add(upstream.RetryAfter)
		if wait == management.RetryUnrepresentable {
			return management.User{}, fmt.Errorf("GitHub is temporarily unavailable and returned retry timing beyond the supported range, so no retry time can be given; retry installation later without changing the selected administrator: %w", err)
		}
		if attempt == 2 || ctx.Err() != nil {
			break
		}
		delay := max(time.Second<<attempt, wait)
		deadline, _ := ctx.Deadline()
		if time.Until(deadline) <= delay {
			break
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			break lookup
		}
	}
	if wait > 0 {
		// Round up so the reported whole second is never before the required time.
		earliest := retryAt.Truncate(time.Second)
		if earliest.Before(retryAt) {
			earliest = earliest.Add(time.Second)
		}
		return management.User{}, fmt.Errorf("GitHub is temporarily unavailable; allow about %s after the last lookup and retry installation no earlier than %s without changing the selected administrator: %w", wait.Round(time.Second), earliest.UTC().Format(time.RFC3339), last)
	}
	return management.User{}, fmt.Errorf("GitHub is temporarily unavailable; retry installation later without changing the selected administrator: %w", last)
}

func missingStack(err error) bool {
	var api smithy.APIError
	return errors.As(err, &api) && api.ErrorCode() == "ValidationError" && strings.Contains(api.ErrorMessage(), "does not exist")
}
