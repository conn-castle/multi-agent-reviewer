package management

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubonboarding"
	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/managementconfig"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// Management uses the shared JSON writer. Failures carry a stable event name
// and reason, plus available typed causes and MAR-authored detail. Correlation
// (http_request_id, lambda_request_id and actor_id after sign-in) travels
// through the request context into dependency records.

// opError is a MAR-authored failure tagged with a stable log reason. Error()
// is only the MAR message; the cause stays reachable through errors.As.
type opError struct {
	reason  string
	attempt string
	err     error
}

func (e *opError) Error() string { return e.err.Error() }
func (e *opError) Unwrap() error { return e.err }

func fail(reason, message string, cause error) error {
	return failAttempt(reason, message, "", cause)
}

// failAttempt also records the provider connection attempt it concerns.
func failAttempt(reason, message, attempt string, cause error) error {
	return &opError{reason: reason, attempt: attempt, err: failure.Wrap(message, cause)}
}

func reasonOf(err error, fallback string) string {
	if reason, ok := managementReason(err); ok {
		return reason
	}
	return fallback
}

// managementReason returns the stable management reason of err: the category of a
// management operation failure or of a failed GitHub account call.
func managementReason(err error) (string, bool) {
	var e *opError
	if errors.As(err, &e) && e.reason != "" {
		return e.reason, true
	}
	if config, ok := errors.AsType[*managementconfig.Error](err); ok {
		return config.Reason, true
	}
	var g *GitHubError
	if errors.As(err, &g) && g.Reason != "" {
		return g.Reason, true
	}
	var license *licensing.ClientError
	if errors.As(err, &license) {
		return "license_client_" + license.Category, true
	}
	return "", false
}

func attemptOf(err error) string {
	var e *opError
	if errors.As(err, &e) {
		return e.attempt
	}
	return ""
}

// failureAttrs describes err with its stable reason, MAR-authored detail and
// allowlisted service or GitHub metadata. It logs Error() text only for
// MAR-authored failures, never an unauthored err.Error(),
// which can embed SDK text for errors wrapped with %w by other packages.
func failureAttrs(fallback string, err error) []any {
	cause := logctx.CauseOf(err)
	attrs := []any{"reason", reasonOf(err, fallback)}
	if cause.Detail == "" {
		cause.Detail, _ = artifacts.ServiceMessage(err)
	}
	if attempt := attemptOf(err); attempt != "" {
		attrs = append(attrs, "attempt_id", attempt)
	}
	// The MAR account service is a remote party: its code and request ID are
	// written only when they pass the identifier screen.
	var license *licensing.ClientError
	var remote *licensing.Error
	if errors.As(err, &license) {
		attrs = append(attrs, "license_operation", license.Operation, "license_category", license.Category)
		if license.Status > 0 {
			attrs = append(attrs, "service_http_status", license.Status)
		}
	} else if errors.As(err, &remote) {
		if remote.Status > 0 {
			attrs = append(attrs, "service_http_status", remote.Status)
		}
		if code := logctx.Token(remote.Code); code != "" {
			attrs = append(attrs, "service_code", code)
		}
		if id := logctx.Token(remote.RequestID); id != "" {
			attrs = append(attrs, "service_request_id", id)
		}
		// The service's own message is not written here: the code gets MAR's
		// fixed explanation, never the code itself.
		if cause.Detail == "" {
			cause.Detail = licensing.Explanation(remote.Code)
		}
	}
	var g *GitHubError
	if errors.As(err, &g) {
		if g.Status > 0 {
			attrs = append(attrs, "github_status", g.Status)
		}
		if id := logctx.Token(g.RequestID); id != "" {
			attrs = append(attrs, "github_request_id", id)
		}
		if code := logctx.Token(g.OAuthError); code != "" {
			attrs = append(attrs, "github_error", code)
		}
	} else if call, ok := errors.AsType[*githubonboarding.Error](err); ok && call.Operation != "" {
		attrs = append(attrs, "github_operation", call.Operation)
		if call.HTTPStatus > 0 {
			attrs = append(attrs, "github_status", call.HTTPStatus)
		}
		if id := logctx.Token(call.GitHubRequestID); id != "" {
			attrs = append(attrs, "github_request_id", id)
		}
	}
	if d, ok := artifacts.ServiceDetails(err); ok {
		attrs = append(attrs, d.LogAttr())
		cause.AWSService, cause.AWSOperation, cause.ErrorCode = "", "", ""
		cause.HTTPStatus, cause.ServiceRequestID, cause.Transport = 0, "", ""
	}
	return append(attrs, cause.Attr())
}

