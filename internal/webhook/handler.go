// Package webhook authenticates GitHub deliveries and starts the existing review workflow.
package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
)

type Starter interface {
	StartExecution(context.Context, *sfn.StartExecutionInput, ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error)
}

type Handler struct {
	Resume          func(context.Context, reviewstatus.CheckActionRequest) error
	Deployment      func(context.Context) (deployment.Snapshot, error)
	Logger          *slog.Logger
	Store           artifacts.Store
	Settings        reviewsettings.Store
	Secret          func(context.Context) ([]byte, error)
	SFN             Starter
	Machine, Bucket string
	InstallationID  int64
}

func (h Handler) Handle(ctx context.Context, req events.LambdaFunctionURLRequest) (events.LambdaFunctionURLResponse, error) {
	started := time.Now()
	logger := h.Logger
	if logger == nil {
		logger = slog.Default()
	}
	fields := []any{"request_id", req.RequestContext.RequestID}
	// Correlation carried in ctx reaches records logged by shared code (the
	// service_failure records of settings, deployment and input storage).
	correlation := []any{"request_id", req.RequestContext.RequestID}
	if invocation, ok := lambdacontext.FromContext(ctx); ok {
		fields = append(fields, "lambda_request_id", invocation.AwsRequestID)
		correlation = append(correlation, "lambda_request_id", invocation.AwsRequestID)
	}
	var cause error
	// operatorAction marks a client-status decision only the owner can
	// resolve, so it is logged at ERROR rather than WARN.
	operatorAction := false
	for key, value := range req.Headers {
		if strings.EqualFold(key, "x-github-event") && safeLogIdentity(value) {
			fields = append(fields, "event", value)
		}
		if strings.EqualFold(key, "x-github-delivery") {
			sum := sha256.Sum256([]byte(value))
			fields = append(fields, "delivery_sha256", hex.EncodeToString(sum[:]))
			correlation = append(correlation, "delivery_sha256", hex.EncodeToString(sum[:]))
			if safeLogIdentity(value) {
				fields = append(fields, "delivery_id", value)
				correlation = append(correlation, "delivery_id", value)
			}
		}
	}
	ctx = logctx.With(ctx, correlation...)
	logger.InfoContext(ctx, "webhook_received", fields...)
	// Emit before blocking calls: a runtime timeout cannot reliably emit a final
	// decision, but its last operation can still be correlated with Lambda REPORT.
	operation := func(name string) func(error) {
		begin := time.Now()
		attrs := append(append([]any{}, fields...), "operation", name)
		logger.InfoContext(ctx, "webhook_operation_started", attrs...)
		return func(err error) {
			attrs = append(attrs, "duration_ms", time.Since(begin).Milliseconds(), "success", err == nil)
			level := slog.LevelInfo
			if err != nil {
				level = slog.LevelError
				attrs = append(attrs, "error_code", safeErrorCode(err), "error_type", fmt.Sprintf("%T", err))
				if detail, ok := failureDetail(err); ok {
					attrs = append(attrs, "detail", detail)
				}
			}
			logger.Log(ctx, level, "webhook_operation_completed", attrs...)
		}
	}
	reply := func(code int, message string) (events.LambdaFunctionURLResponse, error) {
		decision := "ignored"
		level := slog.LevelInfo
		switch {
		case code >= 500:
			decision, level = "failed", slog.LevelError
		case code >= 400:
			decision, level = "rejected", slog.LevelWarn
		case code == 202:
			decision = "accepted"
		case message == "delivery already accepted":
			decision = "already_accepted"
		case message == "pong":
			decision = "ping"
		}
		if operatorAction {
			level = slog.LevelError
		}
		attrs := append(append([]any{}, fields...), "decision", decision, "reason", message, "http_status", code, "duration_ms", time.Since(started).Milliseconds())
		if cause != nil {
			attrs = append(attrs, "error_type", fmt.Sprintf("%T", cause))
			if detail, ok := failureDetail(cause); ok {
				attrs = append(attrs, "detail", detail)
			}
			if detail, ok := artifacts.ServiceMessage(cause); ok {
				attrs = append(attrs, "service_failure", detail)
			}
			var requestID interface{ ServiceRequestID() string }
			if errors.As(cause, &requestID) && safeLogIdentity(requestID.ServiceRequestID()) {
				attrs = append(attrs, "service_request_id", requestID.ServiceRequestID())
			}
			var httpStatus interface{ HTTPStatusCode() int }
			if errors.As(cause, &httpStatus) {
				attrs = append(attrs, "service_http_status", httpStatus.HTTPStatusCode())
			}
			attrs = append(attrs, "deadline_exceeded", errors.Is(cause, context.DeadlineExceeded), "cancelled", errors.Is(cause, context.Canceled))
		}
		logger.Log(ctx, level, "webhook_decision", attrs...)
		return events.LambdaFunctionURLResponse{StatusCode: code, Body: message, Headers: map[string]string{"Content-Type": "text/plain", "Cache-Control": "no-store"}}, nil
	}
	if req.RequestContext.HTTP.Method != "POST" {
		return reply(405, "POST required")
	}
	if len(req.Body) > 2<<20 {
		return reply(413, "delivery too large")
	}
	body := []byte(req.Body)
	if req.IsBase64Encoded {
		var err error
		body, err = base64.StdEncoding.DecodeString(req.Body)
		if err != nil {
			return reply(400, "invalid body encoding")
		}
	}
	headers := make(map[string]string, len(req.Headers))
	for key, value := range req.Headers {
		headers[strings.ToLower(key)] = value
	}
	done := operation("load_webhook_secret")
	secret, err := h.Secret(ctx)
	if err == nil && len(secret) == 0 {
		err = failure.New("webhook secret unavailable")
	}
	done(err)
	if err != nil || len(secret) == 0 {
		cause = err
		fields = append(fields, "operation", "load_webhook_secret", "error_code", safeErrorCode(err))
		return reply(503, "webhook authentication unavailable; redeliver from GitHub after resolving configuration")
	}
	want := hmac.New(sha256.New, secret)
	_, _ = want.Write(body)
	for i := range secret {
		secret[i] = 0
	}
	// The response stays "invalid signature"; the stable code names which
	// check failed so a misconfigured sender is told apart from a forgery.
	signature := headers["x-hub-signature-256"]
	if signature == "" {
		fields = append(fields, "code", "signature_missing")
		return reply(401, "invalid signature")
	}
	if !strings.HasPrefix(signature, "sha256=") {
		fields = append(fields, "code", "signature_prefix_missing")
		return reply(401, "invalid signature")
	}
	got, err := hex.DecodeString(strings.TrimPrefix(signature, "sha256="))
	if err != nil {
		fields = append(fields, "code", "signature_not_hex")
		return reply(401, "invalid signature")
	}
	if !hmac.Equal(got, want.Sum(nil)) {
		fields = append(fields, "code", "signature_mismatch")
		return reply(401, "invalid signature")
	}
	fields = append(fields, "authenticated", true)
	bodyHash := sha256.Sum256(body)
	fields = append(fields, "body_sha256", hex.EncodeToString(bodyHash[:]))
	if headers["x-github-event"] == "ping" {
		return reply(200, "pong")
	}
	if headers["x-github-event"] == "check_run" {
		a, err := decodeCheckAction(body, headers["x-github-delivery"])
		if err != nil {
			return reply(400, "invalid Check action")
		}
		if a == nil {
			return reply(200, "Check action ignored")
		}
		if a.InstallationID != h.InstallationID || h.InstallationID <= 0 {
			return reply(403, "installation not configured")
		}
		if h.Resume == nil {
			return reply(503, "review recovery is unavailable")
		}
		if err = h.Resume(ctx, *a); err != nil {
			cause = err
			return reply(503, "resume request could not be queued; redeliver from GitHub")
		}
		return reply(202, "resume request queued for administrator authorization")
	}
	if headers["x-github-event"] != "pull_request" {
		return reply(200, "event ignored")
	}
	var event struct {
		Action       string `json:"action"`
		Number       int    `json:"number"`
		Installation struct {
			ID int64 `json:"id"`
		} `json:"installation"`
		Repository struct {
			ID       int64  `json:"id"`
			FullName string `json:"full_name"`
		} `json:"repository"`
		PullRequest struct {
			State string `json:"state"`
			Head  struct {
				SHA string `json:"sha"`
			} `json:"head"`
			Base struct {
				SHA string `json:"sha"`
			} `json:"base"`
		} `json:"pull_request"`
	}
	if err := json.Unmarshal(body, &event); err != nil {
		return reply(400, "invalid delivery")
	}
	fields = append(fields, "repository_id", event.Repository.ID, "pull_number", event.Number, "installation_id", event.Installation.ID)
	for label, value := range map[string]string{"event_head": event.PullRequest.Head.SHA, "event_base": event.PullRequest.Base.SHA} {
		if len(value) == 40 {
			if _, err := hex.DecodeString(value); err == nil {
				fields = append(fields, label, value)
			}
		}
	}
	if safeLogIdentity(event.Action) {
		fields = append(fields, "action", event.Action)
	}
	if event.Installation.ID != h.InstallationID || h.InstallationID <= 0 {
		fields = append(fields, "code", "installation_not_configured")
		return reply(403, "installation not configured")
	}
	switch event.Action {
	case "opened", "reopened", "synchronize", "ready_for_review":
	default:
		return reply(200, "action ignored")
	}
	if event.PullRequest.State == "closed" {
		return reply(200, "closed pull request ignored")
	}
	if event.PullRequest.State != "open" {
		fields = append(fields, "code", "pull_request_not_open")
		if safeLogIdentity(event.PullRequest.State) {
			fields = append(fields, "pull_request_state", event.PullRequest.State)
		}
		return reply(400, "invalid pull request")
	}
	if event.Number <= 0 {
		fields = append(fields, "code", "pull_number_invalid")
		return reply(400, "invalid pull request")
	}
	if event.Repository.ID <= 0 {
		fields = append(fields, "code", "repository_id_invalid")
		return reply(400, "invalid pull request")
	}
	if _, _, err := prepare.ParseRepository(event.Repository.FullName); err != nil {
		return reply(400, "invalid repository")
	}
	delivery := headers["x-github-delivery"]
	if delivery == "" || len(delivery) > 128 {
		fields = append(fields, "code", "delivery_identity_invalid")
		return reply(400, "delivery identity required")
	}
	if strings.TrimSpace(h.Machine) == "" {
		cause = failure.New("state machine ARN is not configured")
		fields = append(fields, "operation", "validate_configuration")
		return reply(503, "webhook is misconfigured; redeliver from GitHub after resolving configuration")
	}
	if !artifacts.ValidBucket(h.Bucket) {
		cause = failure.New("artifact bucket name is invalid")
		fields = append(fields, "operation", "validate_configuration")
		return reply(503, "webhook is misconfigured; redeliver from GitHub after resolving configuration")
	}
	// Delivery identity pins the run prefix and Step Functions name so a
	// redelivery reuses the first stored input instead of leaking another.
	id := sha256.Sum256([]byte(delivery))
	runID := hex.EncodeToString(id[:])[:16]
	name := fmt.Sprintf("github-%x", id[:])
	fields = append(fields, "run_id", runID, "execution_name", name, "state_machine_arn", h.Machine)
	ctx = logctx.With(ctx, "run_id", runID, "execution_name", name)
	start := func(raw []byte) (events.LambdaFunctionURLResponse, error) {
		done := operation("start_workflow")
		result, err := h.SFN.StartExecution(ctx, &sfn.StartExecutionInput{StateMachineArn: aws.String(h.Machine), Name: aws.String(name), Input: aws.String(string(raw))})
		if result != nil && result.ExecutionArn != nil {
			fields = append(fields, "execution_arn", *result.ExecutionArn)
		}
		var exists *types.ExecutionAlreadyExists
		if errors.As(err, &exists) {
			done(nil) // An existing execution is the intended redelivery outcome.
			return reply(200, "delivery already accepted")
		}
		done(err)
		if err != nil {
			cause = err
			fields = append(fields, "operation", "start_workflow", "error_code", safeErrorCode(err))
			return reply(503, "workflow could not be started; redeliver from GitHub")
		}
		return reply(202, "review trigger accepted")
	}
	// More enabled reviewers than the limit is an invalid configuration the
	// owner must fix, not a delivery or service fault: no workflow starts.
	rosterRejected := func(operation, message string, err error) (events.LambdaFunctionURLResponse, error) {
		cause, operatorAction = err, true
		fields = append(fields, "operation", operation, "code", "too_many_reviewers", "max_enabled_reviewers", reviewsettings.MaxEnabledReviewers)
		return reply(422, message)
	}
	probe := hosted.ExecutionInput{Automatic: true, RunID: runID, Repository: event.Repository.FullName, PullNumber: event.Number, Bucket: h.Bucket}
	done = operation("reuse_execution_input")
	reused, exists, reuseErr := hosted.ReuseStoredExecution(ctx, h.Store, probe)
	done(reuseErr)
	if err := reuseErr; errors.Is(err, reviewsettings.ErrTooManyReviewers) {
		// The stored input is immutable and keyed by this delivery, so a
		// redelivery is refused again whatever the current settings: only a
		// new delivery resolves the fixed settings.
		return rosterRejected("reuse_execution_input", fmt.Sprintf("this delivery's stored review input enables more than %d reviewers and is refused on every redelivery; disable or remove reviewers in review settings, then trigger a new delivery by pushing a commit or reopening the pull request", reviewsettings.MaxEnabledReviewers), err)
	} else if err != nil {
		cause = err
		fields = append(fields, "operation", "reuse_execution_input", "error_code", safeErrorCode(err))
		if storageUnavailable(err) {
			return reply(503, "stored review input unavailable; redeliver from GitHub after resolving storage access")
		}
		return reply(500, "stored review input rejected; see the webhook decision detail")
	} else if exists {
		fields = append(fields, "execution_input_reused", true)
		return start(reused)
	}
	var settings *reviewsettings.Snapshot
	if h.Settings != nil {
		done := operation("load_settings")
		document, loadErr := h.Settings.Load(ctx)
		done(loadErr)
		if loadErr != nil {
			cause = loadErr
			fields = append(fields, "operation", "load_settings", "error_code", safeErrorCode(loadErr))
			return reply(503, "review settings unavailable; redeliver after resolving configuration")
		}
		resolved, resolveErr := document.Resolve(event.Repository.ID)
		if resolveErr != nil {
			cause = resolveErr
			fields = append(fields, "operation", "resolve_settings", "error_code", safeErrorCode(resolveErr))
			return reply(503, "review settings invalid; redeliver after resolving configuration")
		}
		// enabled_reviewers counts scheduled reviewer instances; several
		// instances can share one provider.
		fields = append(fields, "settings_revision", resolved.Revision, "enabled_reviewers", resolved.Settings.EnabledReviewers(), "enabled_providers", len(resolved.Settings.Enabled()))
		// Refused before the deployment snapshot is retained or any input is
		// stored; settings saved before the limit existed still load.
		if rosterErr := resolved.Settings.ValidateRoster(); rosterErr != nil {
			// A redelivery resolves the settings again, so it succeeds once
			// they are fixed.
			return rosterRejected("resolve_settings", fmt.Sprintf("review settings enable more than %d reviewers for this repository; disable or remove reviewers in review settings, then redeliver from GitHub", reviewsettings.MaxEnabledReviewers), rosterErr)
		}
		if len(resolved.Settings.Enabled()) == 0 {
			return reply(200, "all reviewers disabled for repository")
		}
		settings = &resolved
	}
	input, err := hosted.NewExecutionInput(hosted.StartOptions{Automatic: true, Repository: event.Repository.FullName, PullNumber: event.Number, Bucket: h.Bucket, Settings: settings})
	if err != nil {
		cause = err
		code := "execution_input_creation_failed"
		var selection *reviewsettings.SelectionError
		if errors.As(err, &selection) {
			code = "settings_invalid"
		}
		fields = append(fields, "operation", "create_execution_input", "code", code)
		return reply(500, "review input could not be created")
	}
	input.RunID = runID
	if h.Store != nil && h.Deployment == nil {
		cause = failure.New("deployment configuration loader is unavailable")
		fields = append(fields, "operation", "load_deployment")
		return reply(503, "deployment configuration unavailable; redeliver after resolving configuration")
	}
	if h.Deployment != nil {
		deploymentOperation := "load_deployment"
		done := operation(deploymentOperation)
		snapshot, loadErr := h.Deployment(ctx)
		if loadErr == nil {
			done(nil)
			deploymentOperation = "retain_deployment"
			done = operation(deploymentOperation)
			input.Deployment, loadErr = deployment.Retain(ctx, h.Store, h.Bucket, snapshot)
		}
		done(loadErr)
		if loadErr != nil {
			cause = loadErr
			fields = append(fields, "operation", deploymentOperation, "error_code", safeErrorCode(loadErr))
			return reply(503, "deployment configuration unavailable; redeliver after resolving configuration")
		}
	}
	done = operation("store_execution_input")
	raw, err := hosted.EncodeExecution(ctx, input, h.Store)
	done(err)
	if err != nil {
		cause = err
		fields = append(fields, "operation", "store_execution_input", "error_code", safeErrorCode(err))
		if storageUnavailable(err) {
			return reply(503, "review input could not be stored; redeliver from GitHub after resolving storage access")
		}
		return reply(500, "review input rejected; see the webhook decision detail")
	}
	return start(raw)
}

