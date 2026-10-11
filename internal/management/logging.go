package management

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"

	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// Management records are JSON under the Lambda's default handler
// (logctx.NewJSONLogger). msg is a stable event name, and every failure
// carries a stable reason so operators can tell problems apart. Records never
// contain raw SDK or GitHub text, cookies, OAuth state or codes, or provider
// responses. Request correlation (request_id, lambda_request_id and, once
// signed in, actor_id) travels in the request context through logctx, so
// records that dependencies log with that context carry it too.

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
	if reason, ok := Reason(err); ok {
		return reason
	}
	return fallback
}

// Reason returns the stable management reason of err: the category of a
// management operation failure or of a failed GitHub account call. Callers
// in other packages (the mar CLI) log it as cause_reason.
func Reason(err error) (string, bool) {
	var e *opError
	if errors.As(err, &e) && e.reason != "" {
		return e.reason, true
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
	attrs := []any{"reason", reasonOf(err, fallback)}
	// Any MAR-authored failure in the chain (failure.Error, GitHubError, or a
	// dependency's own authored type such as the GitHub readiness check's).
	var authored reviewer.AuthoredFailure
	if errors.As(err, &authored) {
		attrs = append(attrs, "detail", authored.Error())
	} else if detail, ok := artifacts.ServiceMessage(err); ok {
		attrs = append(attrs, "detail", detail)
	}
	if attempt := attemptOf(err); attempt != "" {
		attrs = append(attrs, "attempt_id", attempt)
	}
	var license *licensing.ClientError
	if errors.As(err, &license) {
		attrs = append(attrs, "license_operation", license.Operation, "license_category", license.Category)
		if license.Status > 0 {
			attrs = append(attrs, "license_status", license.Status)
		}
	}
	var g *GitHubError
	if errors.As(err, &g) {
		if g.Status > 0 {
			attrs = append(attrs, "github_status", g.Status)
		}
		if g.RequestID != "" {
			attrs = append(attrs, "github_request_id", g.RequestID)
		}
		if g.OAuthError != "" {
			attrs = append(attrs, "github_error", g.OAuthError)
		}
	} else if operation, status, requestID, ok := githubCallOf(err); ok {
		attrs = append(attrs, "github_operation", operation)
		if status > 0 {
			attrs = append(attrs, "github_status", status)
		}
		if requestID != "" {
			attrs = append(attrs, "github_request_id", requestID)
		}
	}
	if d, ok := artifacts.ServiceDetails(err); ok {
		attrs = append(attrs, "service", d.Service, "error_code", d.Code, "service_request_id", d.RequestID, "http_status", d.HTTPStatus, "transport", d.Transport)
	} else {
		attrs = append(attrs, serviceAttrs(err)...)
	}
	var types []string
	for cause := err; cause != nil && len(types) < 8; cause = errors.Unwrap(cause) {
		types = append(types, fmt.Sprintf("%T", cause))
	}
	if len(types) > 0 {
		attrs = append(attrs, "error_types", types)
	}
	return attrs
}

// serviceAttrs is the allowlisted AWS SDK metadata of errors that did not
// pass through artifacts.ServiceFailure (DynamoDB, SSM and Step Functions).
func serviceAttrs(err error) []any {
	var attrs []any
	var api smithy.APIError
	if errors.As(err, &api) {
		attrs = append(attrs, "error_code", safeToken(api.ErrorCode()))
	}
	var id interface{ ServiceRequestID() string }
	if errors.As(err, &id) {
		attrs = append(attrs, "service_request_id", safeToken(id.ServiceRequestID()))
	}
	var status interface{ HTTPStatusCode() int }
	if errors.As(err, &status) {
		attrs = append(attrs, "http_status", status.HTTPStatusCode())
	}
	if transport := transportOf(err); transport != "" {
		attrs = append(attrs, "transport", transport)
	}
	return attrs
}

func transportOf(err error) string {
	var dns *net.DNSError
	var network net.Error
	switch {
	case errors.As(err, &dns):
		return "dns"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &network) && network.Timeout():
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	}
	return ""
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
	slog.ErrorContext(ctx, "management_operation_failed", attrs...)
}

// readinessFailed logs a GitHub readiness failure at the level of its state,
// as graded by the readiness check (ReadinessFailure): an unconnected
// installation is INFO and a choice the GitHub owner must change in GitHub is
// WARN, both as management_readiness_not_ready; a broken state that needs
// operator action stays ERROR management_operation_failed. The record adds
// readiness_reason, the readiness check's own category. A failure without a
// readiness state (for example an unconfigured check) is ERROR.
func readinessFailed(ctx context.Context, status int, fallback string, err error, attrs ...any) {
	var state ReadinessFailure
	if !errors.As(err, &state) {
		operationFailed(ctx, status, fallback, err, attrs...)
		return
	}
	attrs = append(append(attrs, "response_status", status), failureAttrs(fallback, err)...)
	attrs = append(attrs, "readiness_reason", state.ReadinessReason())
	level := state.ReadinessLevel()
	msg := "management_readiness_not_ready"
	if level >= slog.LevelError {
		level, msg = slog.LevelError, "management_operation_failed"
	}
	slog.Log(ctx, level, msg, attrs...)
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
	slog.WarnContext(ctx, "management_request_rejected", append([]any{"reason", reason, "response_status", status}, attrs...)...)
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
