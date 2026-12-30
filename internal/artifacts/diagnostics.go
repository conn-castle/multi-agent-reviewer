package artifacts

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"syscall"

	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/retry"
)

// Store errors expose service codes and request identities, never service error
// messages (which can echo credentials or payloads). Log at the boundary so a
// later stage wrapper or the failing evidence store cannot erase the diagnosis.
// The structured service_failure record carries only the allowlisted metadata;
// an authoritative not-found is DEBUG (often an expected absence), every other
// service failure is ERROR unless the caller set WithExpectedFailure.
func storageFailure(ctx context.Context, operation, key string, err error) error {
	return ServiceFailure(ctx, "S3", operation, key, err)
}

type expectedFailureKey struct{}

type expectedFailure struct {
	level slog.Level
	match func(error) bool
	// outer is the hint ctx already carried; a nested hint adds to it.
	outer *expectedFailure
}

// WithExpectedFailure lets a caller that handles some service failures as an
// expected, recoverable outcome (for example ones it will retry) lower the
// level of the matching service_failure records logged under ctx. match
// receives the service failure as ServiceFailure returns it, so
// ServiceDetails and errors.Is/As work on it; a failure match rejects keeps
// its own level, so a deterministic denial the caller will not retry stays
// ERROR. A nil match accepts every failure. The hint adds to any hint ctx
// already carries, never replacing it: a failure is lowered to the lowest
// level among the hints that match it. The hint never raises a level (an
// authoritative not-found stays at most DEBUG), and a lowered record carries
// expected_failure=true. Callers set it only for attempts they will retry, so
// a final failure stays ERROR.
func WithExpectedFailure(ctx context.Context, level slog.Level, match func(error) bool) context.Context {
	hint := &expectedFailure{level: level, match: match}
	if outer, ok := ctx.Value(expectedFailureKey{}).(*expectedFailure); ok {
		hint.outer = outer
	}
	return context.WithValue(ctx, expectedFailureKey{}, hint)
}

// WithExpectedFailureLevel is WithExpectedFailure for a caller that retries
// every service failure.
func WithExpectedFailureLevel(ctx context.Context, level slog.Level) context.Context {
	return WithExpectedFailure(ctx, level, nil)
}

// expectedLevel is the lowest level below level that a hint in ctx assigns
// to failure.
func expectedLevel(ctx context.Context, failure error, level slog.Level) (slog.Level, bool) {
	hint, _ := ctx.Value(expectedFailureKey{}).(*expectedFailure)
	lowered := false
	for ; hint != nil; hint = hint.outer {
		if hint.level < level && (hint.match == nil || hint.match(failure)) {
			level, lowered = hint.level, true
		}
	}
	return level, lowered
}

// retried runs an S3 operation under retry.DoAttempts. A service failure of
// an attempt Do will repeat (a non-final attempt whose failure transient
// matches while ctx is live) is expected, so its service_failure record is
// DEBUG with expected_failure=true instead of an ERROR for an operation that
// may still succeed. The final attempt runs under the caller's ctx
// unchanged, so it keeps any hint the caller set and otherwise stays ERROR.
// A valid object key is added as "key" to retry's own records
// (operation_failed, operation_recovered) only; run still receives ctx.
func retried(ctx context.Context, operation, key string, run func(context.Context) error, transient func(error) bool) error {
	logged := ctx
	if validObjectKey(key) == nil {
		logged = logctx.With(ctx, "key", key)
	}
	return retry.DoAttempts(logged, operation, func(final bool) error {
		if final {
			return run(ctx)
		}
		return run(WithExpectedFailure(ctx, slog.LevelDebug, func(err error) bool {
			return ctx.Err() == nil && transient(err)
		}))
	}, transient)
}

// ServiceFailure exposes only allowlisted SDK metadata at a trusted boundary
// and logs it as service_failure with ctx, so the record carries the caller's
// correlation attributes (see internal/logctx). It is also used by reporting,
// whose reads do not pass through the S3 Store.
func ServiceFailure(ctx context.Context, service, operation, key string, err error) error {
	// AWS transport/retry cancellation replaces a custom context cause with
	// ctx.Err(). Retain that cause at the failed operation boundary, before
	// later evidence/timing cleanup can expire an otherwise-live context.
	if ctx.Err() != nil &&
		errors.Is(err, ctx.Err()) && context.Cause(ctx) != ctx.Err() {
		err = errors.Join(err, context.Cause(ctx))
	}
	failure := newServiceFailure(service, operation, key, err)
	failure.summary = transportSummary(ctx)
	d := failure.diagnostic
	level := slog.LevelError
	if IsNotFound(err) {
		level = slog.LevelDebug
	}
	attrs := []any{"key", key, d.LogAttr(), "error_types", failure.causes}
	attrs = append(attrs, transportAttrs(ctx)...)
	if lowered, ok := expectedLevel(ctx, failure, level); ok {
		level = lowered
		attrs = append(attrs, "expected_failure", true)
	}
	slog.Log(ctx, level, "service_failure", attrs...)
	return failure
}

