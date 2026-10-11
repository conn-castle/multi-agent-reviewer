// Command review-status is one Lambda image serving four functions selected
// by MAR_HANDLER_MODE: "reconcile-launch" (provider launch reconciliation),
// "admission", "extraction" (branch bookkeeping), and the GitHub Check reporter.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-lambda-go/lambda/messages"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	awslambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubapp"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/launchreconcile"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/recovery"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
)

const (
	// reportAttempts is the in-process retry budget of one reporter invocation.
	reportAttempts = 3
	// maxStatusRead bounds one reporting artifact read.
	maxStatusRead = 1 << 20
	// reportReserve ends the reporter's work this long before the Lambda
	// deadline, so a slow attempt still leaves time to log the final failure
	// and return the typed Lambda error instead of the sandbox timing out.
	reportReserve = 5 * time.Second
)

// objectClient is the S3 surface of reporting reads: exact-key listing proves
// absence, GetObject reads the body.
type objectClient interface {
	artifacts.Client
	ListObjectsV2(context.Context, *s3.ListObjectsV2Input, ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
}

type parameterClient interface {
	GetParameter(context.Context, *ssm.GetParameterInput, ...func(*ssm.Options)) (*ssm.GetParameterOutput, error)
}

// awsClients are the SDK clients a handler mode may use.
type awsClients struct {
	ECS    recovery.Tasks
	Lambda interface {
		Invoke(context.Context, *awslambda.InvokeInput, ...func(*awslambda.Options)) (*awslambda.InvokeOutput, error)
	}
	S3       objectClient
	ECR      launchreconcile.ECRAPI
	DynamoDB reviewprogress.API
	SFN      reviewstatus.Executions
	SSM      parameterClient
}

// startupError names why a handler could not be configured. Reason is a
// stable slug; Cause is kept only for its type.
type startupError struct {
	Reason string
	Cause  error
}

func (e *startupError) Error() string { return "review-status startup failed: " + e.Reason }
func (e *startupError) Unwrap() error { return e.Cause }

func main() {
	slog.SetDefault(logctx.NewJSONLogger(os.Stdout))
	// aws-lambda-go reports handler failures through the standard log bridge.
	slog.SetLogLoggerLevel(slog.LevelError)
	mode := os.Getenv("MAR_HANDLER_MODE")
	cfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		logStartupFailure(mode, &startupError{Reason: "aws_config_load_failed", Cause: err})
		os.Exit(1)
	}
	handler, err := newHandler(mode, os.Getenv, awsClients{
		S3: s3.NewFromConfig(cfg), ECR: ecr.NewFromConfig(cfg), DynamoDB: dynamodb.NewFromConfig(cfg),
		SFN: sfn.NewFromConfig(cfg), SSM: ssm.NewFromConfig(cfg), ECS: ecs.NewFromConfig(cfg), Lambda: awslambda.NewFromConfig(cfg),
	})
	if err != nil {
		logStartupFailure(mode, err)
		os.Exit(1)
	}
	lambda.Start(handler)
}

// logStartupFailure records the classified reason and the cause's type, never
// its SDK text.
func logStartupFailure(mode string, err error) {
	reason := "startup_failed"
	var startup *startupError
	if errors.As(err, &startup) {
		reason = startup.Reason
		if startup.Cause != nil {
			err = startup.Cause
		}
	}
	slog.Error("review_status_startup_failed", "reason", reason, "handler_mode", mode, "error_type", fmt.Sprintf("%T", err))
}

