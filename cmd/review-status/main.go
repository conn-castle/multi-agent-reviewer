// Command review-status is one Lambda image serving trusted functions selected
// by MAR_HANDLER_MODE: "reconcile-launch" (provider launch reconciliation),
// "admission", "extraction" (Normalize branch bookkeeping), "ecs-completion",
// "ecs-stopped" and the GitHub Check reporter.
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

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-lambda-go/lambda/messages"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	awslambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/ecscompletion"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubapp"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/lambdacapacity"
	"github.com/conn-castle/multi-agent-reviewer/internal/launchreconcile"
	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/recovery"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/statusqueue"
)

const (
	// maxStatusRead bounds one reporting artifact read.
	maxStatusRead = 1 << 20
	// reportReserve ends the reporter's work this long before the original stage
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
	S3            objectClient
	ECR           launchreconcile.ECRAPI
	DynamoDB      reviewprogress.API
	LicenseDB     management.DynamoAPI
	SFN           reviewstatus.Executions
	SSM           parameterClient
	LicenseClient *licensing.Client
	// ManualReview builds the submission for requests from skipped
	// review-limit Checks; only the reporter that handles Check actions uses it.
	ManualReview func(table, replay string) func(context.Context, lifecycle.Intent) error
}

// manualReview returns a submitter that saves a waiting manual review request
// once per delivery and wakes replay, as the webhook does for pull request
// events. cfg is not maintenance-gated: a request saved as a pause begins
// waits for reviews to reopen.
func manualReview(cfg aws.Config) func(table, replay string) func(context.Context, lifecycle.Intent) error {
	return func(table, replay string) func(context.Context, lifecycle.Intent) error {
		life := lifecycle.Store{API: dynamodb.NewFromConfig(cfg), Table: table}
		kick := awslambda.NewFromConfig(cfg)
		return func(ctx context.Context, intent lifecycle.Intent) error {
			logctx.Phase(ctx, "accept_waiting_review")
			if err := life.AcceptOnce(ctx, intent); err != nil {
				return err
			}
			logctx.Phase(ctx, "wake_review_replay")
			if _, err := kick.Invoke(ctx, &awslambda.InvokeInput{FunctionName: aws.String(replay), InvocationType: "Event", Payload: []byte(`{}`)}); err != nil {
				slog.WarnContext(ctx, "waiting_request_kick_failed", logctx.CauseOf(err).Attr())
			}
			return nil
		}
	}
}

// readOnlyParameters exposes GetParameter only so ReviewAdmission can never
// mutate or delete licensing SSM SecureStrings.
type readOnlyParameters struct {
	ssm parameterClient
}

func (p readOnlyParameters) GetParameter(ctx context.Context, in *ssm.GetParameterInput, opts ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	return p.ssm.GetParameter(ctx, in, opts...)
}

func (p readOnlyParameters) PutParameter(context.Context, *ssm.PutParameterInput, ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	return nil, errors.New("admission licensing parameters are read-only")
}

func (p readOnlyParameters) DeleteParameter(context.Context, *ssm.DeleteParameterInput, ...func(*ssm.Options)) (*ssm.DeleteParameterOutput, error) {
	return nil, errors.New("admission licensing parameters are read-only")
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
	mode := os.Getenv("MAR_HANDLER_MODE")
	logctx.Start(os.Stdout, loggingComponent(mode))
	// aws-lambda-go reports handler failures through the standard log bridge.
	slog.SetLogLoggerLevel(slog.LevelError)
	cfg, err := awsbody.LoadConfig(context.Background())
	if err != nil {
		logStartupFailure(mode, &startupError{Reason: "aws_config_load_failed", Cause: err})
		os.Exit(1)
	}
	rawConfig := cfg
	cfg = maintenance.Configure(cfg, os.Getenv("MAR_LIFECYCLE_TABLE"))
	clients := awsClients{
		ECR: ecr.NewFromConfig(cfg), DynamoDB: dynamodb.NewFromConfig(cfg),
		SFN: sfn.NewFromConfig(cfg), SSM: ssm.NewFromConfig(cfg), ECS: ecs.NewFromConfig(cfg), Lambda: awslambda.NewFromConfig(cfg),
		ManualReview: manualReview(rawConfig),
	}
	if mode != "ecs-stopped" {
		clients.S3 = s3.NewFromConfig(cfg)
	}
	handler, err := newHandler(mode, os.Getenv, clients)
	if err != nil {
		logStartupFailure(mode, err)
		os.Exit(1)
	}
	lambda.Start(invocation(mode, handler, rawConfig, os.Getenv("MAR_LIFECYCLE_TABLE")))
}

