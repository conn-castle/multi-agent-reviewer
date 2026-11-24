// Package webhook authenticates GitHub deliveries and starts the existing review workflow.
package webhook

import (
	"bytes"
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
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
)

type Starter interface {
	StartExecution(context.Context, *sfn.StartExecutionInput, ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error)
}

type Handler struct {
	Lifecycle       *lifecycle.AWS
	KickReplay      func(context.Context) error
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
	if req.RequestContext.HTTP.Method == "GET" && req.RawPath == "/health" {
		return events.LambdaFunctionURLResponse{StatusCode: 200, Body: "MAR webhook ready", Headers: map[string]string{"Cache-Control": "no-store"}}, nil
	}
	d := newDelivery(ctx, h.Logger, req)
	body, headers, resp, ok := h.authenticate(d, req)
	if !ok {
		return resp, nil
	}
	switch headers["x-github-event"] {
	case "ping":
		return d.reply(200, "pong"), nil
	case "check_run":
		return h.resumeCheckRun(d, body, headers["x-github-delivery"]), nil
	case "pull_request":
		return h.reviewPullRequest(d, body, headers["x-github-delivery"]), nil
	}
	return d.reply(200, "event ignored"), nil
}

// SetupIncomplete returns the bootstrap webhook's refusal before installation
// is authorized to admit reviews.
func SetupIncomplete(ctx context.Context, req events.LambdaFunctionURLRequest) (events.LambdaFunctionURLResponse, error) {
	if req.RequestContext.HTTP.Method != "GET" || req.RawPath != "/health" {
		// The same fields as every other webhook_decision. Refusal during
		// setup is expected, so it stays at INFO rather than reply's ERROR.
		d := newDelivery(ctx, nil, req)
		attrs := append(append([]any{}, d.fields...), "decision", "refused", "reason", "installation_setup_incomplete",
			"response_status", 503, "duration_ms", time.Since(d.started).Milliseconds())
		d.logger.InfoContext(d.ctx, "webhook_decision", attrs...)
	}
	return events.LambdaFunctionURLResponse{StatusCode: 503, Body: "Installation setup is incomplete. Finish setup in the customer dashboard.", Headers: map[string]string{"Cache-Control": "no-store", "Retry-After": "60"}}, nil
}

// delivery is one request's decision state: the attributes every record
// carries, the correlated ctx, and the cause and severity of the decision.
// The ctx is held rather than passed because run correlation is added
// mid-request and every later record and dependency call must carry it.
type delivery struct {
	ctx           context.Context
	logger        *slog.Logger
	started       time.Time
	fields        []any
	cause         error
	warnRejection bool
	// operatorAction marks a client-status decision that requires operator action.
	operatorAction bool
}

func newDelivery(ctx context.Context, logger *slog.Logger, req events.LambdaFunctionURLRequest) *delivery {
	d := &delivery{ctx: ctx, logger: logger, started: time.Now()}
	if d.logger == nil {
		d.logger = slog.Default()
	}
	// Correlation carried in ctx reaches records logged by shared code (the
	// service_failure records of settings, deployment and input storage).
	correlation := []any{logctx.HTTPRequestID, req.RequestContext.RequestID}
	for key, value := range req.Headers {
		if strings.EqualFold(key, "x-github-event") && safeLogIdentity(value) {
			d.fields = append(d.fields, "event", value)
		}
		if strings.EqualFold(key, "x-github-delivery") {
			sum := sha256.Sum256([]byte(value))
			d.fields = append(d.fields, "delivery_sha256", hex.EncodeToString(sum[:]))
			correlation = append(correlation, "delivery_sha256", hex.EncodeToString(sum[:]))
			if safeLogIdentity(value) {
				d.fields = append(d.fields, "delivery_id", value)
				correlation = append(correlation, "delivery_id", value)
			}
		}
	}
	d.ctx = logctx.With(d.ctx, correlation...)
	return d
}