// newHandler returns the lambda.Start handler for mode. Only the admission and
// reporter modes need the GitHub App identity.
func newHandler(mode string, env func(string) string, c awsClients) (any, error) {
	if mode == "reconcile-launch" {
		reconciler := launchreconcile.Reconciler{Store: &artifacts.S3{Client: c.S3}, ECR: c.ECR, Identity: env("MAR_RECONCILER_IDENTITY")}
		return func(ctx context.Context, raw json.RawMessage) (launchreconcile.Result, error) {
			result, err := reconciler.HandleRaw(ctx, raw)
			if err == nil {
				return result, nil
			}
			var transient *launchreconcile.ReconciliationTransient
			if errors.As(err, &transient) {
				return result, messages.InvokeResponse_Error{Type: "ReconciliationTransient", Message: transient.Error()}
			}
			code, detail := launchreconcile.FailureCode(err)
			return result, messages.InvokeResponse_Error{Type: "ReconciliationFailed." + code, Message: detail}
		}, nil
	}
	if mode == "extraction" {
		reporter := reviewstatus.Reporter{
			Evidence: &artifacts.S3{Client: c.S3}, SFN: c.SFN,
			ExecutionPrefix: env("MAR_EXECUTION_PREFIX"), Bucket: env("MAR_BUCKET"),
		}
		retrying := retryingReporter{report: reporter.ReportResult, backoff: reportBackoff}
		return func(ctx context.Context, event reviewstatus.Event) (reviewstatus.Result, error) {
			// This function has no GitHub credentials or Check permissions. Refuse
			// mixed events before reading any execution or artifact state.
			if (event.Extraction == nil) == (event.Normalization == nil) || event.CheckAction != nil || event.ProviderBranch != nil || event.Join != nil || event.Failed || event.WorkflowFailure != nil || event.FixtureJoin || event.Detail.ExecutionARN != "" {
				slog.ErrorContext(withInvocation(ctx), "review_extraction_request_rejected", "handler_mode", "extraction", "classification", string(reviewer.InvalidRequest), "reason", "mixed_or_missing_extraction")
				return reviewstatus.Result{}, messages.InvokeResponse_Error{Type: "ReportFailed.invalid_request", Message: "extraction handler accepts only an extraction report or normalization retry probe"}
			}
			return retrying.handle(ctx, event)
		}, nil
	}
	appID, err := strconv.ParseInt(env("MAR_GITHUB_APP_ID"), 10, 64)
	if err != nil || appID <= 0 {
		return nil, &startupError{Reason: "github_app_id_invalid", Cause: err}
	}
	installation, err := strconv.ParseInt(env("MAR_GITHUB_INSTALLATION_ID"), 10, 64)
	if err != nil || installation <= 0 {
		return nil, &startupError{Reason: "github_installation_id_invalid", Cause: err}
	}
	// privateKey keeps the SSM diagnosis (code, request ID, status) of a
	// failed read, so a denial is told apart from throttling or a missing value.
	privateKeyParameter := env("MAR_GITHUB_PRIVATE_KEY_PARAMETER")
	privateKey := func(ctx context.Context, message string) (string, error) {
		key, err := c.SSM.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(privateKeyParameter), WithDecryption: aws.Bool(true)})
		if err != nil {
			return "", failure.Wrap(message, artifacts.ServiceFailure(ctx, "SSM", "GetParameter", privateKeyParameter, err))
		}
		if key == nil || key.Parameter == nil || key.Parameter.Value == nil {
			return "", failure.New(message + "; the parameter has no value")
		}
		return *key.Parameter.Value, nil
	}
	bucket := env("MAR_BUCKET")
	progress := reviewprogress.DynamoStore{API: c.DynamoDB, Table: env("MAR_REVIEW_PROGRESS_TABLE")}
	if mode == "admission" {
		host := cloudstage.Host{
			Store:    &artifacts.S3{Client: c.S3},
			Progress: progress,
			Mint: func(ctx context.Context, owner, name string, publication bool) (string, error) {
				key, err := privateKey(ctx, "admission GitHub App private key could not be read; check SSM permissions")
				if err != nil {
					return "", err
				}
				client := githubapp.Client{Config: githubapp.Config{Owner: owner, AppID: appID, InstallationID: installation}}
				return client.Mint(ctx, name, key)
			},
		}
		return func(ctx context.Context, raw json.RawMessage) (cloudstage.AdmissionResult, error) {
			result, err := cloudstage.Admit(withInvocation(ctx), raw, host)
			if err == nil {
				return result, nil
			}
			var admission *cloudstage.AdmissionFailure
			if errors.As(err, &admission) {
				return result, messages.InvokeResponse_Error{Type: "AdmissionFailed." + admission.Reason, Message: admission.Error()}
			}
			return result, messages.InvokeResponse_Error{Type: "AdmissionFailed.unclassified", Message: reviewer.FailureMessage(err)}
		}, nil
	}
	reporter := reviewstatus.Reporter{
		Progress: progress,
		Evidence: &artifacts.S3{Client: c.S3},
		SFN:      c.SFN, ExecutionPrefix: env("MAR_EXECUTION_PREFIX"), Bucket: bucket,
		Read: statusReader(c.S3, bucket),
		GitHub: func(ctx context.Context, repository string) (reviewstatus.GitHub, error) {
			owner, name, err := prepare.ParseRepository(repository)
			if err != nil {
				return reviewstatus.GitHub{}, err
			}
			key, err := privateKey(ctx, "reporting GitHub App private key could not be read; check SSM permissions")
			if err != nil {
				return reviewstatus.GitHub{}, err
			}
			client := githubapp.Client{Config: githubapp.Config{Owner: owner, AppID: appID, InstallationID: installation}}
			token, err := client.MintReporting(ctx, name, key)
			return reviewstatus.GitHub{Token: token, AppID: appID}, err
		},
	}
	report := reporter.ReportResult
	if env("MAR_RESUME_AUTHORIZER") != "" {
		executions, ok := c.SFN.(recovery.Executions)
		if !ok {
			return nil, &startupError{Reason: "recovery_executions_unavailable"}
		}
		controller := recovery.Controller{Store: reporter.Evidence, Progress: progress, SFN: executions, Tasks: c.ECS, Cluster: env("MAR_CLUSTER_ARN"), Machine: env("MAR_STATE_MACHINE_ARN"), Bucket: bucket, AppID: appID, InstallationID: installation, GitHub: reporter.GitHub,
			Authorize: func(ctx context.Context, id int64) (bool, error) {
				raw, _ := json.Marshal(management.PaidAuthorization{SenderID: id})
				out, err := c.Lambda.Invoke(ctx, &awslambda.InvokeInput{FunctionName: aws.String(env("MAR_RESUME_AUTHORIZER")), Payload: raw})
				if err != nil {
					return false, artifacts.ServiceFailure(ctx, "Lambda", "Invoke", env("MAR_RESUME_AUTHORIZER"), err)
				}
				if out == nil || out.FunctionError != nil {
					return false, failure.New("resume administrator authorization failed")
				}
				var result management.PaidAuthorizationResult
				if json.Unmarshal(out.Payload, &result) != nil {
					return false, failure.New("resume authorization result is invalid")
				}
				return result.Allowed, nil
			}, Deployment: func(ctx context.Context) (deployment.Snapshot, error) {
				out, err := c.SSM.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(deployment.Parameter)})
				if err != nil {
					return deployment.Snapshot{}, artifacts.ServiceFailure(ctx, "SSM", "GetParameter", deployment.Parameter, err)
				}
				if out == nil || out.Parameter == nil {
					return deployment.Snapshot{}, failure.New("deployment snapshot unavailable")
				}
				return deployment.Decode([]byte(aws.ToString(out.Parameter.Value)))
			}}
		reporter.Published = controller.Published
		reporter.Recovery = progress.Recovery
		reporter.RecordRecoveryCheck = progress.RecordRecoveryCheck
		reporter.OfferResume = controller.Offer
		reporter.ManagementURL = env("MAR_MANAGEMENT_URL")
		report = func(ctx context.Context, event reviewstatus.Event) (reviewstatus.Result, error) {
			if event.CheckAction != nil {
				arn, err := controller.Handle(ctx, *event.CheckAction)
				if err != nil {
					return reviewstatus.Result{}, err
				}
				if arn == "" {
					return reviewstatus.Result{Status: "ignored"}, nil
				}
				event = reviewstatus.Event{ExecutionARN: arn}
			}
			return reporter.ReportResult(ctx, event)
		}
	}
	retrying := retryingReporter{report: report, backoff: reportBackoff}
	return retrying.handle, nil
}