func loggingComponent(mode string) string {
	switch mode {
	case "extraction", "reconcile-launch", "admission", "ecs-completion", "ecs-stopped":
		return mode
	case "":
		return "report"
	default:
		return "review-status"
	}
}

func invocation(mode string, handler any, cfg aws.Config, table string) lambda.Handler {
	if mode == "ecs-completion" || mode == "ecs-stopped" {
		return logctx.LambdaWithStart(maintenance.Wrap(handler, cfg, table))
	}
	return logctx.LambdaWithStart(maintenance.WrapWriter(handler, cfg, table))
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
	handler, err := configureHandler(mode, env, c)
	if err != nil {
		return nil, err
	}
	report, ok := handler.(reportHandler)
	if !ok {
		return handler, nil
	}
	callbacks, ok := c.SFN.(statusqueue.Callbacks)
	if !ok || env("MAR_STATUS_QUEUE_ARN") == "" {
		return nil, &startupError{Reason: "status_queue_configuration_invalid"}
	}
	worker := statusqueue.Worker{Store: &artifacts.S3{Client: c.S3}, Bucket: env("MAR_BUCKET"), QueueARN: env("MAR_STATUS_QUEUE_ARN"), Callbacks: callbacks, Resolve: report.resolve, Report: report.handle,
		Classify: func(err error) string {
			var typed messages.InvokeResponse_Error
			if errors.As(err, &typed) {
				return typed.Type
			}
			return "ReportFailed.unclassified"
		}}
	return func(ctx context.Context, raw json.RawMessage) error {
		var batch events.SQSEvent
		if env("MAR_STATUS_DLQ_ARN") != "" && json.Unmarshal(raw, &batch) == nil && len(batch.Records) == 1 && batch.Records[0].EventSource == "aws:sqs" && batch.Records[0].EventSourceARN == env("MAR_STATUS_DLQ_ARN") {
			batch.Records[0].EventSourceARN = env("MAR_STATUS_QUEUE_ARN")
			raw, _ = json.Marshal(batch)
		}
		return worker.Handle(ctx, raw)
	}, nil
}

