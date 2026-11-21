package logctx_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/jackc/pgx/v5/pgconn"
)

type privateError struct{}

func (privateError) Error() string        { panic("PRIVATE: Error must not be called") }
func (privateError) LogValue() slog.Value { panic("PRIVATE: LogValue must not be called") }

type errorValuer struct{}

func (errorValuer) LogValue() slog.Value { return slog.AnyValue(privateError{}) }

func TestWriterUsesErrorTypesForAttributes(t *testing.T) {
	var out bytes.Buffer
	logger := logctx.New(&out, "test").With("bound", privateError{})
	ctx := logctx.With(context.Background(), "on_context", privateError{})
	logger.WithGroup("group").WarnContext(ctx, "event",
		"direct", privateError{}, "resolved", errorValuer{},
		slog.Group("nested", "nested_error", privateError{}))
	line := logctxtest.Lines(t, out.Bytes())[0]
	group, _ := line["group"].(map[string]any)
	nested, _ := group["nested"].(map[string]any)
	for _, got := range []any{line["bound"], line["on_context"], group["direct"], group["resolved"], nested["nested_error"]} {
		if got != "logctx_test.privateError" || strings.Contains(out.String(), "PRIVATE") {
			t.Fatalf("error attribute exposed text or lost type: %s", out.String())
		}
	}
}

func TestCauseOfOnlyRendersAuthoredText(t *testing.T) {
	remote := &smithy.GenericAPIError{Code: "PRIVATE CODE", Message: "PRIVATE AWS message"}
	chain := errors.Join(fmt.Errorf("PRIVATE wrapper: %w", remote), privateError{}, errors.New("PRIVATE joined leaf"))
	cause := logctx.CauseOf(chain)
	if cause.Detail != "" || cause.ErrorCode != "" || !reflect.DeepEqual(cause.ErrorTypes, []string{
		"*errors.joinError", "*fmt.wrapError", "*smithy.GenericAPIError", "logctx_test.privateError", "*errors.errorString",
	}) {
		t.Fatalf("unexpected cause: %+v", cause)
	}
	var buf bytes.Buffer
	logctx.New(&buf, "test").Warn("event", cause.Attr())
	if strings.Contains(buf.String(), "PRIVATE") {
		t.Fatalf("private error text leaked: %s", buf.String())
	}
	outer := strings.Repeat("a", 2047) + "é" + strings.Repeat("a", 3)
	err := errors.Join(chain, failure.Wrap(outer, failure.New("inner detail")))
	cause = logctx.CauseOf(err)
	if !utf8.ValidString(cause.Detail) || cause.Detail != outer[:2047] || len(cause.ErrorTypes) != 8 {
		t.Fatalf("unexpected detail byte length or type chain: %d %v", len(cause.Detail), cause.ErrorTypes)
	}
}

func TestCauseOfRealAWSResponse(t *testing.T) {
	for _, tc := range []struct{ name, code, id, wantCode, wantID string }{
		{"identifiers", "AccessDenied", "req-123", "AccessDenied", "req-123"},
		{"arbitrary text", "PRIVATE CODE", "PRIVATE REQUEST ID", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/test-bucket/test-key" {
					t.Errorf("unexpected S3 request: %s %s", r.Method, r.URL.Path)
				}
				w.Header().Set("x-amz-request-id", tc.id)
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprintf(w, "<Error><Code>%s</Code><Message>PRIVATE AWS MESSAGE</Message></Error>", tc.code)
			}))
			defer server.Close()
			client := s3.New(s3.Options{
				Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test-key", "test-secret", ""),
				BaseEndpoint: aws.String(server.URL), UsePathStyle: true, RetryMaxAttempts: 1,
			})
			_, err := client.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("test-bucket"), Key: aws.String("test-key")})
			c := logctx.CauseOf(err)
			if c.AWSService != "S3" || c.AWSOperation != "GetObject" || c.HTTPStatus != 403 || c.ErrorCode != tc.wantCode ||
				c.ServiceRequestID != tc.wantID || c.Detail != "" || c.Transport != "service" {
				t.Fatalf("wrong AWS cause: %+v (error type %T)", c, err)
			}
			var out bytes.Buffer
			logctx.New(&out, "test").Warn("event", c.Attr())
			line := logctxtest.Lines(t, out.Bytes())[0]
			if line["aws_service"] != "S3" || line["aws_operation"] != "GetObject" || line["service_http_status"] != float64(403) ||
				strings.Contains(out.String(), "PRIVATE") || (tc.wantID == "" && (line["service_request_id"] != nil || line["error_code"] != nil)) {
				t.Fatalf("wrong AWS cause log: %s", &out)
			}
		})
	}
}