// newServiceFailure builds the allowlisted diagnosis without logging it, for
// outcomes the caller handles as normal control flow (a conditional conflict).
func newServiceFailure(service, operation, key string, err error) *storageError {
	// err can join several failures, such as a launch and the save of its
	// outcome. Each field is the first in the whole tree; logctx.CauseOf would
	// keep only one failure's fields and transport.
	code, request, transport := "unavailable", "unavailable", "service"
	status := 0
	var api smithy.APIError
	if errors.As(err, &api) {
		code = safeServiceToken(api.ErrorCode())
	}
	var id interface{ ServiceRequestID() string }
	if errors.As(err, &id) {
		request = safeServiceToken(id.ServiceRequestID())
	}
	var httpStatus interface{ HTTPStatusCode() int }
	if errors.As(err, &httpStatus) {
		status = httpStatus.HTTPStatusCode()
	}
	if errors.Is(err, context.Canceled) {
		transport = "cancelled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		transport = "timeout"
	}
	if transport == "service" {
		var dns *net.DNSError
		var network net.Error
		switch {
		case errors.As(err, &dns):
			transport = "dns"
		case errors.Is(err, syscall.ECONNRESET):
			transport = "connection_reset"
		case errors.Is(err, syscall.ECONNREFUSED):
			transport = "connection_refused"
		case errors.Is(err, syscall.EPIPE):
			transport = "broken_pipe"
		case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
			transport = "network_unreachable"
		case errors.As(err, &network) && network.Timeout():
			transport = "timeout"
		}
	}
	causes := logctx.CauseTypes(err)
	message := fmt.Sprintf("%s %s %s failed: code=%s http_status=%d request_id=%s transport=%s cause_types=%s", service, operation, key, code, status, request, transport, strings.Join(causes, ","))
	return &storageError{message: message, cause: err, causes: causes, diagnostic: ServiceDiagnostic{
		Service: service, Operation: operation, Code: code, HTTPStatus: status,
		RequestID: request, Transport: transport,
	}}
}

// contextFailure reports a read that ended because ctx expired as a storage
// timeout (or cancellation) with its service metadata, while errors.Is still
// matches the context error. err is the operation's failure, if any.
func contextFailure(ctx context.Context, operation, key string, err error) error {
	ctxErr := ctx.Err()
	if _, ok := ServiceDetails(err); ok && errors.Is(err, ctxErr) {
		return err
	}
	cause := ctxErr
	if err != nil && !errors.Is(err, ctxErr) {
		cause = errors.Join(ctxErr, err)
	}
	return storageFailure(ctx, operation, key, cause)
}

// ServiceDiagnostic is the allowlisted portion of an SDK/service failure.
type ServiceDiagnostic struct {
	Service    string `json:"service"`
	Operation  string `json:"operation"`
	Code       string `json:"code"`
	HTTPStatus int    `json:"http_status"`
	RequestID  string `json:"request_id"`
	Transport  string `json:"transport"`
}

// LogAttr presents the stored service diagnosis as the shared cause fields.
// A value stored as the "unavailable" placeholder, or that fails its screen
// (logctx.Name for the service and operation, logctx.Token for the rest), is
// left out, so a field is absent when the dependency did not supply it. The
// stored diagnosis keeps its placeholders.
func (d ServiceDiagnostic) LogAttr() slog.Attr {
	known := func(screen func(string) string, value string) string {
		if value = screen(value); value == "unavailable" {
			return ""
		}
		return value
	}
	return (logctx.Cause{
		AWSService: known(logctx.Name, d.Service), AWSOperation: known(logctx.Name, d.Operation), ErrorCode: known(logctx.Token, d.Code),
		HTTPStatus: d.HTTPStatus, ServiceRequestID: known(logctx.Token, d.RequestID), Transport: known(logctx.Token, d.Transport),
	}).Attr()
}