// reportBackoff is the production delay before retry attempt+1: linear, so
// the reportAttempts-1 retries wait 1 s then 2 s.
func reportBackoff(attempt int) time.Duration { return time.Duration(attempt) * time.Second }

// withInvocation attaches the Lambda request ID so records logged by shared
// code (service_failure) join this invocation.
func withInvocation(ctx context.Context) context.Context {
	if invocation, ok := lambdacontext.FromContext(ctx); ok {
		return logctx.With(ctx, "lambda_request_id", invocation.AwsRequestID)
	}
	return ctx
}

// statusReader reads one reporting artifact of at most maxStatusRead bytes. It
// returns nil only when an exact-key listing proves the object absent: under
// the prefix-conditioned ListBucket grant S3 answers GetObject for an absent
// key with 403, and a denied listing is a failure, never absence.
func statusReader(objects objectClient, bucket string) func(context.Context, string) ([]byte, error) {
	store := &artifacts.S3{Client: objects}
	return func(ctx context.Context, key string) ([]byte, error) {
		found, err := store.ExactObjectExists(ctx, bucket, key)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, nil
		}
		out, err := objects.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		if err != nil {
			return nil, artifacts.ServiceFailure(ctx, "S3", "GetObject", key, err)
		}
		defer out.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(out.Body, maxStatusRead+1))
		if err != nil {
			return nil, artifacts.ServiceFailure(ctx, "S3", "ReadObject", key, err)
		}
		if len(raw) > maxStatusRead {
			return nil, failure.New(fmt.Sprintf("reporting artifact %s exceeds the status read limit", key))
		}
		return raw, nil
	}
}