func TestCauseOfDatabaseGitHubAndOperatingSystemErrors(t *testing.T) {
	pg := logctx.CauseOf(&pgconn.PgError{Code: "28P01", Message: "PRIVATE SERVER MESSAGE"})
	if pg.SQLState != "28P01" || pg.Detail != "" {
		t.Fatalf("wrong database cause: %+v", pg)
	}
	path := logctx.CauseOf(&os.PathError{Op: "write", Path: "PRIVATE PATH", Err: syscall.ENOSPC})
	if path.Errno != "no space left on device" || path.Detail != "" {
		t.Fatalf("wrong path cause: %+v", path)
	}
	if c := logctx.CauseOf(errors.Join(io.ErrUnexpectedEOF, context.DeadlineExceeded)); c.Transport != "timeout" {
		t.Fatalf("wrong deadline cause: %+v", c)
	}
	err := githubcli.HTTPFailure("GET", "repos/acme/widget", 403, http.Header{"X-Github-Request-Id": {"req-123"}}, []byte(`{"message":"PRIVATE GITHUB MESSAGE"}`), nil)
	if c := logctx.CauseOf(err); !strings.Contains(c.Detail, "GitHub GET repos/acme/widget:") ||
		!strings.Contains(c.Detail, "request_id=req-123") || strings.Contains(c.Detail, "PRIVATE") {
		t.Fatalf("wrong GitHub cause: %+v", c)
	}
}

type panickingValuer struct{}

func (panickingValuer) LogValue() slog.Value { panic("PRIVATE: LogValue panicked") }

type endlessValuer struct{}

func (endlessValuer) LogValue() slog.Value { return slog.AnyValue(endlessValuer{}) }

func TestWriterScreensErrorsFromLogValuerResolution(t *testing.T) {
	var out bytes.Buffer
	logctx.New(&out, "test").Warn("event", "panicked", panickingValuer{}, "endless", endlessValuer{})
	line := logctxtest.Lines(t, out.Bytes())[0]
	for _, key := range []string{"panicked", "endless"} {
		if got, _ := line[key].(string); !strings.HasPrefix(got, "*") || strings.Contains(got, " ") {
			t.Fatalf("%s resolution error was not written as its type: %s", key, out.String())
		}
	}
	if strings.Contains(out.String(), "PRIVATE") || strings.Contains(out.String(), "LogValue") {
		t.Fatalf("resolution error text leaked: %s", out.String())
	}
}

func TestCauseOfKeepsEveryJoinedAuthoredDiagnosis(t *testing.T) {
	mint := failure.Wrap("GitHub App token could not be minted", errors.New("PRIVATE mint cause"))
	request := githubcli.HTTPFailure("POST", "/app/installations/1/access_tokens", 403,
		http.Header{"X-Github-Request-Id": {"ABCD:1234"}}, []byte(`{"message":"PRIVATE response"}`), nil)
	err := fmt.Errorf("PRIVATE wrapper: %w", errors.Join(mint, errors.New("PRIVATE leaf"), request, failure.New("GitHub App token could not be minted")))
	detail := logctx.CauseOf(err).Detail
	if !strings.HasPrefix(detail, "GitHub App token could not be minted; GitHub POST /app/installations/1/access_tokens: ") ||
		!strings.Contains(detail, "http_status=403") || !strings.Contains(detail, "request_id=ABCD:1234") ||
		strings.Count(detail, "could not be minted") != 1 || strings.Contains(detail, "PRIVATE") {
		t.Fatalf("joined diagnosis lost or leaked: %q", detail)
	}
	long := failure.New(strings.Repeat("b", 2040))
	if detail := logctx.CauseOf(errors.Join(long, failure.New("does not fit"))).Detail; detail != long.Error() {
		t.Fatalf("later message exceeded the bound: %d bytes", len(detail))
	}
}

type namedOperationError struct{ service, operation string }

func (namedOperationError) Error() string       { return "PRIVATE operation error" }
func (e namedOperationError) Service() string   { return e.service }
func (e namedOperationError) Operation() string { return e.operation }