// safeToken admits only short identifier-shaped values (codes and request
// ids), so a crafted upstream value cannot inject free text into records.
func safeToken(s string) string {
	if len(s) == 0 || len(s) > 128 {
		return "unavailable"
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == ':' || r == '/' || r == '+' || r == '.') {
			return "unavailable"
		}
	}
	return s
}

// operationFailed logs a dependency failure that needs operator attention.
func operationFailed(ctx context.Context, status int, fallback string, err error, attrs ...any) {
	attrs = append(append(attrs, "response_status", status), failureAttrs(fallback, err)...)
	level := slog.LevelError
	switch fallback {
	case "review_execution_unreadable", "review_findings_count_unverified", "review_pull_metadata_unavailable":
		level = slog.LevelWarn
	}
	slog.Log(ctx, level, "management_operation_failed", attrs...)
}

// readinessFailed logs the page's readiness state and its reason. The check
// has already written each state as github_readiness_failed at its level, so
// a state that needs an operator stays one Error and this record, at Info,
// only ties it to the page.
func readinessFailed(ctx context.Context, status int, fallback string, err error, attrs ...any) {
	state, ok := errors.AsType[*githubonboarding.Error](err)
	if !ok {
		operationFailed(ctx, status, fallback, err, attrs...)
		return
	}
	attrs = append(append(attrs, "response_status", status), failureAttrs(fallback, err)...)
	attrs = append(attrs, "readiness_reason", state.Reason)
	level := state.ReadinessLevel()
	if level >= slog.LevelError {
		level = slog.LevelInfo
	}
	slog.Log(ctx, level, "management_readiness_not_ready", attrs...)
}

// A transient provider-status read degrades a 200 workspace response; it is
// expected to recover on reload. Permission and configuration failures still
// need operator attention and retain ERROR severity.
func providerReadinessFailed(ctx context.Context, provider string, err error) {
	if transientProviderStatus(err) {
		attrs := []any{"provider", provider, "action", "readiness", "response_status", 200, "readiness_reason", "provider_status_unavailable"}
		slog.WarnContext(ctx, "management_readiness_not_ready", append(attrs, failureAttrs("readiness_provider_status", err)...)...)
		return
	}
	operationFailed(ctx, 200, "readiness_provider_status", err, "provider", provider, "action", "readiness")
}

func transientProviderStatus(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var api smithy.APIError
	if errors.As(err, &api) {
		switch api.ErrorCode() {
		case "Throttling", "ThrottlingException", "TooManyRequestsException", "RequestTimeout", "ServiceUnavailable", "ServiceUnavailableException", "InternalServerError", "InternalServerErrorException":
			return true
		}
	}
	var status interface{ HTTPStatusCode() int }
	if errors.As(err, &status) {
		return status.HTTPStatusCode() == 429 || status.HTTPStatusCode() >= 500
	}
	return false
}

// rejected logs a client or security outcome. Callers pass only MAR-derived
// identifiers, never submitted values.
func rejected(ctx context.Context, status int, reason string, attrs ...any) {
	level := slog.LevelInfo
	switch reason {
	case "request_too_large", "request_path_invalid", "request_body_invalid", "request_invalid", "page_not_found", "method_not_allowed", "form_invalid", "sign_in_required":
		level = slog.LevelDebug
	case "origin_mismatch", "sign_in_state_mismatch", "login_rate_limited":
		level = slog.LevelWarn
	}
	slog.Log(ctx, level, "management_request_rejected", append([]any{"reason", reason, "response_status", status}, attrs...)...)
}

// rejectedFailure logs a client outcome caused by err, adding err's
// MAR-authored message as detail when it has one.
func rejectedFailure(ctx context.Context, status int, reason string, err error, attrs ...any) {
	var authored reviewer.AuthoredFailure
	if errors.As(err, &authored) {
		attrs = append(attrs, "detail", authored.Error())
	}
	rejected(ctx, status, reason, attrs...)
}

// reject logs a client or security outcome and renders its fixed message.
func reject(ctx context.Context, w http.ResponseWriter, status int, reason, message string, attrs ...any) {
	rejected(ctx, status, reason, attrs...)
	failurePage(ctx, w, status, message)
}