// retryingReporter retries one reporting invocation in-process with linear
// backoff, only for a transient failure and only while the work deadline
// leaves room for another attempt. Each failed attempt is logged; the final
// one at ERROR, unless the workflow will rerun the report (see
// workflowRetries).
type retryingReporter struct {
	report  func(context.Context, reviewstatus.Event) (reviewstatus.Result, error)
	backoff func(attempt int) time.Duration
}

// handle returns a final failure as a Lambda error whose type is the stable
// ReportFailed.<classification> name (the Step Functions error name) and
// whose message is only the MAR-authored failure text, never SDK text.
func (r retryingReporter) handle(ctx context.Context, event reviewstatus.Event) (reviewstatus.Result, error) {
	ctx = withInvocation(ctx)
	if arn := reportedExecution(event); arn != "" {
		ctx = logctx.With(ctx, "execution_arn", arn)
	}
	work, cancel := workContext(ctx)
	defer cancel()
	var err error
	var result reviewstatus.Result
	for attempt := 1; ; attempt++ {
		attemptCtx := work
		if attempt < reportAttempts || workflowRetries(event, nil) {
			// A transient failure of this attempt is retried in process, and
			// a failure the workflow reruns is retried by Step Functions, so
			// the report's storage failures are expected; otherwise the final
			// attempt keeps them at their own level. An attempt that ends
			// deterministically, or too close to the deadline without a
			// workflow rerun, is not retried, and its final
			// review_status_update_failed record is ERROR.
			inProcess := attempt < reportAttempts
			attemptCtx = reviewstatus.WithRetriedAttempt(work, func(err error) bool {
				return inProcess && transientReport(err) || workflowRetries(event, err)
			})
		}
		started := time.Now()
		result, err = r.report(attemptCtx, event)
		if err == nil {
			return result, nil
		}
		wait := r.backoff(attempt)
		skipped := retrySkipped(work, attempt, err, time.Since(started)+wait)
		logUpdateFailure(ctx, event, result, attempt, skipped == "", "report_failed", skipped, err)
		if skipped != "" {
			return result, lambdaError(err)
		}
		timer := time.NewTimer(wait)
		select {
		case <-work.Done():
			timer.Stop()
			err = &reviewer.Error{Classification: reviewer.TimedOut, Phase: "report", Message: "GitHub reporting deadline exceeded during retry backoff", Cause: errors.Join(work.Err(), err)}
			logUpdateFailure(ctx, event, result, attempt, false, "deadline_exceeded", "", err)
			return result, lambdaError(err)
		case <-timer.C:
		}
	}
}