// PR #180 review: service and operation names reach a line only when they
// are shaped like identifiers. AWS names such as "Secrets Manager" contain
// single spaces; free text does not pass.
func TestCauseOfScreensServiceAndOperationNames(t *testing.T) {
	for _, name := range []string{"S3", "Secrets Manager", "ECR Public", "SSO OIDC"} {
		cause := logctx.CauseOf(namedOperationError{service: name, operation: "GetObject"})
		if cause.AWSService != name || cause.AWSOperation != "GetObject" {
			t.Fatalf("identifier name %q was dropped: %+v", name, cause)
		}
	}
	for _, text := range []string{"PRIVATE service text", "PRIVATE\\noperation", "Secrets  Manager", " Secrets Manager", "Secrets Manager ", "Drop Every Table Right Now", "unavailable once more"} {
		cause := logctx.CauseOf(namedOperationError{service: text, operation: text})
		if cause.AWSService != "" || cause.AWSOperation != "" {
			t.Fatalf("free text %q admitted as a name: %+v", text, cause)
		}
	}
}

type readResponse struct{ api error }

func (e readResponse) Error() string            { return "PRIVATE read response" }
func (e readResponse) Unwrap() error            { return e.api }
func (e readResponse) HTTPStatusCode() int      { return 403 }
func (e readResponse) ServiceRequestID() string { return "read-request" }

// PR #180 review: a write failure joined with the read that checked it keeps
// its own dependency fields. The read's code, status and request ID never
// appear beside the write's operation.
func TestCauseOfTakesDependencyFieldsFromOneFailure(t *testing.T) {
	write := &smithy.OperationError{ServiceID: "S3", OperationName: "PutObject", Err: syscall.ECONNRESET}
	read := &smithy.OperationError{ServiceID: "S3", OperationName: "ListObjectsV2", Err: readResponse{api: &smithy.GenericAPIError{Code: "AccessDenied"}}}
	err := failure.Wrap("status queue claim acquisition unconfirmed; no report started", errors.Join(write, read))
	cause := logctx.CauseOf(err)
	if cause.AWSService != "S3" || cause.AWSOperation != "PutObject" || cause.Transport != "connection_reset" || cause.Errno == "" {
		t.Fatalf("write failure lost its fields: %+v", cause)
	}
	if cause.ErrorCode != "" || cause.HTTPStatus != 0 || cause.ServiceRequestID != "" {
		t.Fatalf("read failure lent fields to the write: %+v", cause)
	}
	if cause.Detail != "status queue claim acquisition unconfirmed; no report started" {
		t.Fatalf("detail = %q", cause.Detail)
	}

	// A first branch without dependency fields gives way to the next one, whose
	// fields all come from that one failure.
	cause = logctx.CauseOf(errors.Join(failure.New("claim write was not attempted"), read))
	if cause.AWSOperation != "ListObjectsV2" || cause.ErrorCode != "AccessDenied" || cause.HTTPStatus != 403 ||
		cause.ServiceRequestID != "read-request" || cause.Transport != "service" || cause.Errno != "" {
		t.Fatalf("read failure fields were not kept together: %+v", cause)
	}
}

type storageWrapper struct{ err error }

func (e storageWrapper) Error() string     { return "PRIVATE storage wrapper" }
func (e storageWrapper) Unwrap() error     { return e.err }
func (e storageWrapper) Service() string   { return "S3" }
func (e storageWrapper) Operation() string { return "GetObject" }

// PR #180 review: a context expiry never displaces a joined dependency
// error's identity, and it names the transport only when that error names
// none. A wrapper above a join describes every joined error.
func TestCauseOfKeepsTheDependencyIdentityBesideAContextExpiry(t *testing.T) {
	read := &smithy.OperationError{ServiceID: "S3", OperationName: "GetObject", Err: readResponse{api: &smithy.GenericAPIError{Code: "SlowDown"}}}
	for name, err := range map[string]error{
		"expiry joined first":   errors.Join(context.DeadlineExceeded, read),
		"expiry joined second":  errors.Join(read, context.DeadlineExceeded),
		"wrapper above a join":  storageWrapper{err: errors.Join(context.DeadlineExceeded, read)},
		"authored above a join": failure.Wrap("read did not finish", errors.Join(context.DeadlineExceeded, read)),
	} {
		cause := logctx.CauseOf(err)
		if cause.AWSService != "S3" || cause.AWSOperation != "GetObject" || cause.ErrorCode != "SlowDown" ||
			cause.HTTPStatus != 403 || cause.ServiceRequestID != "read-request" || cause.Transport != "timeout" {
			t.Fatalf("%s: %+v", name, cause)
		}
	}
	// MAR's own expiry describes the whole operation, as it did before the
	// one-failure rule; the dependency still supplies the identity.
	reset := &smithy.OperationError{ServiceID: "S3", OperationName: "PutObject", Err: syscall.ECONNRESET}
	if cause := logctx.CauseOf(errors.Join(context.DeadlineExceeded, reset)); cause.AWSOperation != "PutObject" || cause.Transport != "timeout" {
		t.Fatalf("expiry did not name the transport: %+v", cause)
	}
	// Without a dependency identity, the whole tree still names its facts.
	if cause := logctx.CauseOf(errors.Join(errors.New("PRIVATE"), &os.PathError{Op: "remove", Path: "/PRIVATE", Err: syscall.EACCES})); cause.Errno != syscall.EACCES.Error() || cause.Transport != "" || cause.AWSService != "" {
		t.Fatalf("identity-free facts lost: %+v", cause)
	}
}