// failureDetail is the MAR-authored message naming the specific check or step
// that failed. SDK and service text never reaches it.
func failureDetail(err error) (string, bool) {
	var authored reviewer.AuthoredFailure
	if !errors.As(err, &authored) {
		return "", false
	}
	return reviewer.FailureMessage(err), true
}

// storageUnavailable separates a storage outage or denial, which a redelivery
// can recover once access is restored, from an input MAR rejected, which a
// redelivery would repeat.
func storageUnavailable(err error) bool {
	_, service := artifacts.ServiceDetails(err)
	return service || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// Only bounded identifier characters are copied from delivery-controlled input.
func safeLogIdentity(value string) bool {
	if len(value) == 0 || len(value) > 128 {
		return false
	}
	for _, c := range value {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// safeErrorCode returns the service error code only after the same token
// screening artifacts.ServiceFailure applies; any other value is "unavailable".
func safeErrorCode(err error) string {
	if d, ok := artifacts.ServiceDetails(err); ok {
		return d.Code
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && safeServiceCode(apiErr.ErrorCode()) {
		return apiErr.ErrorCode()
	}
	return "unavailable"
}

func safeServiceCode(value string) bool {
	if len(value) == 0 || len(value) > 128 {
		return false
	}
	for _, c := range value {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-_:/+", c)) {
			return false
		}
	}
	return true
}