type storageError struct {
	message    string
	cause      error
	causes     []string
	diagnostic ServiceDiagnostic
	summary    slog.Attr
}

func (e *storageError) Error() string     { return e.message }
func (e *storageError) Unwrap() error     { return e.cause }
func (e *storageError) Service() string   { return e.diagnostic.Service }
func (e *storageError) Operation() string { return e.diagnostic.Operation }

// ServiceMessage returns the allowlisted storage/service diagnosis when err is
// a ServiceFailure. Stage JSON can retain that line without copying SDK text.
func ServiceMessage(err error) (string, bool) {
	var e *storageError
	if errors.As(err, &e) && e != nil && e.message != "" {
		return e.message, true
	}
	return "", false
}

// ServiceDetails returns safe structured SDK metadata without exposing the
// underlying SDK error message or response payload.
func ServiceDetails(err error) (ServiceDiagnostic, bool) {
	var e *storageError
	if errors.As(err, &e) && e != nil {
		return e.diagnostic, true
	}
	return ServiceDiagnostic{}, false
}

// ServiceTransportSummary returns the S3 request summary of a service
// failure, for callers that log the outcome at their own boundary: elapsed
// time, last phase, requests written, connection reuse and deadline cause.
func ServiceTransportSummary(err error) slog.Attr {
	var e *storageError
	if errors.As(err, &e) && e != nil {
		return e.summary
	}
	return slog.Attr{}
}

// IsNotFound reports only an authoritative S3 not-found response. In
// particular, AccessDenied is never treated as evidence that an object is absent.
func IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	var api smithy.APIError
	if errors.As(err, &api) && (api.ErrorCode() == "NoSuchKey" || api.ErrorCode() == "NotFound" || api.ErrorCode() == "NoSuchObject") {
		return true
	}
	var httpStatus interface{ HTTPStatusCode() int }
	return errors.As(err, &httpStatus) && httpStatus.HTTPStatusCode() == 404
}

// ProbeExists runs the store's exact-key listing probe when it has one, so a
// caller that expects absence on its normal path can check before reading and
// avoid logging a 403 read failure for an object that simply does not exist.
// probed is false when the store has no probe; the caller then reads and uses
// Absent. A probe error is returned: denial is never evidence of absence.
func ProbeExists(ctx context.Context, store Store, bucket, key string) (found, probed bool, err error) {
	probe, ok := store.(ExistenceProber)
	if !ok {
		return false, false, nil
	}
	found, err = probe.ExactObjectExists(ctx, bucket, key)
	return found, true, err
}

// ReadOptional reads key, or reports found=false without an error when it does
// not exist: the listing probe did not find it or, in a store without a probe,
// the read was an authoritative not-found. Without a probe a 403 is an error.
// A read that fails after the probe found the object is always an error, with
// found=true, so a caller that accepts a concurrent deletion can resolve it
// with Absent.
func ReadOptional(ctx context.Context, store Store, bucket, key string, limit int64) (body []byte, found bool, err error) {
	found, probed, err := ProbeExists(ctx, store, bucket, key)
	if err != nil || probed && !found {
		return nil, false, err
	}
	var buf bytes.Buffer
	if _, _, err := store.GetExact(ctx, bucket, key, &buf, limit); err != nil {
		if !probed && IsNotFound(err) {
			return nil, false, nil
		}
		return nil, found, err
	}
	return buf.Bytes(), true, nil
}

// Absent reports whether readErr, returned by reading key, means the object
// does not exist. An S3 not-found is authoritative. When s3:ListBucket is
// conditioned on s3:prefix, S3 answers a read of an absent key with 403, so a
// 403 is resolved by the store's exact-key listing probe when it has one. A
// failed probe is returned as an error: denial is never evidence of absence.
// Without a probe, a 403 is not absence.
func Absent(ctx context.Context, store Store, bucket, key string, readErr error) (bool, error) {
	if readErr == nil {
		return false, nil
	}
	if IsNotFound(readErr) {
		return true, nil
	}
	var status interface{ HTTPStatusCode() int }
	if !errors.As(readErr, &status) || status.HTTPStatusCode() != 403 {
		return false, nil
	}
	found, probed, err := ProbeExists(ctx, store, bucket, key)
	if !probed || err != nil {
		return false, err
	}
	return !found, nil
}

func safeServiceToken(s string) string {
	if len(s) == 0 || len(s) > 128 || strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_-:/+", r))
	}) >= 0 {
		return "unavailable"
	}
	return s
}