// workContext bounds the reporter's work to reportReserve before the Lambda
// deadline. Without a deadline (direct callers) it only adds cancellation.
func workContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok {
		return context.WithDeadline(ctx, deadline.Add(-reportReserve))
	}
	return context.WithCancel(ctx)
}

// retrySkipped is why a failed attempt is not retried, or "" to retry it:
// attempts_exhausted after the last attempt, not_transient for a failure a
// retry cannot fix, and deadline_reserve when the work context has ended or
// its deadline leaves less than next (the failed attempt's duration plus its
// backoff).
func retrySkipped(work context.Context, attempt int, err error, next time.Duration) string {
	switch {
	case attempt >= reportAttempts:
		return "attempts_exhausted"
	case !transientReport(err):
		return "not_transient"
	case work.Err() != nil:
		return "deadline_reserve"
	}
	if deadline, ok := work.Deadline(); ok && time.Until(deadline) < next {
		return "deadline_reserve"
	}
	return ""
}

// transientReport reports whether a failed report can succeed on a retry,
// judged by its primary failure: an artifact transfer failure, an AWS
// service failure, or a GitHub request that failed in transport or with a
// 5xx. An invalid request or invalid evidence (including a run without a
// matching admission) and an unclassified failure end the same way again.
func transientReport(err error) bool {
	primary := reviewstatus.PrimaryFailure(err)
	var classified *reviewer.Error
	if errors.As(primary, &classified) {
		return classified.Classification == reviewer.ArtifactTransfer
	}
	if _, ok := artifacts.ServiceDetails(primary); ok {
		return true
	}
	var request *githubcli.RequestError
	if errors.As(primary, &request) {
		switch request.Transport {
		case "timeout", "dns", "connection_reset", "connection_refused":
			return true
		case "http":
			status := request.Diagnostic.Status
			return status == 500 || status == 502 || status == 503 || status == 504
		}
		return false
	}
	return errors.Is(primary, githubapp.ErrMintTransport)
}

// workflowRetries reports whether Step Functions will rerun the report after
// this invocation returns err: the request says retries remain
// (retries_remaining above 0) and err's Lambda error type is one the
// extraction-report state's Retry matches (ReportFailed.artifact_transfer_failed
// or ReportFailed.service; infrastructure/lib/stack.ts reportExtraction). A
// nil err asks only whether retries remain.
func workflowRetries(event reviewstatus.Event, err error) bool {
	if event.RetriesRemaining == nil || *event.RetriesRemaining <= 0 {
		return false
	}
	if err == nil {
		return true
	}
	classification, _ := reportClassification(err)
	return classification == string(reviewer.ArtifactTransfer) || classification == reviewstatus.ServiceFailureClass
}

// reportedExecution is the event's execution ARN when it has the shape of
// one; the reporter itself verifies it belongs to the configured workflow.
func reportedExecution(event reviewstatus.Event) string {
	arn := event.ExecutionARN
	if arn == "" {
		arn = event.Detail.ExecutionARN
	}
	if !strings.HasPrefix(arn, "arn:") || len(arn) > 2048 || strings.ContainsFunc(arn, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return ""
	}
	return arn
}

