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
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

type Starter interface {
	StartExecution(context.Context, *sfn.StartExecutionInput, ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error)
}

type Handler struct {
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
	if invocation, ok := lambdacontext.FromContext(ctx); ok {
		fields = append(fields, "lambda_request_id", invocation.AwsRequestID)
	}
	var failure error
	for key, value := range req.Headers {
		if strings.EqualFold(key, "x-github-event") && safeLogIdentity(value) {
			fields = append(fields, "event", value)
		}
		if strings.EqualFold(key, "x-github-delivery") {
			sum := sha256.Sum256([]byte(value))
			fields = append(fields, "delivery_sha256", hex.EncodeToString(sum[:]))
			if safeLogIdentity(value) {
				fields = append(fields, "delivery_id", value)
			}
		}
	}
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
		attrs := append(append([]any{}, fields...), "decision", decision, "reason", message, "http_status", code, "duration_ms", time.Since(started).Milliseconds())
		if failure != nil {
			attrs = append(attrs, "error_type", fmt.Sprintf("%T", failure))
			if detail, ok := artifacts.ServiceMessage(failure); ok {
				attrs = append(attrs, "service_failure", detail)
			}
			var requestID interface{ ServiceRequestID() string }
			if errors.As(failure, &requestID) && safeLogIdentity(requestID.ServiceRequestID()) {
				attrs = append(attrs, "service_request_id", requestID.ServiceRequestID())
			}
			var httpStatus interface{ HTTPStatusCode() int }
			if errors.As(failure, &httpStatus) {
				attrs = append(attrs, "service_http_status", httpStatus.HTTPStatusCode())
			}
			attrs = append(attrs, "deadline_exceeded", errors.Is(failure, context.DeadlineExceeded), "cancelled", errors.Is(failure, context.Canceled))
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
		err = errors.New("webhook secret unavailable")
	}
	done(err)
	if err != nil || len(secret) == 0 {
		failure = err
		fields = append(fields, "operation", "load_webhook_secret", "error_code", safeErrorCode(err))
		return reply(503, "webhook authentication unavailable; redeliver from GitHub after resolving configuration")
	}
	want := hmac.New(sha256.New, secret)
	_, _ = want.Write(body)
	for i := range secret {
		secret[i] = 0
	}
	signature := headers["x-hub-signature-256"]
	if !strings.HasPrefix(signature, "sha256=") {
		return reply(401, "invalid signature")
	}
	got, err := hex.DecodeString(strings.TrimPrefix(signature, "sha256="))
	if err != nil || !hmac.Equal(got, want.Sum(nil)) {
		return reply(401, "invalid signature")
	}
	fields = append(fields, "authenticated", true)
	bodyHash := sha256.Sum256(body)
	fields = append(fields, "body_sha256", hex.EncodeToString(bodyHash[:]))
	if headers["x-github-event"] == "ping" {
		return reply(200, "pong")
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
	if event.PullRequest.State != "open" || event.Number <= 0 || event.Repository.ID <= 0 {
		return reply(400, "invalid pull request")
	}
	if _, _, err := prepare.ParseRepository(event.Repository.FullName); err != nil {
		return reply(400, "invalid repository")
	}
	delivery := headers["x-github-delivery"]
	if delivery == "" || len(delivery) > 128 {
		return reply(400, "delivery identity required")
	}
	if strings.TrimSpace(h.Machine) == "" || !artifacts.ValidBucket(h.Bucket) {
		fields = append(fields, "operation", "validate_configuration")
		return reply(503, "webhook is misconfigured; redeliver from GitHub after resolving configuration")
	}
	// Delivery identity pins the run prefix and Step Functions name so a
	// redelivery reuses the first stored input instead of leaking another.
	id := sha256.Sum256([]byte(delivery))
	runID := hex.EncodeToString(id[:])[:16]
	name := fmt.Sprintf("github-%x", id[:])
	fields = append(fields, "run_id", runID, "execution_name", name, "state_machine_arn", h.Machine)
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
			failure = err
			fields = append(fields, "operation", "start_workflow", "error_code", safeErrorCode(err))
			return reply(503, "workflow could not be started; redeliver from GitHub")
		}
		return reply(202, "review trigger accepted")
	}
	probe := hosted.ExecutionInput{Automatic: true, RunID: runID, Repository: event.Repository.FullName, PullNumber: event.Number, Bucket: h.Bucket}
	done = operation("reuse_execution_input")
	reused, exists, reuseErr := hosted.ReuseStoredExecution(ctx, h.Store, probe)
	done(reuseErr)
	if err := reuseErr; err != nil {
		failure = err
		fields = append(fields, "operation", "reuse_execution_input", "error_code", safeErrorCode(err))
		return reply(500, "review input could not be encoded")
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
			failure = loadErr
			fields = append(fields, "operation", "load_settings", "error_code", safeErrorCode(loadErr))
			return reply(503, "review settings unavailable; redeliver after resolving configuration")
		}
		resolved, resolveErr := document.Resolve(event.Repository.ID)
		if resolveErr != nil {
			failure = resolveErr
			fields = append(fields, "operation", "resolve_settings", "error_code", safeErrorCode(resolveErr))
			return reply(503, "review settings invalid; redeliver after resolving configuration")
		}
		fields = append(fields, "settings_revision", resolved.Revision, "enabled_reviewers", len(resolved.Settings.Enabled()))
		if len(resolved.Settings.Enabled()) == 0 {
			return reply(200, "all reviewers disabled for repository")
		}
		settings = &resolved
	}
	input, err := hosted.NewExecutionInput(hosted.StartOptions{Automatic: true, Repository: event.Repository.FullName, PullNumber: event.Number, Bucket: h.Bucket, Settings: settings})
	if err != nil {
		failure = err
		return reply(500, "review input could not be created")
	}
	input.RunID = runID
	if h.Store != nil && h.Deployment == nil {
		failure = fmt.Errorf("deployment configuration loader is unavailable")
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
			failure = loadErr
			fields = append(fields, "operation", deploymentOperation, "error_code", safeErrorCode(loadErr))
			return reply(503, "deployment configuration unavailable; redeliver after resolving configuration")
		}
	}
	done = operation("store_execution_input")
	raw, err := hosted.EncodeExecution(ctx, input, h.Store)
	done(err)
	if err != nil {
		failure = err
		fields = append(fields, "operation", "store_execution_input", "error_code", safeErrorCode(err))
		return reply(500, "review input could not be encoded")
	}
	return start(raw)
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

func safeErrorCode(err error) string {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode()
	}
	return "unavailable"
}