// PR #180 review: SQLSTATE and errno name no dependency, so a joined failure
// that is not the dependency failure still supplies them; its transport does
// not.
func TestCauseOfKeepsErrnoFromAJoinedCleanupFailure(t *testing.T) {
	read := &smithy.OperationError{ServiceID: "S3", OperationName: "GetObject", Err: &smithy.GenericAPIError{Code: "AccessDenied"}}
	cleanup := &os.PathError{Op: "unlinkat", Path: "/PRIVATE", Err: syscall.ECONNRESET}
	cause := logctx.CauseOf(errors.Join(failure.Wrap("installation stopped", read), failure.Wrap("temporary storage could not be removed", cleanup)))
	if cause.AWSOperation != "GetObject" || cause.ErrorCode != "AccessDenied" || cause.Errno != syscall.ECONNRESET.Error() || cause.Transport != "service" {
		t.Fatalf("cause = %+v", cause)
	}
	if cause.Detail != "installation stopped; temporary storage could not be removed" {
		t.Fatalf("detail = %q", cause.Detail)
	}
}

// PR #180 review: an SDK operation error above a join does not lend its
// service and operation to a different joined dependency failure.
func TestCauseOfTakesIdentityFromTheJoinedFailureBelowAWrapper(t *testing.T) {
	save := &smithy.OperationError{ServiceID: "DynamoDB", OperationName: "TransactWriteItems", Err: &smithy.GenericAPIError{Code: "TransactionCanceledException"}}
	launch := &smithy.OperationError{ServiceID: "ECS", OperationName: "RunTask", Err: fmt.Errorf("PRIVATE launch outcome could not be retained: %w", errors.Join(syscall.ECONNRESET, save))}
	cause := logctx.CauseOf(launch)
	if cause.AWSService != "DynamoDB" || cause.AWSOperation != "TransactWriteItems" || cause.ErrorCode != "TransactionCanceledException" || cause.Transport != "service" {
		t.Fatalf("identity mixed across failures: %+v", cause)
	}
	// Without an identity below the join, the wrapper describes the failure.
	cause = logctx.CauseOf(&smithy.OperationError{ServiceID: "ECS", OperationName: "RunTask", Err: errors.Join(context.DeadlineExceeded, errors.New("PRIVATE"))})
	if cause.AWSService != "ECS" || cause.AWSOperation != "RunTask" || cause.Transport != "timeout" {
		t.Fatalf("wrapper identity lost: %+v", cause)
	}
}

