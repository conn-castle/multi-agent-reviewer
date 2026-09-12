package artifacts

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"

	"github.com/aws/smithy-go"
)

// Store errors expose service codes and request identities, never service error
// messages (which can echo credentials or payloads). Log at the boundary so a
// later stage wrapper or the failing evidence store cannot erase the diagnosis.
func storageFailure(operation, key string, err error) error {
	return ServiceFailure("S3", operation, key, err)
}

// ServiceFailure exposes only allowlisted SDK metadata at a trusted boundary.
// It is also used by reporting, whose reads do not pass through the S3 Store.
func ServiceFailure(service, operation, key string, err error) error {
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
	var dns *net.DNSError
	var network net.Error
	if errors.As(err, &dns) {
		transport = "dns"
	} else if errors.As(err, &network) && network.Timeout() {
		transport = "timeout"
	}
	var causes []string
	for cause := err; cause != nil && len(causes) < 8; cause = errors.Unwrap(cause) {
		causes = append(causes, fmt.Sprintf("%T", cause))
	}
	message := fmt.Sprintf("%s %s %s failed: code=%s http_status=%d request_id=%s transport=%s cause_types=%s", service, operation, key, code, status, request, transport, strings.Join(causes, ","))
	log.Print(message)
	return &storageError{message: message, cause: err, diagnostic: ServiceDiagnostic{
		Service: service, Operation: operation, Code: code, HTTPStatus: status,
		RequestID: request, Transport: transport,
	}}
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

type storageError struct {
	message    string
	cause      error
	diagnostic ServiceDiagnostic
}

func (e *storageError) Error() string { return e.message }
func (e *storageError) Unwrap() error { return e.cause }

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
func safeServiceToken(s string) string {
	if len(s) == 0 || len(s) > 128 || strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_-:/+", r))
	}) >= 0 {
		return "unavailable"
	}
	return s
}
