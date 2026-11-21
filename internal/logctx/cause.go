package logctx

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"regexp"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/credential"
)

// Cause describes a failure without copying dependency error messages.
type Cause struct {
	ErrorTypes       []string
	Detail           string
	AWSService       string
	AWSOperation     string
	ErrorCode        string
	HTTPStatus       int
	ServiceRequestID string
	Transport        string
	SQLState         string
	Errno            string
}

var (
	tokenPattern    = regexp.MustCompile(`^[A-Za-z0-9_.:/+\-]{1,128}$`)
	namePattern     = regexp.MustCompile(`^[A-Z0-9][A-Za-z0-9_.:/+\-]*(?: [A-Z0-9][A-Za-z0-9_.:/+\-]*){1,3}$`)
	sqlStatePattern = regexp.MustCompile(`^[A-Z0-9]{5}$`)
)

// Token is the screen for a code or request identifier from a remote party
// before it is written to a log field. It admits a short identifier-shaped
// value that is not credential-shaped (credential.Contains) and returns an
// empty string for anything else.
func Token(value string) string {
	if tokenPattern.MatchString(value) && !credential.Contains([]byte(value)) {
		return value
	}
	return ""
}

// Name admits an AWS service or operation name and returns an empty string for
// arbitrary text. A name is a Token, or two to four Token-shaped words joined
// by single spaces, each beginning with an uppercase letter or digit, such as
// "Secrets Manager" or "ECR Public". It is at most 128 bytes and is not
// credential-shaped.
func Name(value string) string {
	if Token(value) != "" || len(value) <= 128 && namePattern.MatchString(value) && !credential.Contains([]byte(value)) {
		return value
	}
	return ""
}

// CauseOf describes err without copying dependency text. Detail is
// authoredDetail: on each branch of err's tree, the logMessage of the first
// error that has one, within a byte limit that can leave out later messages. The other fields follow these rules:
//
//   - A value counts only once it passes its screen: Name for the service and
//     operation, Token for the code and request ID, 100-599 for the HTTP
//     status, the five-character pattern for SQLSTATE and a non-zero errno.
//     A rejected value is absent, and the search for that field continues.
//   - An error with exactly one cause, including a join with one non-nil
//     error, continues the same failure. A join with several is a split.
//   - The dependency failure is the first failure, in depth-first order, with
//     at least one identity value (service, operation, code, request ID or
//     HTTP status). Below a split, each joined error is tried in order, and
//     the errors above the split form the failure only when no joined error
//     has one. The identity fields all come from that failure, each from the
//     first error in it that supplies the field; a missing field is never
//     filled from another failure.
//   - Any error in err's tree that matches context.DeadlineExceeded
//     ("timeout") or context.Canceled ("cancelled") under errors.Is names the
//     transport first. That includes MAR's own context expiry or cancellation
//     and any dependency error that reports either sentinel. Otherwise the
//     transport is the first of dns, connection_reset, connection_refused,
//     broken_pipe, network_unreachable and timeout that any error in the
//     dependency failure asserts, or "service" when none does. Without a
//     dependency failure, the whole tree is searched.
//   - SQLSTATE and errno come from the dependency failure, and otherwise from
//     the first error in the tree that supplies them.
func CauseOf(err error) Cause {
	if err == nil {
		return Cause{}
	}
	tree := errorsIn(err)
	c := Cause{ErrorTypes: CauseTypes(err), Detail: authoredDetail(err)}
	failure, found := dependencyFailure(err)
	scope := tree
	if found {
		c.identify(failure)
		scope = failure
	}
	if c.SQLState = first(scope, sqlState); c.SQLState == "" {
		c.SQLState = first(tree, sqlState)
	}
	if c.Errno = first(scope, errnoOf); c.Errno == "" {
		c.Errno = first(tree, errnoOf)
	}
	switch {
	case anyIs(tree, context.DeadlineExceeded):
		c.Transport = "timeout"
	case anyIs(tree, context.Canceled):
		c.Transport = "cancelled"
	default:
		c.Transport = networkTransport(scope)
		if c.Transport == "" && found {
			c.Transport = "service"
		}
	}
	return c
}