// Emit before blocking calls: a runtime timeout cannot reliably emit a final
// decision, but its last operation can still be correlated with Lambda REPORT.
func (d *delivery) operation(name string) func(error) {
	begin := time.Now()
	attrs := append(append([]any{}, d.fields...), "operation", name)
	level := slog.LevelDebug
	switch name {
	case "load_webhook_secret", "store_execution_input", "start_workflow":
		level = slog.LevelInfo
	}
	d.logger.Log(d.ctx, level, "webhook_operation_started", attrs...)
	return func(err error) {
		attrs = append(attrs, "duration_ms", time.Since(begin).Milliseconds(), "success", err == nil)
		if err != nil {
			attrs = append(attrs, "error_code", safeErrorCode(err), "error_type", fmt.Sprintf("%T", err))
			if detail, ok := failureDetail(err); ok {
				attrs = append(attrs, "detail", detail)
			}
		}
		d.logger.DebugContext(d.ctx, "webhook_operation_completed", attrs...)
	}
}

func (d *delivery) reply(code int, message string) events.LambdaFunctionURLResponse {
	decision := "ignored"
	level := slog.LevelInfo
	switch {
	case code >= 500:
		decision, level = "failed", slog.LevelError
	case code >= 400:
		decision = "rejected"
		if d.warnRejection {
			level = slog.LevelWarn
		}
	case code == 202:
		decision = "accepted"
	case message == "delivery already accepted":
		decision = "already_accepted"
	case message == "pong":
		decision = "ping"
	}
	if d.operatorAction {
		level = slog.LevelError
	}
	attrs := append(append([]any{}, d.fields...), "decision", decision, "reason", message, "response_status", code, "duration_ms", time.Since(d.started).Milliseconds())
	if d.cause != nil {
		attrs = append(attrs, "error_type", fmt.Sprintf("%T", d.cause))
		if detail, ok := failureDetail(d.cause); ok {
			attrs = append(attrs, "detail", detail)
		}
		if detail, ok := artifacts.ServiceMessage(d.cause); ok {
			attrs = append(attrs, "service_failure", detail)
		}
		var requestID interface{ ServiceRequestID() string }
		if errors.As(d.cause, &requestID) && safeLogIdentity(requestID.ServiceRequestID()) {
			attrs = append(attrs, "service_request_id", requestID.ServiceRequestID())
		}
		var httpStatus interface{ HTTPStatusCode() int }
		if errors.As(d.cause, &httpStatus) {
			attrs = append(attrs, "service_http_status", httpStatus.HTTPStatusCode())
		}
		attrs = append(attrs, "deadline_exceeded", errors.Is(d.cause, context.DeadlineExceeded), "cancelled", errors.Is(d.cause, context.Canceled))
	}
	d.logger.Log(d.ctx, level, "webhook_decision", attrs...)
	return events.LambdaFunctionURLResponse{StatusCode: code, Body: message, Headers: map[string]string{"Content-Type": "text/plain", "Cache-Control": "no-store"}}
}

func (d *delivery) fail(operation string, err error, code int, message string) events.LambdaFunctionURLResponse {
	d.cause = err
	d.fields = append(d.fields, "operation", operation, "error_code", safeErrorCode(err))
	return d.reply(code, message)
}

// More enabled reviewers than the limit is an invalid configuration the
// owner must fix, not a delivery or service fault: no workflow starts.
func (d *delivery) refuseRoster(operation, message string, err error) events.LambdaFunctionURLResponse {
	d.cause, d.operatorAction = err, true
	d.fields = append(d.fields, "operation", operation, "code", "too_many_reviewers", "max_enabled_reviewers", reviewsettings.MaxEnabledReviewers)
	return d.reply(422, message)
}