// PR #180 review: CauseOf's rules, over the error shapes that test them. A
// value counts only once screened, a join with one error is no split, the
// dependency failure is the first with an admissible identity value and is
// never filled from another, a property any error asserts holds, and MAR's
// context expiry names the transport first.
func TestCauseOfRules(t *testing.T) {
	read := func() error {
		return &smithy.OperationError{ServiceID: "S3", OperationName: "ListObjectsV2", Err: readResponse{api: &smithy.GenericAPIError{Code: "AccessDenied"}}}
	}
	write := func() error {
		return &smithy.OperationError{ServiceID: "S3", OperationName: "PutObject", Err: syscall.ECONNRESET}
	}
	readCause := logctx.Cause{AWSService: "S3", AWSOperation: "ListObjectsV2", ErrorCode: "AccessDenied", HTTPStatus: 403, ServiceRequestID: "read-request", Transport: "service"}
	writeCause := logctx.Cause{AWSService: "S3", AWSOperation: "PutObject", Transport: "connection_reset", Errno: syscall.ECONNRESET.Error()}
	readTypes := []string{"*smithy.OperationError", "logctx_test.readResponse", "*smithy.GenericAPIError"}
	writeTypes := []string{"*smithy.OperationError", "syscall.Errno"}
	with := func(c logctx.Cause, types ...[]string) logctx.Cause {
		for _, t := range types {
			c.ErrorTypes = append(c.ErrorTypes, t...)
		}
		return c
	}
	join := []string{"*errors.joinError"}
	for _, tc := range []struct {
		name string
		err  error
		want logctx.Cause
	}{
		{"plain wrap", fmt.Errorf("PRIVATE: %w", read()), with(readCause, []string{"*fmt.wrapError"}, readTypes)},
		{"join, write first", errors.Join(write(), read()), with(writeCause, join, writeTypes, readTypes)},
		{"join, read first", errors.Join(read(), write()), func() logctx.Cause {
			// The write's errno names no dependency, so it fills the absent errno.
			c := with(readCause, join, readTypes, writeTypes)
			c.Errno = syscall.ECONNRESET.Error()
			return c
		}()},
		{"sole-child join around a transport error",
			&smithy.OperationError{ServiceID: "S3", OperationName: "PutObject", Err: errors.Join(syscall.ECONNRESET, nil)},
			with(writeCause, []string{"*smithy.OperationError", "*errors.joinError", "syscall.Errno"})},
		{"sole-child join around an API error",
			&smithy.OperationError{ServiceID: "S3", OperationName: "PutObject", Err: errors.Join(&smithy.GenericAPIError{Code: "SlowDown"}, nil)},
			logctx.Cause{ErrorTypes: []string{"*smithy.OperationError", "*errors.joinError", "*smithy.GenericAPIError"}, AWSService: "S3", AWSOperation: "PutObject", ErrorCode: "SlowDown", Transport: "service"}},
		{"rejected code before a valid failure", errors.Join(&smithy.GenericAPIError{Code: "not a token"}, read()),
			with(readCause, join, []string{"*smithy.GenericAPIError"}, readTypes)},
		{"empty SQLSTATE before a valid one", errors.Join(&pgconn.PgError{}, &pgconn.PgError{Code: "28P01"}),
			logctx.Cause{ErrorTypes: []string{"*errors.joinError", "*pgconn.PgError", "*pgconn.PgError"}, SQLState: "28P01"}},
		{"empty SQLSTATE in the dependency failure", errors.Join(&smithy.OperationError{ServiceID: "S3", OperationName: "GetObject", Err: &pgconn.PgError{}}, &pgconn.PgError{Code: "28P01"}),
			logctx.Cause{ErrorTypes: []string{"*errors.joinError", "*smithy.OperationError", "*pgconn.PgError", "*pgconn.PgError"}, AWSService: "S3", AWSOperation: "GetObject", Transport: "service", SQLState: "28P01"}},
		{"non-timeout network error before a timeout", errors.Join(net.ErrClosed, os.ErrDeadlineExceeded),
			logctx.Cause{ErrorTypes: []string{"*errors.joinError", "poll.errNetClosing", "*poll.DeadlineExceededError"}, Transport: "timeout"}},
		{"context expiry beside a dependency's own transport", errors.Join(write(), context.DeadlineExceeded),
			func() logctx.Cause {
				c := with(writeCause, join, writeTypes, []string{"context.deadlineExceededError"})
				c.Transport = "timeout"
				return c
			}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := logctx.CauseOf(tc.err); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

// PR #180 review: a remote code or request identifier reaches a log field only
// when it is identifier-shaped and not credential-shaped.
func TestTokenRejectsTextAndCredentials(t *testing.T) {
	for value, want := range map[string]string{
		"installation_region_mismatch":   "installation_region_mismatch",
		"A1B2:C3D4/5":                    "A1B2:C3D4/5",
		"PRIVATE code":                   "",
		"PRIVATE<id>":                    "",
		"ghp_" + strings.Repeat("a", 36): "",
		"AKIA" + strings.Repeat("A", 16): "",
		strings.Repeat("a", 129):         "",
	} {
		if got := logctx.Token(value); got != want {
			t.Errorf("Token(%q) = %q, want %q", value, got, want)
		}
	}
}

type authoredText string

func (e authoredText) Error() string    { return string(e) }
func (e authoredText) AuthoredFailure() {}

func TestDetailLeavesOutAMessageThatContainsACredential(t *testing.T) {
	leaked := authoredText("status said ghp_" + strings.Repeat("a", 36))
	if cause := logctx.CauseOf(leaked); cause.Detail != "" {
		t.Fatalf("credential reached detail: %q", cause.Detail)
	}
	joined := errors.Join(leaked, authoredText("review timed out"))
	if cause := logctx.CauseOf(joined); cause.Detail != "review timed out" {
		t.Fatalf("detail = %q", cause.Detail)
	}
}

func TestNameRejectsACredentialInASpacedName(t *testing.T) {
	if got := logctx.Name("S3 X/ghp_" + strings.Repeat("a", 36)); got != "" {
		t.Fatalf("credential-bearing name admitted: %q", got)
	}
	if got := logctx.Name("Secrets Manager"); got != "Secrets Manager" {
		t.Fatalf("ordinary spaced name rejected: %q", got)
	}
}
