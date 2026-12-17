// Package webhook authenticates GitHub deliveries and accepts review requests.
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
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
)

type Handler struct {
	Lifecycle      lifecycle.Store
	KickReplay     func(context.Context) error
	Resume         func(context.Context, reviewstatus.CheckActionRequest) error
	Authorize      func(context.Context, int64) (bool, error)
	Logger         *slog.Logger
	Store          artifacts.Store
	Secret         func(context.Context) ([]byte, error)
	Bucket         string
	InstallationID int64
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
	case "issue_comment":
		return h.reviewIssueComment(d, body, headers["x-github-delivery"]), nil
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

// delivery holds each request's correlated context, log fields, and decision details.
type delivery struct {
	ctx           context.Context
	logger        *slog.Logger
	started       time.Time
	fields        []any
	cause         error
	warnRejection bool
}

func newDelivery(ctx context.Context, logger *slog.Logger, req events.LambdaFunctionURLRequest) *delivery {
	d := &delivery{ctx: ctx, logger: logger, started: time.Now()}
	if d.logger == nil {
		d.logger = slog.Default()
	}
	// Carry request and delivery correlation into the lifecycle store and
	// the saved execution input read for a paused Resume.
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
	case "load_webhook_secret":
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
	case message == "pong":
		decision = "ping"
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
	a, limit, err := decodeCheckAction(body, deliveryID)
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
	open, e := h.Lifecycle.Barrier().Open(d.ctx, "admission_open")
	if e != nil {
		return d.fail("read_resume_admission", e, 503, "review request acceptance could not be confirmed")
	}
	if !open {
		return h.savePausedCheck(d, *a, limit)
	}
	if h.Resume == nil {
		return d.reply(503, "review recovery is unavailable")
	}
	if err = h.Resume(d.ctx, *a); err != nil {
		if errors.Is(err, maintenance.ErrPaused) {
			return h.savePausedCheck(d, *a, limit)
		}
		d.cause = err
		return d.reply(503, "resume request could not be queued; redeliver from GitHub")
	}
	return d.reply(202, "resume request queued for administrator authorization")
}

// A resume arriving while paused joins the same latest-eligible-PR catch-up
// contract as other requests. Read its canonical saved input to identify the PR;
// never trust a webhook-supplied PR or acknowledge before the retained write.
// A skipped review-limit Check is different: its one manual review is spent by
// a permanent receipt that only the reporter writes, after it confirms the
// sender is an administrator. Saving here, before authorization, would let any
// contributor's paused click spend or block it, so the request is refused and
// must be repeated (or redelivered) after the update.
func (h Handler) savePausedCheck(d *delivery, action reviewstatus.CheckActionRequest, limit bool) events.LambdaFunctionURLResponse {
	// Each button belongs to one kind of Check; anything else is stale or forged.
	if limit && action.Identifier == reviewstatus.ResumeAction || !limit && action.Identifier == reviewstatus.RunReviewAction {
		return d.reply(200, "Check action ignored")
	}
	if limit {
		return d.reply(503, "reviews are paused for an update; request the review from this Check again, or redeliver, after it finishes")
	}
	st, e := h.Lifecycle.Read(d.ctx)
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
	if e = h.Lifecycle.Accept(d.ctx, intent); e != nil {
		return d.fail("save_paused_resume", e, 503, "review request was not confirmed saved; retry this delivery")
	}
	return d.reply(202, "latest eligible PR revision durably saved for automatic processing after the update")
}

type reviewEvent struct {
	Action       string `json:"action"`
	Installation struct {
		ID int64 `json:"id"`
	} `json:"installation"`
	Repository struct {
		ID       int64  `json:"id"`
		FullName string `json:"full_name"`
	} `json:"repository"`
}

type pullRequestEvent struct {
	reviewEvent
	Number      int `json:"number"`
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

func (h Handler) reviewPullRequest(d *delivery, body []byte, deliveryID string) events.LambdaFunctionURLResponse {
	var event pullRequestEvent
	if err := json.Unmarshal(body, &event); err != nil {
		return d.reply(400, "invalid delivery")
	}
	d.fields = append(d.fields, "repository_id", event.Repository.ID, "pull_number", event.Number, "installation_id", event.Installation.ID)
	for label, value := range map[string]string{"event_head": event.PullRequest.Head.SHA, "event_base": event.PullRequest.Base.SHA} {
		if len(value) == 40 {
			if _, err := hex.DecodeString(value); err == nil {
				d.fields = append(d.fields, label, value)
			}
		}
	}
	if resp, ok := h.checkInstallation(d, event.reviewEvent); !ok {
		return resp
	}
	switch event.Action {
	case "opened", "reopened", "synchronize", "ready_for_review":
	default:
		return d.reply(200, "action ignored")
	}
	if resp, ok := event.validatePull(d, event.PullRequest.State, event.Number, deliveryID); !ok {
		return resp
	}
	intent := lifecycle.Intent{RepositoryID: event.Repository.ID, Repository: event.Repository.FullName, Pull: event.Number, InstallationID: event.Installation.ID, Delivery: deliveryID, Kind: "automatic"}
	return h.saveReview(d, intent)
}

func (h Handler) checkInstallation(d *delivery, event reviewEvent) (events.LambdaFunctionURLResponse, bool) {
	if safeLogIdentity(event.Action) {
		d.fields = append(d.fields, "action", event.Action)
	}
	if event.Installation.ID != h.InstallationID || h.InstallationID <= 0 {
		d.fields = append(d.fields, "code", "installation_not_configured")
		d.warnRejection = true
		return d.reply(403, "installation not configured"), false
	}
	return events.LambdaFunctionURLResponse{}, true
}

func (event reviewEvent) validatePull(d *delivery, state string, number int, deliveryID string) (events.LambdaFunctionURLResponse, bool) {
	if state == "closed" {
		return d.reply(200, "closed pull request ignored"), false
	}
	if state != "open" {
		d.fields = append(d.fields, "code", "pull_request_not_open")
		if safeLogIdentity(state) {
			d.fields = append(d.fields, "pull_request_state", state)
		}
		return d.reply(400, "invalid pull request"), false
	}
	if number <= 0 {
		d.fields = append(d.fields, "code", "pull_number_invalid")
		return d.reply(400, "invalid pull request"), false
	}
	if event.Repository.ID <= 0 {
		d.fields = append(d.fields, "code", "repository_id_invalid")
		return d.reply(400, "invalid pull request"), false
	}
	if _, _, err := prepare.ParseRepository(event.Repository.FullName); err != nil {
		return d.reply(400, "invalid repository"), false
	}
	if deliveryID == "" || len(deliveryID) > 128 {
		d.fields = append(d.fields, "code", "delivery_identity_invalid")
		return d.reply(400, "delivery identity required"), false
	}
	return events.LambdaFunctionURLResponse{}, true
}

func (h Handler) saveReview(d *delivery, intent lifecycle.Intent) events.LambdaFunctionURLResponse {
	logctx.Phase(d.ctx, "accept_waiting_review")
	message := "review request durably saved; latest eligible revision will be processed automatically"
	var err error
	if intent.Kind == "manual" {
		message = "manual " + message
		err = h.Lifecycle.AcceptOnce(d.ctx, intent)
		if errors.Is(err, lifecycle.ErrDeliveryConflict) {
			d.fields = append(d.fields, "code", "comment_already_used")
			return d.reply(200, "comment command already processed")
		}
	} else {
		err = h.Lifecycle.Accept(d.ctx, intent)
	}
	if err != nil {
		return d.fail("save_waiting_request", err, 503, "review request was not confirmed saved; retry the same delivery")
	}
	if h.KickReplay != nil {
		logctx.Phase(d.ctx, "wake_review_replay")
		if err := h.KickReplay(d.ctx); err != nil {
			d.logger.WarnContext(d.ctx, "waiting_request_kick_failed", logctx.CauseOf(err).Attr())
		}
	}
	return d.reply(202, message)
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