func (h Handler) authenticate(d *delivery, req events.LambdaFunctionURLRequest) ([]byte, map[string]string, events.LambdaFunctionURLResponse, bool) {
	if req.RequestContext.HTTP.Method != "POST" {
		return nil, nil, d.reply(405, "POST required"), false
	}
	if len(req.Body) > 2<<20 {
		return nil, nil, d.reply(413, "delivery too large"), false
	}
	body := []byte(req.Body)
	if req.IsBase64Encoded {
		var err error
		body, err = base64.StdEncoding.DecodeString(req.Body)
		if err != nil {
			return nil, nil, d.reply(400, "invalid body encoding"), false
		}
	}
	headers := make(map[string]string, len(req.Headers))
	for key, value := range req.Headers {
		headers[strings.ToLower(key)] = value
	}
	done := d.operation("load_webhook_secret")
	secret, err := h.Secret(d.ctx)
	if err == nil && len(secret) == 0 {
		err = failure.New("webhook secret unavailable")
	}
	done(err)
	if err != nil {
		return nil, nil, d.fail("load_webhook_secret", err, 503, "webhook authentication unavailable; redeliver from GitHub after resolving configuration"), false
	}
	want := hmac.New(sha256.New, secret)
	_, _ = want.Write(body)
	for i := range secret {
		secret[i] = 0
	}
	// The response stays "invalid signature"; the stable code names which
	// check failed so a misconfigured sender is told apart from a forgery.
	// Any failed check is a Warning: a sender without the secret stops every
	// review.
	rejectSignature := func(code string) ([]byte, map[string]string, events.LambdaFunctionURLResponse, bool) {
		d.fields = append(d.fields, "code", code)
		d.warnRejection = true
		return nil, nil, d.reply(401, "invalid signature"), false
	}
	signature := headers["x-hub-signature-256"]
	if signature == "" {
		return rejectSignature("signature_missing")
	}
	if !strings.HasPrefix(signature, "sha256=") {
		return rejectSignature("signature_prefix_missing")
	}
	got, err := hex.DecodeString(strings.TrimPrefix(signature, "sha256="))
	if err != nil {
		return rejectSignature("signature_not_hex")
	}
	if !hmac.Equal(got, want.Sum(nil)) {
		return rejectSignature("signature_mismatch")
	}
	d.fields = append(d.fields, "authenticated", true)
	bodyHash := sha256.Sum256(body)
	d.fields = append(d.fields, "body_sha256", hex.EncodeToString(bodyHash[:]))
	return body, headers, events.LambdaFunctionURLResponse{}, true
}

func (h Handler) resumeCheckRun(d *delivery, body []byte, deliveryID string) events.LambdaFunctionURLResponse {
	a, err := decodeCheckAction(body, deliveryID)
	if err != nil {
		return d.reply(400, "invalid Check action")
	}
	if a == nil {
		return d.reply(200, "Check action ignored")
	}
	if a.InstallationID != h.InstallationID || h.InstallationID <= 0 {
		// As for pull request deliveries, this refusal stops every review.
		d.fields = append(d.fields, "code", "installation_not_configured")
		d.warnRejection = true
		return d.reply(403, "installation not configured")
	}
	if h.Lifecycle != nil {
		open, e := h.Lifecycle.Store.Barrier().Open(d.ctx, "admission_open")
		if e != nil {
			return d.fail("read_resume_admission", e, 503, "review request acceptance could not be confirmed")
		}
		if !open {
			return h.savePausedCheck(d, *a)
		}
	}
	if h.Resume == nil {
		return d.reply(503, "review recovery is unavailable")
	}
	if err = h.Resume(d.ctx, *a); err != nil {
		if h.Lifecycle != nil && errors.Is(err, maintenance.ErrPaused) {
			return h.savePausedCheck(d, *a)
		}
		d.cause = err
		return d.reply(503, "resume request could not be queued; redeliver from GitHub")
	}
	return d.reply(202, "resume request queued for administrator authorization")
}