// dependencyFailure returns the errors of the first failure in err's tree
// that has an identity value, as CauseOf describes.
func dependencyFailure(err error) ([]error, bool) {
	var failure []error
	for err != nil {
		failure = append(failure, err)
		causes := causesOf(err)
		if len(causes) == 1 {
			err = causes[0]
			continue
		}
		for _, cause := range causes {
			if joined, ok := dependencyFailure(cause); ok {
				return joined, true
			}
		}
		break
	}
	var c Cause
	return failure, c.identify(failure)
}

// identify sets c's identity fields from failure and reports whether any is
// present.
func (c *Cause) identify(failure []error) bool {
	c.AWSService = first(failure, func(err error) string {
		if operation, ok := as[operationError](err); ok {
			return Name(operation.Service())
		}
		return ""
	})
	c.AWSOperation = first(failure, func(err error) string {
		if operation, ok := as[operationError](err); ok {
			return Name(operation.Operation())
		}
		return ""
	})
	c.ErrorCode = first(failure, func(err error) string {
		if api, ok := as[smithy.APIError](err); ok {
			return Token(api.ErrorCode())
		}
		return ""
	})
	c.ServiceRequestID = first(failure, func(err error) string {
		if id, ok := as[interface{ ServiceRequestID() string }](err); ok {
			return Token(id.ServiceRequestID())
		}
		return ""
	})
	c.HTTPStatus = first(failure, func(err error) int {
		if status, ok := as[interface{ HTTPStatusCode() int }](err); ok && status.HTTPStatusCode() >= 100 && status.HTTPStatusCode() <= 599 {
			return status.HTTPStatusCode()
		}
		return 0
	})
	return c.AWSService != "" || c.AWSOperation != "" || c.ErrorCode != "" || c.ServiceRequestID != "" || c.HTTPStatus != 0
}

// Both the SDK operation error and MAR's storage wrapper expose these.
type operationError interface {
	Service() string
	Operation() string
}

func sqlState(err error) string {
	if sql, ok := as[interface{ SQLState() string }](err); ok && sqlStatePattern.MatchString(sql.SQLState()) {
		return sql.SQLState()
	}
	return ""
}

func errnoOf(err error) string {
	if errno, ok := as[syscall.Errno](err); ok && errno != 0 {
		return errno.Error()
	}
	return ""
}

// networkTransport names the first transport category that any error in
// scope asserts.
func networkTransport(scope []error) string {
	switch {
	case anyOf(scope, func(err error) bool { _, ok := as[*net.DNSError](err); return ok }):
		return "dns"
	case anyIs(scope, syscall.ECONNRESET):
		return "connection_reset"
	case anyIs(scope, syscall.ECONNREFUSED):
		return "connection_refused"
	case anyIs(scope, syscall.EPIPE):
		return "broken_pipe"
	case anyIs(scope, syscall.ENETUNREACH), anyIs(scope, syscall.EHOSTUNREACH):
		return "network_unreachable"
	case anyOf(scope, func(err error) bool { network, ok := as[net.Error](err); return ok && network.Timeout() }):
		return "timeout"
	default:
		return ""
	}
}

// as matches err alone to T, as errors.As matches each error: by type or by
// err's As method. It never follows err's causes.
func as[T any](err error) (T, bool) {
	if value, ok := err.(T); ok {
		return value, true
	}
	var value T
	if matcher, ok := err.(interface{ As(any) bool }); ok && matcher.As(&value) {
		return value, true
	}
	return value, false
}

// anyIs reports whether an error in scope, matched alone as errors.Is matches
// each error, is target. Every target is comparable.
func anyIs(scope []error, target error) bool {
	return anyOf(scope, func(err error) bool {
		matcher, ok := err.(interface{ Is(error) bool })
		return err == target || ok && matcher.Is(target)
	})
}

func anyOf(scope []error, match func(error) bool) bool {
	for _, err := range scope {
		if match(err) {
			return true
		}
	}
	return false
}