// configureHandler constructs the existing operation independently of delivery.
// Only newHandler exposes it to Lambda, behind the SQS boundary for reporting.
func configureHandler(mode string, env func(string) string, c awsClients) (any, error) {
	if mode == "ecs-completion" || mode == "ecs-stopped" {
		var prefixes []string
		definitions, err := ecscompletion.DecodeDefinitions([]byte(env("MAR_COMPLETION_DEFINITIONS")))
		if err != nil {
			return nil, &startupError{Reason: "ecs_completion_definitions_invalid"}
		}
		if json.Unmarshal([]byte(env("MAR_COMPLETION_EXECUTIONS")), &prefixes) != nil || len(prefixes) == 0 {
			return nil, &startupError{Reason: "ecs_completion_executions_invalid"}
		}
		canaryPrefix := env("MAR_COMPLETION_CANARY_EXECUTION")
		if canaryPrefix != "" {
			found := false
			for _, prefix := range prefixes {
				found = found || prefix == canaryPrefix
			}
			if !found {
				return nil, &startupError{Reason: "ecs_completion_canary_execution_invalid"}
			}
		}
		b := ecscompletion.Broker{Cluster: env("MAR_CLUSTER_ARN"), Definitions: definitions, ExecutionPrefixes: prefixes, CanaryPrefix: canaryPrefix}
		if mode == "ecs-stopped" {
			b.StopOnlyTasks, err = ecscompletion.DecodeStopOnlyTasks([]byte(env("MAR_STOP_ONLY_TASKS")), b.Cluster)
			if err != nil {
				return nil, &startupError{Reason: "ecs_stop_only_tasks_invalid"}
			}
			// Each task family must have exactly one observation scope.
			for definition := range definitions {
				if _, both := b.StopOnlyTasks[definition[:strings.LastIndexByte(definition, ':')]]; both {
					return nil, &startupError{Reason: "ecs_stop_only_tasks_invalid"}
				}
			}
			return func(ctx context.Context, raw json.RawMessage) error {
				if err := b.ObserveStopped(ctx, raw); err != nil {
					return messages.InvokeResponse_Error{Type: "ECSStoppedFailed", Message: "trusted ECS STOPPED event rejected"}
				}
				return nil
			}, nil
		}
		states, ok := c.SFN.(ecscompletion.States)
		if !ok {
			return nil, &startupError{Reason: "ecs_callback_client_unavailable"}
		}
		b.States, b.Tasks = states, c.ECS
		b.Store, b.Bucket = &artifacts.S3{Client: c.S3}, env("MAR_BUCKET")
		return func(ctx context.Context, raw json.RawMessage) (ecscompletion.Result, error) {
			var req ecscompletion.Request
			if len(raw) > 4096 || json.Unmarshal(raw, &req) != nil {
				return ecscompletion.Result{}, messages.InvokeResponse_Error{Type: "ECSCompletionFailed", Message: "trusted ECS completion request invalid"}
			}
			result, err := b.Handle(ctx, req)
			if err != nil {
				return result, messages.InvokeResponse_Error{Type: "ECSCompletionFailed", Message: err.Error()}
			}
			return result, nil
		}, nil
	}
	if mode == "reconcile-launch" {
		reconciler := launchreconcile.Reconciler{Store: &artifacts.S3{Client: c.S3}, ECR: c.ECR, Identity: env("MAR_RECONCILER_IDENTITY")}
		return func(ctx context.Context, raw json.RawMessage) (launchreconcile.Result, error) {
			ctx, raw, cancel, err := rawStageContext(ctx, raw, 30*time.Second)
			if err != nil {
				return launchreconcile.Result{}, stageOperationError(err, "ReconciliationFailed")
			}
			defer cancel()
			result, err := reconciler.HandleRaw(ctx, raw)
			if invocationExecutionTimeout(ctx, err) {
				return result, messages.InvokeResponse_Error{Type: cloudstage.ExecutionDeadlineFailure, Message: "original review execution hour exhausted"}
			}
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
		bucket := env("MAR_BUCKET")
		store := &artifacts.S3{Client: c.S3}
		reporter, err := reviewstatus.NewReporter(reviewstatus.Reporter{
			Evidence: store, SFN: c.SFN,
			ExecutionPrefix: env("MAR_EXECUTION_PREFIX"), Bucket: bucket,
			ReadProviderManifest: providerManifestReader(store, bucket),
		})
		if err != nil {
			return nil, err
		}
		handler := reportHandler{report: reporter.ReportResult}
		return func(ctx context.Context, event reviewstatus.Event) (reviewstatus.Result, error) {
			// This function has no GitHub credentials or Check permissions. Refuse
			// mixed events before reading any execution or artifact state.
			modes := 0
			for _, active := range []bool{event.Normalization != nil, event.Consolidation != nil, event.Publish != nil} {
				if active {
					modes++
				}
			}
			if modes != 1 || event.CheckAction != nil || event.ProviderBranch != nil || event.Join != nil || event.Failed || event.WorkflowFailure != nil || event.FixtureJoin {
				slog.ErrorContext(ctx, "review_extraction_request_rejected", "handler_mode", "extraction", "classification", string(reviewer.InvalidRequest), "reason", "mixed_or_missing_extraction")
				return reviewstatus.Result{}, messages.InvokeResponse_Error{Type: "ReportFailed.invalid_request", Message: "Normalize handler accepts only a Normalize report or an aggregate retry probe"}
			}
			return handler.handle(ctx, event)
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
	progress := reviewprogress.DynamoStore{API: c.DynamoDB, Table: env("MAR_REVIEW_PROGRESS_TABLE"), LifecycleTable: env("MAR_LIFECYCLE_TABLE")}
	if mode == "admission" {
		var licConn *management.LicenseConnection
		var licStore management.DynamoStore
		licDB := c.LicenseDB
		if licDB == nil {
			licDB, _ = c.DynamoDB.(management.DynamoAPI)
		}
		if authTable := env("MAR_AUTH_TABLE"); authTable != "" && licDB != nil && c.SSM != nil {
			licStore = management.DynamoStore{API: licDB, Table: authTable}
			licClient := c.LicenseClient
			if licClient == nil {
				licClient = licensing.NewClient()
			}
			licConn = &management.LicenseConnection{
				Store:      licStore,
				CacheStore: licStore,
				Parameters: readOnlyParameters{ssm: c.SSM},
				Client:     licClient,
			}
		}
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
			EvaluateLicense: func(ctx context.Context, req cloudstage.LicenseCheckRequest) (cloudstage.LicenseCheckResult, error) {
				if licConn == nil {
					return cloudstage.LicenseCheckResult{}, failure.New("pre-agent licensing connection is not configured")
				}
				decision, err := licConn.EvaluateReview(ctx, management.ReviewAdmissionRequest{
					AuthorID:        req.AuthorID,
					AuthorType:      req.AuthorType,
					AuthorLogin:     req.AuthorLogin,
					AllowTrialStart: req.AllowTrialStart,
				})
				if err != nil {
					if blocked, ok := classifyLicenseEvaluationError(err); ok {
						return blocked, nil
					}
					return cloudstage.LicenseCheckResult{}, err
				}
				res := cloudstage.LicenseCheckResult{
					Allowed:         decision.Allowed,
					Reason:          decision.Reason,
					Use:             decision.Use,
					Status:          decision.Status,
					PaymentWarning:  decision.PaymentWarning,
					UsedOutageGrace: decision.UsedOutageGrace,
					TrialStarted:    decision.TrialStarted,
				}
				if decision.Denial != nil {
					res.ErrorCode = decision.Denial.Code
				}
				if !decision.Allowed || decision.PaymentWarning {
					if cache, _, cacheErr := licStore.GetLicenseCache(ctx); cacheErr == nil && cache.Outcome == "license" && cache.License != nil {
						res.TrialEndsAt = cache.License.TrialEndsAt
						res.PaidThrough = cache.License.PaidThrough
						res.RecoveryEndsAt = cache.License.RecoveryEndsAt
					}
				}
				return res, nil
			},
		}
		return func(ctx context.Context, raw json.RawMessage) (cloudstage.AdmissionResult, error) {
			ctx, raw, cancel, err := rawStageContext(ctx, raw, 60*time.Second)
			if err != nil {
				return cloudstage.AdmissionResult{}, stageOperationError(err, "AdmissionFailed")
			}
			defer cancel()
			admissionMode, raw, err := extractAdmissionMode(raw)
			if err != nil {
				return cloudstage.AdmissionResult{}, messages.InvokeResponse_Error{Type: "AdmissionFailed.invalid_request", Message: err.Error()}
			}
			var result cloudstage.AdmissionResult
			switch admissionMode {
			case "", "admission":
				result, err = cloudstage.Admit(ctx, raw, host)
			case "pre_agent":
				result, err = cloudstage.AdmitPreAgent(ctx, raw, host)
			default:
				return cloudstage.AdmissionResult{}, messages.InvokeResponse_Error{Type: "AdmissionFailed.invalid_request", Message: "admission mode is invalid"}
			}
			if invocationExecutionTimeout(ctx, err) {
				return result, messages.InvokeResponse_Error{Type: cloudstage.ExecutionDeadlineFailure, Message: "original review execution hour exhausted"}
			}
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
	store := &artifacts.S3{Client: c.S3}
	reporter, err := reviewstatus.NewReporter(reviewstatus.Reporter{
		Progress: progress,
		Evidence: store,
		SFN:      c.SFN, ExecutionPrefix: env("MAR_EXECUTION_PREFIX"), Bucket: bucket,
		Read:                 statusReader(c.S3, bucket),
		ReadProviderManifest: providerManifestReader(store, bucket),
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
	})
	if err != nil {
		return nil, err
	}
	var resolve func(context.Context, reviewstatus.Event) (reviewstatus.Event, bool, error)
	if env("MAR_RESUME_AUTHORIZER") != "" {
		executions, ok := c.SFN.(recovery.Executions)
		if !ok {
			return nil, &startupError{Reason: "recovery_executions_unavailable"}
		}
		table, replay := env("MAR_LIFECYCLE_TABLE"), env("MAR_LIFECYCLE_REPLAY")
		if table == "" || replay == "" || c.ManualReview == nil {
			return nil, &startupError{Reason: "manual_review_unavailable"}
		}
		controller := recovery.Controller{Store: reporter.Evidence, Progress: progress, SFN: executions, Tasks: c.ECS, Cluster: env("MAR_CLUSTER_ARN"), Machine: env("MAR_STATE_MACHINE_ARN"), Bucket: bucket, AppID: appID, InstallationID: installation, GitHub: reporter.GitHub, StartManualReview: c.ManualReview(table, replay),
			Authorize: func(ctx context.Context, id int64) (bool, error) {
				raw, _ := json.Marshal(management.PaidAuthorization{SenderID: id})
				// Authorization only reads the current identity/grant; safe SDK retries
				// prevent a brief service/network failure from requiring another click.
				out, err := lambdacapacity.InvokeReadOnly(ctx, c.Lambda, &awslambda.InvokeInput{FunctionName: aws.String(env("MAR_RESUME_AUTHORIZER")), Payload: raw})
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
		resolve = func(ctx context.Context, event reviewstatus.Event) (reviewstatus.Event, bool, error) {
			arn, err := controller.Handle(ctx, *event.CheckAction)
			if err != nil {
				return event, false, err
			}
			return reviewstatus.Event{ExecutionARN: arn}, arn == "", nil
		}
	}
	return reportHandler{report: reporter.ReportResult, resolve: resolve}, nil
}

func providerManifestReader(store artifacts.Store, bucket string) func(context.Context, string, stage.ProviderAttemptIdentity) (stage.LoadedProviderAttempt, error) {
	return func(ctx context.Context, runID string, id stage.ProviderAttemptIdentity) (stage.LoadedProviderAttempt, error) {
		return stage.LoadProviderManifest(ctx, store, bucket, runID, id)
	}
}

// statusReader reads one reporting artifact within its size limit. It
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
		limit := int64(maxStatusRead)
		if strings.HasSuffix(key, "/"+artifacts.PrepareResultPath) {
			limit = stage.MaxPrepareResultBytes
		}
		raw, err := io.ReadAll(io.LimitReader(out.Body, limit+1))
		if err != nil {
			return nil, artifacts.ServiceFailure(ctx, "S3", "ReadObject", key, err)
		}
		if int64(len(raw)) > limit {
			return nil, failure.New(fmt.Sprintf("reporting artifact %s exceeds the status read limit", key))
		}
		return raw, nil
	}
}

// reportHandler runs reporting once. Dependency retries belong to replay-safe
// operations; repeating the report can repeat an ambiguous GitHub POST.
type reportHandler struct {
	resolve func(context.Context, reviewstatus.Event) (reviewstatus.Event, bool, error)
	report  func(context.Context, reviewstatus.Event) (reviewstatus.Result, error)
}

func (r reportHandler) handle(ctx context.Context, event reviewstatus.Event) (reviewstatus.Result, error) {
	if arn := reportedExecution(event); arn != "" {
		ctx = logctx.With(ctx, "execution_arn", arn)
	}
	stage, cancel, err := stageContext(ctx, event.StageStartedAt, 90*time.Second, event.ExecutionDeadline)
	if err != nil {
		logUpdateFailure(ctx, event, reviewstatus.Result{}, err, err)
		return reviewstatus.Result{}, err
	}
	defer cancel()
	work, cancelWork := workContext(stage)
	defer cancelWork()
	if work.Err() != nil {
		err := reportContextFailure(stage, context.Cause(work))
		callbackErr := invocationError(stage, err)
		logUpdateFailure(ctx, event, reviewstatus.Result{}, err, callbackErr)
		return reviewstatus.Result{}, callbackErr
	}
	result, err := r.report(work, event)
	if err != nil {
		primary := reviewstatus.PrimaryFailure(err)
		if errors.Is(primary, context.DeadlineExceeded) || errors.Is(primary, context.Canceled) || errors.Is(primary, cloudstage.ErrExecutionDeadline) {
			err = reportContextFailure(stage, err)
		}
		callbackErr := invocationError(stage, err)
		logUpdateFailure(ctx, event, result, err, callbackErr)
		return result, callbackErr
	}
	return result, nil
}

// A Lambda's existing reserve can end work just before the original hour.
// Name that bound explicitly, so a caught proactive timeout stays truthful.
func invocationExecutionTimeout(ctx context.Context, err error) bool {
	original, ok := cloudstage.ExecutionBound(ctx)
	bounded, hasDeadline := ctx.Deadline()
	primary := reviewstatus.PrimaryFailure(err)
	// Only a failure carrying this context's cause proves attribution. Reading
	// ctx.Err after cleanup could relabel an earlier dependency timeout.
	return ok && hasDeadline && original.Equal(bounded) &&
		errors.Is(primary, cloudstage.ErrExecutionDeadline)
}

func invocationError(ctx context.Context, err error) error {
	if invocationExecutionTimeout(ctx, err) {
		return messages.InvokeResponse_Error{Type: cloudstage.ExecutionDeadlineFailure, Message: "original review execution hour exhausted"}
	}
	return lambdaError(err)
}

func reportContextFailure(ctx context.Context, err error) error {
	class, phase, message := reviewer.TimedOut, "report", "GitHub reporting deadline exceeded"
	if invocationExecutionTimeout(ctx, err) {
		phase, message = "execution_deadline", "original review execution hour exhausted"
	}
	if !errors.Is(err, context.DeadlineExceeded) && errors.Is(err, context.Canceled) {
		class, message = reviewer.Cancelled, "GitHub reporting cancelled"
	}
	return &reviewer.Error{Classification: class, Phase: phase, Message: message, Cause: reviewstatus.PrimaryFailure(err)}
}

// stageContext caps retries at the original host-captured budget and at this
// invocation's deadline. SFN overwrites metadata from workflow input before
// invoking. Non-workflow terminal events use the current invocation budget.
func stageContext(ctx context.Context, started string, budget time.Duration, executionDeadline string) (context.Context, context.CancelFunc, error) {
	execution, cancelExecution, err := cloudstage.ExecutionContext(ctx, executionDeadline)
	if err != nil {
		if reviewer.Classify(err) == reviewer.TimedOut {
			return ctx, func() {}, messages.InvokeResponse_Error{Type: cloudstage.ExecutionDeadlineFailure, Message: reviewer.FailureMessage(err)}
		}
		return ctx, func() {}, lambdaError(err)
	}
	ctx = execution
	now := time.Now()
	deadline := now.Add(budget)
	if started != "" {
		entered, err := time.Parse(time.RFC3339Nano, started)
		if err != nil {
			cancelExecution()
			return ctx, func() {}, messages.InvokeResponse_Error{Type: "StageBudget.invalid_request", Message: "Lambda stage start timestamp is invalid"}
		}
		// A remote clock ahead of this invocation cannot grant extra time.
		// Retries still retain an earlier captured stage deadline.
		if captured := entered.Add(budget); captured.Before(deadline) {
			deadline = captured
		}
	}
	bounded, cancelStage := context.WithDeadline(ctx, deadline)
	cancel := func() { cancelStage(); cancelExecution() }
	if bounded.Err() != nil {
		cancel()
		if errors.Is(bounded.Err(), context.Canceled) {
			return ctx, func() {}, messages.InvokeResponse_Error{Type: "StageBudget.cancelled", Message: "Lambda stage invocation cancelled"}
		}
		return ctx, func() {}, messages.InvokeResponse_Error{Type: "StageBudget.timed_out", Message: "original Lambda stage budget exhausted"}
	}
	return bounded, cancel, nil
}

// Only reporter-specific metadata failures need renaming. Shared stage and
// execution timeout names retain their orchestration meaning.
func stageOperationError(err error, operation string) error {
	var invocation messages.InvokeResponse_Error
	if errors.As(err, &invocation) && strings.HasPrefix(invocation.Type, "ReportFailed.") {
		invocation.Type = operation + strings.TrimPrefix(invocation.Type, "ReportFailed")
		return invocation
	}
	return err
}

// Remove orchestration-only metadata before strict admission/reconciliation
// decoding. Invalid JSON still reaches the existing operation-specific parser.
func rawStageContext(ctx context.Context, raw json.RawMessage, budget time.Duration) (context.Context, json.RawMessage, context.CancelFunc, error) {
	var fields map[string]json.RawMessage
	var started, executionDeadline string
	if json.Unmarshal(raw, &fields) == nil {
		if value, ok := fields["execution_deadline"]; ok {
			if json.Unmarshal(value, &executionDeadline) != nil || executionDeadline == "" {
				return ctx, raw, func() {}, messages.InvokeResponse_Error{Type: "ReportFailed.invalid_request", Message: "original execution deadline is invalid"}
			}
			delete(fields, "execution_deadline")
		}
		if value, ok := fields["stage_started_at"]; ok {
			if json.Unmarshal(value, &started) != nil || started == "" {
				return ctx, raw, func() {}, messages.InvokeResponse_Error{Type: "StageBudget.invalid_request", Message: "Lambda stage start timestamp is invalid"}
			}
			delete(fields, "stage_started_at")
		}
		if started != "" || executionDeadline != "" {
			raw, _ = json.Marshal(fields)
		}
	}
	bounded, cancel, err := stageContext(ctx, started, budget, executionDeadline)
	return bounded, raw, cancel, err
}

func extractAdmissionMode(raw json.RawMessage) (string, json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return "", raw, nil
	}
	value, ok := fields["mode"]
	if !ok {
		return "", raw, nil
	}
	var mode string
	if json.Unmarshal(value, &mode) != nil {
		return "", raw, failure.New("admission mode is invalid")
	}
	delete(fields, "mode")
	updated, err := json.Marshal(fields)
	if err != nil {
		return "", raw, err
	}
	return mode, updated, nil
}

func classifyLicenseEvaluationError(err error) (cloudstage.LicenseCheckResult, bool) {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return cloudstage.LicenseCheckResult{}, false
	}
	if _, ok := artifacts.ServiceDetails(err); ok {
		return cloudstage.LicenseCheckResult{}, false
	}
	if errors.Is(err, management.ErrMissing) {
		return cloudstage.LicenseCheckResult{
			Allowed:   false,
			Reason:    "disconnected",
			ErrorCode: "invalid_installation_key",
		}, true
	}
	var remote *licensing.Error
	if errors.As(err, &remote) {
		reason := "licensing_unavailable"
		if remote.IsUseRequired() || remote.IsCommercialUseRequired() {
			reason = "use_required"
		} else if remote.IsPermanentRevocation() {
			reason = "disconnected"
		}
		return cloudstage.LicenseCheckResult{
			Allowed:   false,
			Reason:    reason,
			ErrorCode: remote.Code,
		}, true
	}
	var clientErr *licensing.ClientError
	if errors.As(err, &clientErr) && !licensing.IsTransient(err) {
		return cloudstage.LicenseCheckResult{
			Allowed:   false,
			Reason:    "licensing_unavailable",
			ErrorCode: clientErr.Category,
		}, true
	}
	return cloudstage.LicenseCheckResult{}, false
}

// workContext bounds the reporter's work to reportReserve before the stage
// deadline. Without a deadline (direct callers) it only adds cancellation.
func workContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok {
		if original, ok := cloudstage.ExecutionBound(ctx); ok && original.Equal(deadline) {
			return context.WithDeadlineCause(ctx, deadline.Add(-reportReserve), cloudstage.ErrExecutionDeadline)
		}
		return context.WithDeadline(ctx, deadline.Add(-reportReserve))
	}
	return context.WithCancel(ctx)
}

// reportedExecution is the event's execution ARN when it has the shape of
// one; the reporter itself verifies it belongs to the configured workflow.
func reportedExecution(event reviewstatus.Event) string {
	arn := event.ExecutionARN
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
	var invocation messages.InvokeResponse_Error
	if errors.As(primary, &invocation) {
		if invocation.Type == cloudstage.ExecutionDeadlineFailure {
			return string(reviewer.TimedOut), "execution_deadline"
		}
		if strings.HasPrefix(invocation.Type, "StageBudget.") {
			return strings.TrimPrefix(invocation.Type, "StageBudget."), "stage_budget"
		}
		if strings.HasPrefix(invocation.Type, "ReportFailed.") {
			return strings.TrimPrefix(invocation.Type, "ReportFailed."), "report"
		}
	}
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

// logUpdateFailure records the final invocation failure at ERROR. Application
// failures are never replayed by the workflow.
func logUpdateFailure(ctx context.Context, event reviewstatus.Event, result reviewstatus.Result, err, callbackErr error) {
	logger := slog.Default()
	if !logger.Enabled(ctx, slog.LevelError) {
		return
	}
	classification, phase := reportClassification(err)
	primary := reviewstatus.PrimaryFailure(err)
	attrs := []any{"run_id", result.RunID, "execution_arn", event.ExecutionARN,
		"attempt", 1, "max_attempts", 1, "will_retry", false, "workflow_will_retry", false, "reason", "report_failed",
		"classification", classification, "phase", phase, "failure", reviewer.FailureMessage(primary), "error_type", fmt.Sprintf("%T", primary)}
	if others := reviewstatus.Failures(err)[1:]; len(others) > 0 {
		secondary := make([]string, 0, min(len(others), maxSecondaryFailures))
		for _, other := range others[:min(len(others), maxSecondaryFailures)] {
			secondary = append(secondary, reviewer.FailureMessage(other))
		}
		attrs = append(attrs, "secondary_failures", secondary)
	}
	if service, ok := artifacts.ServiceDetails(primary); ok {
		attrs = append(attrs, service.LogAttr())
	}
	var githubFailure *githubcli.RequestError
	if errors.As(primary, &githubFailure) {
		attrs = append(attrs, "github_operation", githubFailure.Operation, "github_endpoint", githubFailure.Endpoint,
			"github_status", githubFailure.Diagnostic.Status, "github_reason", githubFailure.Diagnostic.Reason,
			"github_code", logctx.Token(githubFailure.Diagnostic.Code), "github_request_id", logctx.Token(githubFailure.RequestID),
			"github_transport", githubFailure.Transport)
	}
	messageID, errorType := statusqueue.ReportFailureFields(ctx, callbackErr)
	if messageID != "" {
		attrs = append(attrs, "message_id", messageID, "report_error_type", errorType)
	}
	logger.ErrorContext(ctx, "review_status_update_failed", attrs...)
	if messageID != "" {
		statusqueue.MarkReportFailureLogged(ctx)
	}
}