// A resume arriving while paused joins the same latest-eligible-PR catch-up
// contract as other requests. Read its canonical saved input to identify the PR;
// never trust a webhook-supplied PR or acknowledge before the retained write.
func (h Handler) savePausedCheck(d *delivery, action reviewstatus.CheckActionRequest) events.LambdaFunctionURLResponse {
	st, e := h.Lifecycle.Store.Read(d.ctx)
	if e != nil {
		return d.fail("read_resume_binding", e, 503, "review request storage is unavailable")
	}
	if action.AppID != st.Binding.AppID {
		return d.reply(403, "Check belongs to another GitHub App")
	}
	key, e := artifacts.RunKey(action.RunID, "execution-input.json")
	if e != nil {
		return d.reply(400, "Check run identity is invalid")
	}
	var raw bytes.Buffer
	if _, _, e = h.Store.GetExact(d.ctx, h.Bucket, key, &raw, artifacts.MaxManifestBytes); e != nil {
		return d.fail("read_resume_pull", e, 503, "canonical review request could not be read")
	}
	input, e := cloudstage.DecodeExecutionInput(raw.Bytes())
	if e != nil || input.Repository != action.Repository || input.PullNumber < 1 {
		return d.reply(409, "Check differs from its canonical review request")
	}
	intent := lifecycle.Intent{RepositoryID: action.RepositoryID, Repository: action.Repository, Pull: input.PullNumber, SenderID: action.SenderID, InstallationID: action.InstallationID, Delivery: action.Delivery, Kind: "manual"}
	if e = h.Lifecycle.Store.Accept(d.ctx, intent); e != nil {
		return d.fail("save_paused_resume", e, 503, "review request was not confirmed saved; retry this delivery")
	}
	return d.reply(202, "latest eligible PR revision durably saved for automatic processing after the update")
}