// first returns the first non-zero value that value reports for an error in
// scope.
func first[T comparable](scope []error, value func(error) T) T {
	var zero T
	for _, err := range scope {
		if v := value(err); v != zero {
			return v
		}
	}
	return zero
}

// causesOf returns err's non-nil direct causes.
func causesOf(err error) []error {
	var causes []error
	switch u := err.(type) {
	case interface{ Unwrap() []error }:
		for _, cause := range u.Unwrap() {
			if cause != nil {
				causes = append(causes, cause)
			}
		}
	case interface{ Unwrap() error }:
		if cause := u.Unwrap(); cause != nil {
			causes = append(causes, cause)
		}
	}
	return causes
}

// errorsIn returns every error in err's tree in depth-first order.
func errorsIn(err error) []error {
	if err == nil {
		return nil
	}
	all := []error{err}
	for _, cause := range causesOf(err) {
		all = append(all, errorsIn(cause)...)
	}
	return all
}

const maxDetailBytes = 2048

// logMessage is err's explanation for a log record: LogDetail() when err
// gives a log rendering of its own, otherwise Error() of a MAR-authored
// failure (one with an AuthoredFailure method).
func logMessage(err error) (string, bool) {
	if logged, ok := err.(interface{ LogDetail() string }); ok {
		return logged.LogDetail(), true
	}
	if authored, ok := err.(interface {
		error
		AuthoredFailure()
	}); ok {
		return authored.Error(), true
	}
	return "", false
}

// authoredDetail joins, with "; ", the logMessage of errors in err's tree in
// depth-first order, so a failure joined after another keeps its diagnosis. On
// each branch the walk stops at the first error with a logMessage: it speaks
// for its own cause chain, so a message below it is not reported. A message
// that an earlier one already contains is skipped, and so is a message that
// contains a credential form (credential.Contains).
// The result is at most maxDetailBytes: a single first message is cut at a
// character boundary, and a later message that would not fit is left out.
func authoredDetail(err error) string {
	var detail string
	var walk func(error)
	walk = func(err error) {
		for err != nil {
			if message, ok := logMessage(err); ok {
				switch {
				case credential.Contains([]byte(message)):
				case detail == "":
					detail = truncate(message, maxDetailBytes)
				case message != "" && !strings.Contains(detail, message) && len(detail)+len("; ")+len(message) <= maxDetailBytes:
					detail += "; " + message
				}
				return
			}
			switch u := err.(type) {
			case interface{ Unwrap() []error }:
				for _, child := range u.Unwrap() {
					walk(child)
				}
				return
			case interface{ Unwrap() error }:
				err = u.Unwrap()
			default:
				return
			}
		}
	}
	walk(err)
	return detail
}

func truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	end := limit
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

// CauseTypes names at most eight dynamic types, including joined causes, in
// depth-first order.
func CauseTypes(err error) []string {
	var types []string
	for _, e := range errorsIn(err) {
		if len(types) == 8 {
			break
		}
		types = append(types, fmt.Sprintf("%T", e))
	}
	return types
}

// Attr returns an inline group containing the available cause fields.
func (c Cause) Attr() slog.Attr {
	var attrs []slog.Attr
	if len(c.ErrorTypes) > 0 {
		attrs = append(attrs, slog.Any("error_types", c.ErrorTypes))
	}
	for _, field := range []struct{ name, value string }{
		{"detail", c.Detail},
		{"aws_service", c.AWSService},
		{"aws_operation", c.AWSOperation},
		{"error_code", c.ErrorCode},
		{"service_request_id", c.ServiceRequestID},
		{"transport", c.Transport},
		{"sqlstate", c.SQLState},
		{"errno", c.Errno},
	} {
		if field.value != "" {
			attrs = append(attrs, slog.String(field.name, field.value))
		}
	}
	if c.HTTPStatus != 0 {
		attrs = append(attrs, slog.Int("service_http_status", c.HTTPStatus))
	}
	return slog.Attr{Value: slog.GroupValue(attrs...)}
}