// reportClassification is the stable class of a report's primary failure:
// the reviewer.Error classification, "service" for an unclassified AWS
// service failure, "github" for a GitHub request or token failure, or
// "unclassified".
func reportClassification(err error) (classification, phase string) {
	primary := reviewstatus.PrimaryFailure(err)
	var classified *reviewer.Error
	if errors.As(primary, &classified) {
		return string(classified.Classification), classified.Phase
	}
	if _, ok := artifacts.ServiceDetails(primary); ok {
		return reviewstatus.ServiceFailureClass, ""
	}
	var request *githubcli.RequestError
	if errors.As(primary, &request) || errors.Is(primary, githubapp.ErrMintFailed) {
		return "github", ""
	}
	return "unclassified", ""
}

// lambdaError converts a final reporting failure to the Lambda error
// aws-lambda-go returns as is. Its Type satisfies the reporter's safe
// Step Functions error-name check ([A-Za-z0-9._-], at most 128 characters);
// its type and message both name the report's primary failure.
func lambdaError(err error) error {
	if err == nil {
		return nil
	}
	classification, _ := reportClassification(err)
	return messages.InvokeResponse_Error{Type: "ReportFailed." + classification, Message: reviewer.FailureMessage(reviewstatus.PrimaryFailure(err))}
}

// maxSecondaryFailures bounds the other failures one record lists.
const maxSecondaryFailures = 8

// logUpdateFailure records one failed attempt. classification, failure and
// service describe the primary failure; secondary_failures lists the
// MAR-authored messages of the other failures the same attempt had.
// retrySkipped names why a failed attempt is not retried in process. The
// record is WARN while the attempt is retried in process or the workflow will
// rerun the report (workflow_will_retry), and ERROR otherwise.
func logUpdateFailure(ctx context.Context, event reviewstatus.Event, result reviewstatus.Result, attempt int, retry bool, reason, retrySkipped string, err error) {
	classification, phase := reportClassification(err)
	primary := reviewstatus.PrimaryFailure(err)
	rerun := !retry && workflowRetries(event, err)
	attrs := []any{"run_id", result.RunID, "execution_arn", event.ExecutionARN, "event_execution_arn", event.Detail.ExecutionARN,
		"attempt", attempt, "max_attempts", reportAttempts, "will_retry", retry, "workflow_will_retry", rerun, "reason", reason,
		"classification", classification, "phase", phase, "failure", reviewer.FailureMessage(primary), "error_type", fmt.Sprintf("%T", primary)}
	if event.RetriesRemaining != nil {
		attrs = append(attrs, "retries_remaining", *event.RetriesRemaining)
	}
	if retrySkipped != "" {
		attrs = append(attrs, "retry_skipped", retrySkipped)
	}
	if others := reviewstatus.Failures(err)[1:]; len(others) > 0 {
		secondary := make([]string, 0, min(len(others), maxSecondaryFailures))
		for _, other := range others[:min(len(others), maxSecondaryFailures)] {
			secondary = append(secondary, reviewer.FailureMessage(other))
		}
		attrs = append(attrs, "secondary_failures", secondary)
	}
	if invocation, ok := lambdacontext.FromContext(ctx); ok {
		attrs = append(attrs, "lambda_request_id", invocation.AwsRequestID)
	}
	if service, ok := artifacts.ServiceDetails(primary); ok {
		attrs = append(attrs, slog.Any("service", service))
	}
	var githubFailure *githubcli.RequestError
	if errors.As(primary, &githubFailure) {
		attrs = append(attrs, "github_operation", githubFailure.Operation, "github_endpoint", githubFailure.Endpoint,
			"github_status", githubFailure.Diagnostic.Status, "github_reason", githubFailure.Diagnostic.Reason,
			"github_code", githubFailure.Diagnostic.Code, "github_request_id", githubFailure.RequestID,
			"github_transport", githubFailure.Transport)
	}
	level := slog.LevelError
	if retry || rerun {
		level = slog.LevelWarn
	}
	slog.Log(ctx, level, "review_status_update_failed", attrs...)
}