type pullRequestEvent struct {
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

func (h Handler) admitPullRequest(d *delivery, body []byte, deliveryID string) (pullRequestEvent, events.LambdaFunctionURLResponse, bool) {
	var event pullRequestEvent
	if err := json.Unmarshal(body, &event); err != nil {
		return event, d.reply(400, "invalid delivery"), false
	}
	d.fields = append(d.fields, "repository_id", event.Repository.ID, "pull_number", event.Number, "installation_id", event.Installation.ID)
	for label, value := range map[string]string{"event_head": event.PullRequest.Head.SHA, "event_base": event.PullRequest.Base.SHA} {
		if len(value) == 40 {
			if _, err := hex.DecodeString(value); err == nil {
				d.fields = append(d.fields, label, value)
			}
		}
	}
	if safeLogIdentity(event.Action) {
		d.fields = append(d.fields, "action", event.Action)
	}
	if event.Installation.ID != h.InstallationID || h.InstallationID <= 0 {
		d.fields = append(d.fields, "code", "installation_not_configured")
		d.warnRejection = true
		return event, d.reply(403, "installation not configured"), false
	}
	switch event.Action {
	case "opened", "reopened", "synchronize", "ready_for_review":
	default:
		return event, d.reply(200, "action ignored"), false
	}
	if event.PullRequest.State == "closed" {
		return event, d.reply(200, "closed pull request ignored"), false
	}
	if event.PullRequest.State != "open" {
		d.fields = append(d.fields, "code", "pull_request_not_open")
		if safeLogIdentity(event.PullRequest.State) {
			d.fields = append(d.fields, "pull_request_state", event.PullRequest.State)
		}
		return event, d.reply(400, "invalid pull request"), false
	}
	if event.Number <= 0 {
		d.fields = append(d.fields, "code", "pull_number_invalid")
		return event, d.reply(400, "invalid pull request"), false
	}
	if event.Repository.ID <= 0 {
		d.fields = append(d.fields, "code", "repository_id_invalid")
		return event, d.reply(400, "invalid pull request"), false
	}
	if _, _, err := prepare.ParseRepository(event.Repository.FullName); err != nil {
		return event, d.reply(400, "invalid repository"), false
	}
	if deliveryID == "" || len(deliveryID) > 128 {
		d.fields = append(d.fields, "code", "delivery_identity_invalid")
		return event, d.reply(400, "delivery identity required"), false
	}
	return event, events.LambdaFunctionURLResponse{}, true
}

func (h Handler) reviewPullRequest(d *delivery, body []byte, deliveryID string) events.LambdaFunctionURLResponse {
	event, resp, ok := h.admitPullRequest(d, body, deliveryID)
	if !ok {
		return resp
	}
	if strings.TrimSpace(h.Machine) == "" {
		d.cause = failure.New("state machine ARN is not configured")
		d.fields = append(d.fields, "operation", "validate_configuration")
		return d.reply(503, "webhook is misconfigured; redeliver from GitHub after resolving configuration")
	}
	if !artifacts.ValidBucket(h.Bucket) {
		d.cause = failure.New("artifact bucket name is invalid")
		d.fields = append(d.fields, "operation", "validate_configuration")
		return d.reply(503, "webhook is misconfigured; redeliver from GitHub after resolving configuration")
	}
	if h.Lifecycle != nil {
		intent := lifecycle.Intent{RepositoryID: event.Repository.ID, Repository: event.Repository.FullName, Pull: event.Number, InstallationID: event.Installation.ID, Delivery: deliveryID, Kind: "automatic"}
		logctx.Phase(d.ctx, "accept_waiting_review")
		if err := h.Lifecycle.Store.Accept(d.ctx, intent); err != nil {
			return d.fail("save_waiting_request", err, 503, "review request was not confirmed saved; retry the same delivery")
		}
		if h.KickReplay != nil {
			logctx.Phase(d.ctx, "wake_review_replay")
			if err := h.KickReplay(d.ctx); err != nil {
				d.logger.WarnContext(d.ctx, "waiting_request_kick_failed", logctx.CauseOf(err).Attr())
			}
		}
		return d.reply(202, "review request durably saved; latest eligible revision will be processed automatically")
	}
	// Delivery identity pins the run prefix and Step Functions name so a
	// redelivery reuses the first stored input instead of leaking another.
	id := sha256.Sum256([]byte(deliveryID))
	runID := hex.EncodeToString(id[:])[:16]
	name := fmt.Sprintf("github-%x", id[:])
	d.fields = append(d.fields, "run_id", runID, "execution_name", name, "state_machine_arn", h.Machine)
	d.ctx = logctx.With(d.ctx, "run_id", runID, "execution_name", name)
	probe := hosted.ExecutionInput{Automatic: true, RunID: runID, Repository: event.Repository.FullName, PullNumber: event.Number, Bucket: h.Bucket}
	done := d.operation("reuse_execution_input")
	reused, exists, err := hosted.ReuseStoredExecution(d.ctx, h.Store, probe)
	done(err)
	switch {
	case errors.Is(err, reviewsettings.ErrTooManyReviewers):
		// The stored input is immutable and keyed by this delivery, so a
		// redelivery is refused again whatever the current settings: only a
		// new delivery resolves the fixed settings.
		return d.refuseRoster("reuse_execution_input", fmt.Sprintf("this delivery's stored review input enables more than %d reviewers and is refused on every redelivery; disable or remove reviewers in review settings, then trigger a new delivery by pushing a commit or reopening the pull request", reviewsettings.MaxEnabledReviewers), err)
	case err != nil:
		code, message := 500, "stored review input rejected; see the webhook decision detail"
		if storageUnavailable(err) {
			code, message = 503, "stored review input unavailable; redeliver from GitHub after resolving storage access"
		}
		return d.fail("reuse_execution_input", err, code, message)
	case exists:
		d.fields = append(d.fields, "execution_input_reused", true)
		return h.startWorkflow(d, name, reused)
	}
	settings, resp, ok := h.resolveSettings(d, event.Repository.ID)
	if !ok {
		return resp
	}
	input, err := hosted.NewExecutionInput(hosted.StartOptions{Automatic: true, Repository: event.Repository.FullName, PullNumber: event.Number, Bucket: h.Bucket, Settings: settings})
	if err != nil {
		d.cause = err
		code := "execution_input_creation_failed"
		var selection *reviewsettings.SelectionError
		if errors.As(err, &selection) {
			code = "settings_invalid"
		}
		d.fields = append(d.fields, "operation", "create_execution_input", "code", code)
		return d.reply(500, "review input could not be created")
	}
	input.RunID = runID
	if resp, ok := h.retainDeployment(d, &input); !ok {
		return resp
	}
	done = d.operation("store_execution_input")
	raw, err := hosted.EncodeExecution(d.ctx, input, h.Store)
	done(err)
	if err != nil {
		code, message := 500, "review input rejected; see the webhook decision detail"
		if storageUnavailable(err) {
			code, message = 503, "review input could not be stored; redeliver from GitHub after resolving storage access"
		}
		return d.fail("store_execution_input", err, code, message)
	}
	return h.startWorkflow(d, name, raw)
}

func (h Handler) resolveSettings(d *delivery, repositoryID int64) (*reviewsettings.Snapshot, events.LambdaFunctionURLResponse, bool) {
	if h.Settings == nil {
		return nil, events.LambdaFunctionURLResponse{}, true
	}
	done := d.operation("load_settings")
	document, err := h.Settings.Load(d.ctx)
	done(err)
	if err != nil {
		return nil, d.fail("load_settings", err, 503, "review settings unavailable; redeliver after resolving configuration"), false
	}
	resolved, err := document.Resolve(repositoryID)
	if err != nil {
		return nil, d.fail("resolve_settings", err, 503, "review settings invalid; redeliver after resolving configuration"), false
	}
	// enabled_reviewers counts scheduled reviewer instances; several
	// instances can share one provider.
	d.fields = append(d.fields, "settings_revision", resolved.Revision, "enabled_reviewers", resolved.Settings.EnabledReviewers(), "enabled_providers", len(resolved.Settings.Enabled()))
	// Refused before the deployment snapshot is retained or any input is
	// stored; settings saved before the limit existed still load.
	if err := resolved.Settings.ValidateRoster(); err != nil {
		// A redelivery resolves the settings again, so it succeeds once
		// they are fixed.
		return nil, d.refuseRoster("resolve_settings", fmt.Sprintf("review settings enable more than %d reviewers for this repository; disable or remove reviewers in review settings, then redeliver from GitHub", reviewsettings.MaxEnabledReviewers), err), false
	}
	if len(resolved.Settings.Enabled()) == 0 {
		return nil, d.reply(200, "all reviewers disabled for repository"), false
	}
	return &resolved, events.LambdaFunctionURLResponse{}, true
}

func (h Handler) retainDeployment(d *delivery, input *hosted.ExecutionInput) (events.LambdaFunctionURLResponse, bool) {
	if h.Store != nil && h.Deployment == nil {
		d.cause = failure.New("deployment configuration loader is unavailable")
		d.fields = append(d.fields, "operation", "load_deployment")
		return d.reply(503, "deployment configuration unavailable; redeliver after resolving configuration"), false
	}
	if h.Deployment != nil {
		deploymentOperation := "load_deployment"
		done := d.operation(deploymentOperation)
		snapshot, loadErr := h.Deployment(d.ctx)
		if loadErr == nil {
			done(nil)
			deploymentOperation = "retain_deployment"
			done = d.operation(deploymentOperation)
			input.Deployment, loadErr = deployment.Retain(d.ctx, h.Store, h.Bucket, snapshot)
		}
		done(loadErr)
		if loadErr != nil {
			return d.fail(deploymentOperation, loadErr, 503, "deployment configuration unavailable; redeliver after resolving configuration"), false
		}
	}
	return events.LambdaFunctionURLResponse{}, true
}

func (h Handler) startWorkflow(d *delivery, name string, raw []byte) events.LambdaFunctionURLResponse {
	done := d.operation("start_workflow")
	result, err := h.SFN.StartExecution(d.ctx, &sfn.StartExecutionInput{StateMachineArn: aws.String(h.Machine), Name: aws.String(name), Input: aws.String(string(raw))})
	if result != nil && result.ExecutionArn != nil {
		d.fields = append(d.fields, "execution_arn", *result.ExecutionArn)
	}
	var exists *types.ExecutionAlreadyExists
	if errors.As(err, &exists) {
		done(nil) // An existing execution is the intended redelivery outcome.
		return d.reply(200, "delivery already accepted")
	}
	done(err)
	if err != nil {
		return d.fail("start_workflow", err, 503, "workflow could not be started; redeliver from GitHub")
	}
	return d.reply(202, "review trigger accepted")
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

// safeErrorCode returns the service error code only when it passes
// logctx.Token; any other value is "unavailable".
func safeErrorCode(err error) string {
	if d, ok := artifacts.ServiceDetails(err); ok {
		if code := logctx.Token(d.Code); code != "" {
			return code
		}
		return "unavailable"
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		if code := logctx.Token(apiErr.ErrorCode()); code != "" {
			return code
		}
	}
	return "unavailable"
}
