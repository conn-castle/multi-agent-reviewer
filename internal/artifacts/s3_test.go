package artifacts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

func TestServiceFailureRetainsCancellationCauseBeforeCleanup(t *testing.T) {
	cause := errors.New("original operation deadline")
	ctx, cancel := context.WithDeadlineCause(context.Background(), time.Now().Add(20*time.Millisecond), cause)
	defer cancel()
	earlier := ServiceFailure(ctx, "StepFunctions", "DescribeExecution", "fixture",
		fmt.Errorf("independent transport timeout: %w", context.DeadlineExceeded))
	<-ctx.Done()
	if errors.Is(earlier, cause) {
		t.Fatal("earlier timeout acquired a later context cause")
	}
	canceled := ServiceFailure(ctx, "StepFunctions", "DescribeExecution", "fixture", &smithy.CanceledError{Err: ctx.Err()})
	if !errors.Is(canceled, cause) || !errors.Is(canceled, context.DeadlineExceeded) {
		t.Fatalf("SDK cancellation lost its original cause: %v", canceled)
	}
}

func TestValidBucketAndPaths(t *testing.T) {
	if !ValidBucket("mar-dev-artifacts") || ValidBucket("AB") || ValidBucket("192.168.1.1") {
		t.Fatal("bucket validation")
	}
	if err := ValidRelativePath("context/README.md"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"/abs", "a/../b", "../x", "a//b", "a/./b", "", "run-manifest.json/../x"} {
		if err := ValidRelativePath(bad); err == nil || failure.Message(err) != "artifact path is invalid" {
			t.Fatalf("accepted %q or unauthored failure: %v", bad, err)
		}
	}
	if !ValidID("abcdefghijklmnop") || ValidID("short") || ValidID("ABCDEFGHIJKLMNOP") {
		t.Fatal("id validation")
	}
}

func TestPutImmutableRequestContract(t *testing.T) {
	body := []byte("prepared input")
	sum := sha256.Sum256(body)
	hexSum := hex.EncodeToString(sum[:])
	fake := &memoryS3{t: t, objects: map[string][]byte{}}
	store := &S3{Client: fake}
	if err := store.PutImmutable(context.Background(), "mar-dev-bucket", "runs/abcdefghijklmnop/publish/0-0/result.json", bytes.NewReader(body), int64(len(body)), hexSum, "text/plain; charset=utf-8"); err != nil {
		t.Fatal(err)
	}
	if len(fake.puts) != 1 {
		t.Fatalf("puts=%d", len(fake.puts))
	}
	in := fake.puts[0]
	if aws.ToString(in.IfNoneMatch) != "*" {
		t.Fatalf("IfNoneMatch=%q", aws.ToString(in.IfNoneMatch))
	}
	if in.ServerSideEncryption != types.ServerSideEncryptionAes256 {
		t.Fatalf("sse=%q", in.ServerSideEncryption)
	}
	if aws.ToString(in.ChecksumSHA256) != base64.StdEncoding.EncodeToString(sum[:]) {
		t.Fatalf("checksum=%q", aws.ToString(in.ChecksumSHA256))
	}
	if aws.ToString(in.ContentType) != "text/plain; charset=utf-8" {
		t.Fatalf("content-type=%q", aws.ToString(in.ContentType))
	}
	if aws.ToInt64(in.ContentLength) != int64(len(body)) {
		t.Fatalf("length=%d", aws.ToInt64(in.ContentLength))
	}
	if !fake.usedNopRetryer {
		t.Fatal("PutObject was allowed to retry")
	}
}

func TestPutImmutableSignsRetentionCompatibleChecksum(t *testing.T) {
	body := []byte("prepared input")
	sum := sha256.Sum256(body)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		want := map[string]string{
			"x-amz-sdk-checksum-algorithm": "SHA256",
			"x-amz-checksum-sha256":        base64.StdEncoding.EncodeToString(sum[:]),
			"x-amz-server-side-encryption": "AES256",
			"if-none-match":                "*",
		}
		for name, value := range want {
			if got := req.Header.Get(name); got != value {
				t.Errorf("%s = %q, want %q", name, got, value)
			}
			if !strings.Contains(req.Header.Get("Authorization"), name) {
				t.Errorf("%s was not signed", name)
			}
		}
		if got, err := io.ReadAll(req.Body); err != nil || !bytes.Equal(got, body) {
			t.Errorf("request body = %q, err = %v", got, err)
		}
	}))
	defer server.Close()
	client := s3.New(s3.Options{
		Region:       "us-east-1",
		Credentials:  credentials.NewStaticCredentialsProvider("test", "test", ""),
		BaseEndpoint: aws.String(server.URL),
		UsePathStyle: true,
	})
	store := &S3{Client: client}
	if err := store.PutImmutable(t.Context(), "mar-dev-bucket", "runs/abcdefghijklmnop/publish/0-0/result.json", bytes.NewReader(body), int64(len(body)), hex.EncodeToString(sum[:]), "text/plain"); err != nil {
		t.Fatal(err)
	}
}

func TestPutImmutableCollisionIsExplicit(t *testing.T) {
	body := []byte("one")
	_, hexSum := HashBytes(body)
	fake := &memoryS3{t: t, objects: map[string][]byte{"runs/abcdefghijklmnop/publish/0-0/result.json": body}}
	store := &S3{Client: fake}
	logs := captureLogs(t)
	err := store.PutImmutable(context.Background(), "mar-dev-bucket", "runs/abcdefghijklmnop/publish/0-0/result.json", bytes.NewReader(body), int64(len(body)), hexSum, "text/plain")
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("err=%v", err)
	}
	if strings.Contains(err.Error(), "PreconditionFailed") || strings.Contains(err.Error(), "AKIA") {
		t.Fatalf("leaked AWS detail: %v", err)
	}
	if strings.Contains(logs(), "service_failure") {
		t.Fatalf("logged normal collision: %s", logs())
	}
}

type conflictClient struct{ *memoryS3 }

func (conflictClient) PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	return nil, &smithy.GenericAPIError{Code: "ConditionalRequestConflict", Message: "sensitive-detail-must-not-escape"}
}
func TestConditionalConflictHasSecretSafeTypedError(t *testing.T) {
	body := []byte("claim")
	size, sum := HashBytes(body)
	logs := captureLogs(t)
	err := (&S3{Client: conflictClient{}}).PutImmutable(context.Background(), "mar-dev-bucket", "runs/abcdefghijklmnop/admission.json", bytes.NewReader(body), size, sum, "application/json")
	if !errors.Is(err, ErrConditionalConflict) || strings.Contains(err.Error(), "sensitive-detail") {
		t.Fatalf("err=%v", err)
	}
	// The retryable 409 keeps its service identity so callers can classify it.
	if d, ok := ServiceDetails(err); !ok || d.Service != "S3" || d.Operation != "PutObject" || d.Code != "ConditionalRequestConflict" {
		t.Fatalf("conflict lost its service diagnosis: %+v %v", d, ok)
	}
	if strings.Contains(logs(), "service_failure") {
		t.Fatalf("logged normal conflict: %s", logs())
	}
}

// stallingS3 blocks each read until the caller's context ends, as a hung S3
// response does, then fails the way the configured stage would.
type stallingS3 struct {
	*memoryS3
	bodyStall bool
}

func (s stallingS3) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if !s.bodyStall {
		<-ctx.Done()
		return nil, fmt.Errorf("operation error S3: GetObject: %w", ctx.Err())
	}
	out, err := s.memoryS3.GetObject(ctx, in, opts...)
	if err != nil {
		return nil, err
	}
	out.Body = io.NopCloser(stallingReader{ctx})
	return out, nil
}

type stallingReader struct{ ctx context.Context }

// Read reports what net/http reports for an aborted body: not the context error.
func (r stallingReader) Read([]byte) (int, error) {
	<-r.ctx.Done()
	return 0, errors.New("net/http: request canceled")
}

// A read that ends at the caller's deadline is a diagnosable storage timeout,
// never a bare context error, and still matches context.DeadlineExceeded.
func TestReadsEndingAtDeadlineAreStorageTimeouts(t *testing.T) {
	key := "runs/abcdefghijklmnop/prepare/result.json.gz"
	body := []byte("manifest")
	size, sum := HashBytes(body)
	for _, tc := range []struct {
		name string
		read func(context.Context, *S3) error
		body bool
		op   string
	}{
		{name: "exact read without response", op: "GetObject", read: func(ctx context.Context, s *S3) error {
			_, _, err := s.GetExact(ctx, "mar-dev-bucket", key, io.Discard, MaxManifestBytes)
			return err
		}},
		{name: "exact read with stalled body", body: true, op: "GetObject", read: func(ctx context.Context, s *S3) error {
			_, _, err := s.GetExact(ctx, "mar-dev-bucket", key, io.Discard, MaxManifestBytes)
			return err
		}},
		{name: "verified read with stalled body", body: true, op: "ReadObject", read: func(ctx context.Context, s *S3) error {
			return s.GetVerified(ctx, "mar-dev-bucket", key, io.Discard, size, sum)
		}},
		{name: "exact read after deadline", op: "GetObject", read: func(_ context.Context, s *S3) error {
			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			defer cancel()
			_, _, err := s.GetExact(ctx, "mar-dev-bucket", key, io.Discard, MaxManifestBytes)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			store := &S3{Client: stallingS3{memoryS3: &memoryS3{t: t, objects: map[string][]byte{key: body}}, bodyStall: tc.body}}
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			err := tc.read(ctx, store)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("deadline is not reachable: %v", err)
			}
			d, ok := ServiceDetails(err)
			if !ok || d.Service != "S3" || d.Operation != tc.op || d.Transport != "timeout" {
				t.Fatalf("deadline lost its storage diagnosis: %+v %v %v", d, ok, err)
			}
			if !strings.Contains(logs(), `"transport":"timeout"`) || strings.Contains(logs(), "request canceled") {
				t.Fatalf("timeout was not logged safely: %s", logs())
			}
		})
	}
}

// captureLogs installs the production JSON logger into a buffer.
func captureLogs(t *testing.T) func() string {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	t.Setenv("MAR_LOG_LEVEL", "DEBUG")
	logctx.Start(&buf, "artifacts")
	t.Cleanup(func() { slog.SetDefault(previous) })
	return buf.String
}

func TestServiceFailureLogsStructuredAllowlistedMetadata(t *testing.T) {
	for _, tc := range []struct {
		name, code, level string
		status            int
	}{
		{name: "denied", code: "AccessDenied", status: 403, level: "ERROR"},
		{name: "missing", code: "NoSuchKey", status: 404, level: "DEBUG"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			err := ServiceFailure(context.Background(), "S3", "GetObject", "runs/abcdefghijklmnop/prepare/result.json.gz", fmt.Errorf("wrapped: %w", diagnosticAPIError{code: tc.code, status: tc.status, request: "req-1"}))
			var record map[string]any
			if decodeErr := json.Unmarshal([]byte(strings.TrimSpace(logs())), &record); decodeErr != nil {
				t.Fatalf("service failure is not one JSON record: %v %q", decodeErr, logs())
			}
			for key, want := range map[string]any{"level": tc.level, "msg": "service_failure", "aws_service": "S3", "aws_operation": "GetObject", "key": "runs/abcdefghijklmnop/prepare/result.json.gz", "error_code": tc.code, "service_http_status": float64(tc.status), "service_request_id": "req-1", "transport": "service"} {
				if record[key] != want {
					t.Fatalf("%s=%v want %v in %v", key, record[key], want, record)
				}
			}
			types, _ := record["error_types"].([]any)
			if len(types) != 2 || types[0] != "*fmt.wrapError" || types[1] != "artifacts.diagnosticAPIError" {
				t.Fatalf("error_types=%v", record["error_types"])
			}
			if strings.Contains(logs(), "sensitive") || strings.Contains(logs(), "wrapped:") {
				t.Fatalf("logged raw service text: %s", logs())
			}
			if message, ok := ServiceMessage(err); !ok || !strings.Contains(message, "code="+tc.code) {
				t.Fatalf("returned diagnosis changed: %q", message)
			}
		})
	}
}

func TestServiceFailureNamesWrappedNetworkTransportWithoutRawText(t *testing.T) {
	for _, test := range []struct {
		name      string
		code      syscall.Errno
		transport string
	}{
		{"reset", syscall.ECONNRESET, "connection_reset"},
		{"refused", syscall.ECONNREFUSED, "connection_refused"},
		{"unreachable", syscall.ENETUNREACH, "network_unreachable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			logs := captureLogs(t)
			cause := &url.Error{Op: "Put", URL: "https://private.example/secret", Err: &net.OpError{Op: "write", Err: &os.SyscallError{Syscall: "write", Err: test.code}}}
			err := ServiceFailure(context.Background(), "S3", "PutObject", "runs/abcdefghijklmnop/publish/0-0/result.json", cause)
			record := decodeServiceFailure(t, logs())
			if record["transport"] != test.transport || record["error_code"] != nil || record["level"] != "ERROR" {
				t.Fatalf("network diagnosis=%v", record)
			}
			if strings.Contains(logs(), "private.example") || strings.Contains(err.Error(), "private.example") {
				t.Fatalf("raw endpoint leaked through service failure")
			}
		})
	}
}

func decodeServiceFailure(t *testing.T, logs string) map[string]any {
	t.Helper()
	var record map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(logs)), &record); err != nil || record["msg"] != "service_failure" {
		t.Fatalf("want one service_failure record: %v %q", err, logs)
	}
	return record
}

func TestStoreServiceFailureCarriesCallerCorrelation(t *testing.T) {
	logs := captureLogs(t)
	store := &S3{Client: &memoryS3{t: t, objects: map[string][]byte{}, listErr: diagnosticAPIError{code: "AccessDenied", status: 403, request: "req-1"}}}
	ctx := logctx.With(context.Background(), "run_id", "abcdefghijklmnop", "lambda_request_id", "lambda-req-1")

	if _, err := store.ExactObjectExists(ctx, "mar-dev-bucket", "runs/abcdefghijklmnop/prepare/result.json.gz"); err == nil {
		t.Fatal("denied listing reported success")
	}

	record := decodeServiceFailure(t, logs())
	for key, want := range map[string]any{"level": "ERROR", "aws_operation": "ListObjectsV2", "error_code": "AccessDenied", "run_id": "abcdefghijklmnop", "lambda_request_id": "lambda-req-1"} {
		if record[key] != want {
			t.Fatalf("%s=%v want %v in %v", key, record[key], want, record)
		}
	}
	if _, ok := record["expected_failure"]; ok {
		t.Fatalf("unhinted failure marked expected: %v", record)
	}
}

func TestExpectedFailureOnlyLowersMatchingServiceFailures(t *testing.T) {
	// A caller that retries only server-side failures passes this predicate.
	serverSide := func(err error) bool {
		d, ok := ServiceDetails(err)
		return ok && d.HTTPStatus >= 500
	}
	for _, tc := range []struct {
		name, code, level string
		status            int
		hint              slog.Level
		match             func(error) bool
		expected          bool
	}{
		{name: "retrying caller lowers throttling to warn", code: "SlowDown", status: 503, hint: slog.LevelWarn, level: "WARN", expected: true},
		{name: "hint never raises not-found", code: "NoSuchKey", status: 404, hint: slog.LevelError, level: "DEBUG"},
		{name: "matching failure is lowered", code: "InternalError", status: 500, hint: slog.LevelWarn, match: serverSide, level: "WARN", expected: true},
		{name: "unmatched denial stays error", code: "AccessDenied", status: 403, hint: slog.LevelWarn, match: serverSide, level: "ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			store := &S3{Client: &memoryS3{t: t, objects: map[string][]byte{}, listErr: diagnosticAPIError{code: tc.code, status: tc.status, request: "req-1"}}}
			ctx := logctx.With(context.Background(), "run_id", "abcdefghijklmnop")
			if tc.match == nil {
				ctx = WithExpectedFailureLevel(ctx, tc.hint)
			} else {
				ctx = WithExpectedFailure(ctx, tc.hint, tc.match)
			}

			if _, err := store.ExactObjectExists(ctx, "mar-dev-bucket", "runs/abcdefghijklmnop/prepare/result.json.gz"); err == nil {
				t.Fatal("failed listing reported success")
			}

			record := decodeServiceFailure(t, logs())
			if record["level"] != tc.level || record["run_id"] != "abcdefghijklmnop" || record["error_code"] != tc.code {
				t.Fatalf("record = %v", record)
			}
			if got, _ := record["expected_failure"].(bool); got != tc.expected {
				t.Fatalf("expected_failure=%v want %v in %v", record["expected_failure"], tc.expected, record)
			}
		})
	}
}

func TestGetVerifiedRejectsCorruptAndMissing(t *testing.T) {
	body := []byte("snapshot")
	_, hexSum := HashBytes(body)
	fake := &memoryS3{t: t, objects: map[string][]byte{"runs/abcdefghijklmnop/publish/0-0/result.json": []byte("corrupted")}}
	store := &S3{Client: fake}
	var buf bytes.Buffer
	err := store.GetVerified(context.Background(), "mar-dev-bucket", "runs/abcdefghijklmnop/publish/0-0/result.json", &buf, int64(len(body)), hexSum)
	// The mismatch is a MAR-authored failure that callers can match, so
	// stages report it instead of the generic step-failed message.
	if !errors.Is(err, ErrIntegrity) || failure.Message(err) != "S3 object runs/abcdefghijklmnop/publish/0-0/result.json failed checksum or size verification" || err.Error() != failure.Message(err) {
		t.Fatalf("corrupt err=%v", err)
	}
	if err := store.GetVerified(context.Background(), "mar-dev-bucket", "/invalid", &buf, 1, hexSum); failure.Message(err) != "S3 download of /invalid failed" {
		t.Fatalf("invalid request err=%v", err)
	}
	err = store.GetVerified(context.Background(), "mar-dev-bucket", "runs/abcdefghijklmnop/missing.patch", &buf, 1, hexSum)
	if err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing err=%v", err)
	}
}

func TestGetExactRejectsObjectsOverManifestLimit(t *testing.T) {
	body := bytes.Repeat([]byte("m"), MaxManifestBytes+1)
	fake := &memoryS3{t: t, objects: map[string][]byte{"runs/abcdefghijklmnop/prepare/result.json.gz": body}}
	store := &S3{Client: fake}
	var buf bytes.Buffer
	_, _, err := store.GetExact(context.Background(), "mar-dev-bucket", "runs/abcdefghijklmnop/prepare/result.json.gz", &buf, MaxManifestBytes)
	if !errors.Is(err, ErrSizeLimit) || !strings.Contains(err.Error(), "exceeded the download limit") {
		t.Fatalf("oversize err=%v", err)
	}
	if buf.Len() > MaxManifestBytes {
		t.Fatalf("buffered %d bytes", buf.Len())
	}
}

func TestGetExactAcceptsManifestSizedObject(t *testing.T) {
	const key = "runs/abcdefghijklmnop/publish/0-0/result.json"
	body := []byte(`{"schema_version":"publish-result.v2","run_id":"abcdefghijklmnop","generation":0,"redrive_count":0,"outcome":"skipped","classification":"success"}`)
	fake := &memoryS3{t: t, objects: map[string][]byte{key: body}}
	store := &S3{Client: fake}
	var buf bytes.Buffer
	size, sum, err := store.GetExact(context.Background(), "mar-dev-bucket", key, &buf, MaxManifestBytes)
	if err != nil {
		t.Fatal(err)
	}
	wantSize, wantSum := HashBytes(body)
	if size != wantSize || sum != wantSum || !bytes.Equal(buf.Bytes(), body) {
		t.Fatalf("size=%d sum=%s body=%q", size, sum, buf.Bytes())
	}
}

func TestReadExactReturnsIdentityAfterConsumerStops(t *testing.T) {
	const key = "runs/abcdefghijklmnop/review/codex/codex/codexattempt0001/result.json.gz"
	body := append([]byte("header"), bytes.Repeat([]byte("tail"), MaxManifestBytes)...)
	fake := &memoryS3{t: t, objects: map[string][]byte{key: body}}
	store := &S3{Client: fake}
	readHeader := func(r io.Reader) {
		read := make([]byte, len("header"))
		if _, err := io.ReadFull(r, read); err != nil || string(read) != "header" {
			t.Errorf("prefix %q: %v", read, err)
		}
	}
	wantSize, wantSum := HashBytes(body)
	size, sum, err := ReadExact(t.Context(), store, "mar-dev-bucket", key, wantSize, readHeader)
	if err != nil || size != wantSize || sum != wantSum {
		t.Fatalf("compressed object identity = %d %s, error = %v", size, sum, err)
	}
	if _, _, err := ReadExact(t.Context(), store, "mar-dev-bucket", key, wantSize-1, readHeader); !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("oversized tail: %v", err)
	}
}

func TestPutObjectOverwritesOnlyLicenseStatus(t *testing.T) {
	const bucket, contentType = "mar-dev-bucket", "application/json"
	const run = "runs/abcdefghijklmnop/"
	const key = run + "license-status.json"
	fake := &memoryS3{}
	store := &S3{Client: fake}
	for _, body := range []string{"first", "second"} {
		if err := store.PutObject(t.Context(), bucket, key, []byte(body), contentType); err != nil {
			t.Fatal(err)
		}
	}
	put := fake.puts[1]
	if string(fake.objects[key]) != "second" || put.IfNoneMatch != nil || put.ServerSideEncryption != types.ServerSideEncryptionAes256 ||
		aws.ToString(put.ContentType) != contentType || aws.ToInt64(put.ContentLength) != 6 {
		t.Fatalf("license status write: %+v", put)
	}
	for _, tc := range []struct{ bucket, key, contentType string }{
		{bucket, run + PrepareResultPath, contentType},
		{bucket, run + "nested/" + LicenseStatusPath, contentType},
		{bucket, LicenseStatusPath, contentType},
		{bucket, "abcdefghijklmnop/license-status.json", contentType},
		{bucket, "runs//license-status.json", contentType},
		{bucket, "runs/../license-status.json", contentType},
		{bucket, "runs/abcdefghijklmno\n/license-status.json", contentType},
		{bucket, "runs/not-a-run-id/license-status.json", contentType},
		{"Invalid_Bucket", key, contentType},
		{bucket, key, " "},
	} {
		if err := store.PutObject(t.Context(), tc.bucket, tc.key, []byte("second"), tc.contentType); err == nil {
			t.Errorf("overwrite was accepted: %+v", tc)
		}
	}
	if len(fake.puts) != 2 {
		t.Fatalf("rejected writes reached S3: %d puts", len(fake.puts))
	}
	logs := captureLogs(t)
	err := (&S3{Client: conflictClient{}}).PutObject(t.Context(), bucket, key, nil, contentType)
	if record := decodeServiceFailure(t, logs()); err == nil || record["aws_operation"] != "PutObject" || record["s3_phases"] == nil {
		t.Fatalf("failed write lost its transport diagnosis: err=%v record=%v", err, record)
	}
}

func TestExactObjectExistsUsesOneExactPrefixResult(t *testing.T) {
	key := "runs/abcdefghijklmnop/review/codex/codex/codexattempt0001/result.json.gz"
	fake := &memoryS3{t: t, objects: map[string][]byte{key + ".old": []byte("stale")}}
	store := &S3{Client: fake}
	found, err := store.ExactObjectExists(context.Background(), "mar-dev-bucket", key)
	if err != nil || found {
		t.Fatalf("prefix sibling became exact object: found=%v err=%v", found, err)
	}
	if len(fake.lists) != 1 || aws.ToString(fake.lists[0].Prefix) != key || aws.ToInt32(fake.lists[0].MaxKeys) != 1 {
		t.Fatalf("existence list was not exact and bounded: %+v", fake.lists)
	}
	fake.objects[key] = []byte("canonical")
	found, err = store.ExactObjectExists(context.Background(), "mar-dev-bucket", key)
	if err != nil || !found {
		t.Fatalf("exact object not found: found=%v err=%v", found, err)
	}
}

func TestExactObjectExistsPreservesListDenial(t *testing.T) {
	key := "runs/abcdefghijklmnop/review/codex/codex/codexattempt0001/result.json.gz"
	fake := &memoryS3{t: t, listErr: diagnosticAPIError{code: "AccessDenied", status: 403, request: "list-request-1"}}
	_, err := (&S3{Client: fake}).ExactObjectExists(context.Background(), "mar-dev-bucket", key)
	if err == nil || !strings.Contains(err.Error(), "ListObjectsV2") || !strings.Contains(err.Error(), "code=AccessDenied") || !strings.Contains(err.Error(), "request_id=list-request-1") {
		t.Fatalf("list denial was hidden: %v", err)
	}
}

func TestGetVerifiedAcceptsExactObject(t *testing.T) {
	body := []byte("snapshot")
	size, hexSum := HashBytes(body)
	fake := &memoryS3{t: t, objects: map[string][]byte{"runs/abcdefghijklmnop/publish/0-0/result.json": body}}
	store := &S3{Client: fake}
	var buf bytes.Buffer
	if err := store.GetVerified(context.Background(), "mar-dev-bucket", "runs/abcdefghijklmnop/publish/0-0/result.json", &buf, size, hexSum); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), body) {
		t.Fatalf("got %q", buf.Bytes())
	}
}

func TestHeadBucketHidesAWSDetails(t *testing.T) {
	store := &S3{Client: &memoryS3{t: t, headErr: errors.New("AccessDenied: AKIAIOSFODNN7EXAMPLE")}}
	err := store.HeadBucket(context.Background(), "mar-dev-bucket")
	if err == nil || !strings.Contains(err.Error(), "S3 HeadBucket mar-dev-bucket failed") {
		t.Fatalf("err=%v", err)
	}
	if strings.Contains(err.Error(), "AKIA") || strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("leaked AWS detail: %v", err)
	}
}

func TestStoreSetupFailuresAreAuthored(t *testing.T) {
	config := t.TempDir() + "/config"
	if err := os.WriteFile(config, []byte("[profile present]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", config)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", config)
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	t.Setenv("AWS_PROFILE", "absent")
	_, _, missingProfile := LoadDefault(context.Background())
	t.Setenv("AWS_PROFILE", "present")
	_, _, missingRegion := LoadDefault(context.Background())
	cases := []struct {
		err  error
		want string
	}{
		{missingProfile, "AWS credentials or configuration are not available"},
		{missingRegion, "AWS Region is not configured"},
		{(&S3{}).HeadBucket(context.Background(), "AB"), "S3 bucket name is invalid"},
		{(*S3)(nil).HeadBucket(context.Background(), "mar-dev-bucket"), `S3 bucket "mar-dev-bucket" is not accessible`},
	}
	for _, c := range cases {
		if got := failure.Message(c.err); got != c.want {
			t.Errorf("failure.Message(%v) = %q, want %q", c.err, got, c.want)
		}
	}
	if errors.Unwrap(missingProfile) == nil {
		t.Error("configuration failure dropped its cause")
	}
}

func TestHashRegularFileStreamsAndRejectsSymlinks(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/blob"
	body := []byte("prepared checkout bytes")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	size, sum, err := HashRegularFile(path)
	if err != nil {
		t.Fatal(err)
	}
	wantSize, wantSum := HashBytes(body)
	if size != wantSize || sum != wantSum {
		t.Fatalf("size=%d sum=%s", size, sum)
	}
	link := dir + "/link"
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := HashRegularFile(link); err == nil {
		t.Fatal("symlink was hashed")
	}
}

func TestGetVerifiedStopsAfterExpectedSize(t *testing.T) {
	huge := bytes.Repeat([]byte("x"), 1<<20)
	_, hexSum := HashBytes([]byte("want"))
	fake := &memoryS3{t: t, objects: map[string][]byte{"runs/abcdefghijklmnop/publish/0-0/result.json": huge}}
	store := &S3{Client: fake}
	var buf bytes.Buffer
	err := store.GetVerified(context.Background(), "mar-dev-bucket", "runs/abcdefghijklmnop/publish/0-0/result.json", &buf, 4, hexSum)
	if err == nil {
		t.Fatal("oversize object was accepted")
	}
	if buf.Len() > 5 {
		t.Fatalf("wrote %d unbounded bytes", buf.Len())
	}
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

func TestNewIDFailureIsAuthoredAndKeepsCause(t *testing.T) {
	cause := errors.New("PRIVATE_ENTROPY_FAILURE")
	_, err := newID(failingReader{err: cause})
	if failure.Message(err) != "could not mint an identifier" || err.Error() != "could not mint an identifier" || !errors.Is(err, cause) {
		t.Fatalf("err=%v", err)
	}
}

func TestNewIDHasFixedAlphabetAndLength(t *testing.T) {
	seen := map[string]struct{}{}
	for i := 0; i < 8; i++ {
		id, err := NewID()
		if err != nil || !ValidID(id) {
			t.Fatalf("id=%q err=%v", id, err)
		}
		seen[id] = struct{}{}
	}
	if len(seen) < 2 {
		t.Fatal("ids were not random")
	}
}

type memoryS3 struct {
	t              *testing.T
	objects        map[string][]byte
	puts           []*s3.PutObjectInput
	lists          []*s3.ListObjectsV2Input
	usedNopRetryer bool
	headErr        error
	listErr        error
}

type diagnosticAPIError struct {
	code, request string
	status        int
}

func (e diagnosticAPIError) Error() string                 { return e.code }
func (e diagnosticAPIError) ErrorCode() string             { return e.code }
func (e diagnosticAPIError) ErrorMessage() string          { return "sensitive" }
func (e diagnosticAPIError) ErrorFault() smithy.ErrorFault { return smithy.FaultClient }
func (e diagnosticAPIError) HTTPStatusCode() int           { return e.status }
func (e diagnosticAPIError) ServiceRequestID() string      { return e.request }

func (m *memoryS3) HeadBucket(context.Context, *s3.HeadBucketInput, ...func(*s3.Options)) (*s3.HeadBucketOutput, error) {
	if m.headErr != nil {
		return nil, m.headErr
	}
	return &s3.HeadBucketOutput{}, nil
}

func (m *memoryS3) PutObject(_ context.Context, in *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	opts := s3.Options{}
	for _, fn := range optFns {
		fn(&opts)
	}
	if _, ok := opts.Retryer.(aws.NopRetryer); ok {
		m.usedNopRetryer = true
	}
	m.puts = append(m.puts, in)
	key := aws.ToString(in.Key)
	if _, exists := m.objects[key]; exists && aws.ToString(in.IfNoneMatch) == "*" {
		return nil, &smithy.GenericAPIError{Code: "PreconditionFailed", Message: "conflict"}
	}
	body, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	if m.objects == nil {
		m.objects = map[string][]byte{}
	}
	m.objects[key] = body
	return &s3.PutObjectOutput{}, nil
}

func (m *memoryS3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	body, ok := m.objects[aws.ToString(in.Key)]
	if !ok {
		return nil, &smithy.GenericAPIError{Code: "NoSuchKey", Message: "missing"}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(body))}, nil
}

func (m *memoryS3) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	m.lists = append(m.lists, in)
	if m.listErr != nil {
		return nil, m.listErr
	}
	prefix := aws.ToString(in.Prefix)
	keys := make([]string, 0, len(m.objects))
	for key := range m.objects {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	out := &s3.ListObjectsV2Output{}
	if len(keys) > 0 {
		out.Contents = []types.Object{{Key: aws.String(keys[0])}}
	}
	return out, nil
}

func TestServiceFailureRetainsJoinedCauseTypesWithoutText(t *testing.T) {
	logs := captureLogs(t)
	marker := errors.New("PRIVATE_DEADLINE_CAUSE")
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(marker)
	err := ServiceFailure(ctx, "S3", "PutObject", "runs/abcdefghijklmnop/publish/0-0/result.json", fmt.Errorf("PRIVATE_SDK_TEXT: %w", context.Canceled))
	record := decodeServiceFailure(t, logs())
	types, _ := record["error_types"].([]any)
	if len(types) != 4 || types[0] != "*errors.joinError" || types[1] != "*fmt.wrapError" || types[2] != "*errors.errorString" || types[3] != "*errors.errorString" {
		t.Fatalf("cause tree lost: %v", types)
	}
	if !errors.Is(err, context.Canceled) || !errors.Is(err, marker) || strings.Contains(logs(), "PRIVATE_") || strings.Contains(err.Error(), "PRIVATE_") {
		t.Fatalf("cause lost or text leaked: %v", err)
	}
}

// CauseTypes is the shared stage/reviewer log projection: depth first through
// wrappers and joins, dynamic types only, at most eight entries.
func TestCauseTypesWalksDepthFirstAndStopsAtEight(t *testing.T) {
	leaf := errors.New("PRIVATE_LEAF")
	tree := fmt.Errorf("outer: %w", errors.Join(fmt.Errorf("left: %w", leaf), context.Canceled))
	want := []string{"*fmt.wrapError", "*errors.joinError", "*fmt.wrapError", "*errors.errorString", "*errors.errorString"}
	if got := CauseTypes(tree); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("CauseTypes=%v want %v", got, want)
	}
	deep := error(leaf)
	for range 12 {
		deep = fmt.Errorf("wrap: %w", deep)
	}
	if got := CauseTypes(deep); len(got) != 8 || CauseTypes(nil) != nil {
		t.Fatalf("limit not applied: %v", got)
	}
}

// PR #180 review: a stored diagnosis keeps AWS service names that contain a
// space, and still leaves out free text and the "unavailable" placeholder.
func TestServiceDiagnosticLogAttrScreensNames(t *testing.T) {
	render := func(d ServiceDiagnostic) map[string]any {
		var out bytes.Buffer
		logctx.New(&out, "test").Error("service_failure", d.LogAttr())
		var record map[string]any
		if err := json.Unmarshal(out.Bytes(), &record); err != nil {
			t.Fatal(err)
		}
		return record
	}
	for _, name := range []string{"Secrets Manager", "ECR Public"} {
		record := render(ServiceDiagnostic{Service: name, Operation: "GetSecretValue", Code: "unavailable", RequestID: "unavailable", Transport: "service"})
		if record["aws_service"] != name || record["aws_operation"] != "GetSecretValue" || record["transport"] != "service" {
			t.Fatalf("service name %q dropped: %v", name, record)
		}
		if _, present := record["error_code"]; present {
			t.Fatalf("placeholder written: %v", record)
		}
	}
	record := render(ServiceDiagnostic{Service: "PRIVATE service text", Operation: "unavailable", Code: "AccessDenied", Transport: "service"})
	if _, present := record["aws_service"]; present {
		t.Fatalf("free text written as a service: %v", record)
	}
	if _, present := record["aws_operation"]; present || record["error_code"] != "AccessDenied" {
		t.Fatalf("record = %v", record)
	}
}

// throttledAtDeadlineS3 answers a read with an S3 error that does not wrap the
// context error, after the caller's deadline has passed.
type throttledAtDeadlineS3 struct{ *memoryS3 }

func (s throttledAtDeadlineS3) GetObject(ctx context.Context, _ *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	<-ctx.Done()
	return nil, &smithy.OperationError{ServiceID: "S3", OperationName: "GetObject", Err: &smithy.GenericAPIError{Code: "SlowDown", Message: "PRIVATE_S3_TEXT"}}
}

// PR #180 review: a read that times out with an S3 error that does not wrap
// the context error keeps both facts on service_failure: the timeout and the
// S3 error's code and operation.
func TestTimedOutReadKeepsTheServiceErrorCode(t *testing.T) {
	logs := captureLogs(t)
	key := "runs/abcdefghijklmnop/prepare/result.json.gz"
	store := &S3{Client: throttledAtDeadlineS3{memoryS3: &memoryS3{t: t, objects: map[string][]byte{}}}}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, _, err := store.GetExact(ctx, "mar-dev-bucket", key, io.Discard, MaxManifestBytes)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline is not reachable: %v", err)
	}
	var last map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs()), "\n") {
		var record map[string]any
		if json.Unmarshal([]byte(line), &record) == nil && record["msg"] == "service_failure" {
			last = record
		}
	}
	if last == nil || last["transport"] != "timeout" || last["error_code"] != "SlowDown" || last["aws_operation"] != "GetObject" || last["aws_service"] != "S3" {
		t.Fatalf("timed-out read lost a fact: %s", logs())
	}
	if d, ok := ServiceDetails(err); !ok || d.Transport != "timeout" || d.Code != "SlowDown" {
		t.Fatalf("stored diagnosis = %+v %v", d, ok)
	}
	if strings.Contains(logs(), "PRIVATE") {
		t.Fatalf("S3 text leaked: %s", logs())
	}
}

type prefixReadS3 struct {
	*memoryS3
	body           []byte
	failures, gets int
}

func (s *prefixReadS3) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	s.gets++
	var body io.Reader = bytes.NewReader(s.body)
	if s.gets <= s.failures {
		body = io.MultiReader(bytes.NewReader(s.body[:2]), failingReader{err: io.ErrUnexpectedEOF})
	}
	sum := sha256.Sum256(s.body)
	return &s3.GetObjectOutput{Body: io.NopCloser(body), ContentLength: aws.Int64(int64(len(s.body))), ChecksumSHA256: aws.String(base64.StdEncoding.EncodeToString(sum[:]))}, nil
}

func TestReadObjectPrefixSizeLimit(t *testing.T) {
	body := []byte("manifest payload")
	store := &S3{Client: &prefixReadS3{body: body}}
	_, _, err := store.ReadObjectPrefix(t.Context(), "mar-dev-bucket", "result.json.gz", int64(len(body)-1), func(io.Reader) error {
		t.Fatal("parser called for oversized object")
		return nil
	})
	if !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("oversized prefix read returned %v", err)
	}
}

func TestReadObjectPrefixDistinguishesBodyAndParserFailures(t *testing.T) {
	for _, tc := range []struct {
		name           string
		failures, gets int
		storageErr     bool
	}{
		{name: "transient response", failures: 1, gets: 2},
		{name: "exhausted response", failures: 3, gets: 3, storageErr: true},
		{name: "invalid content", gets: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				body := []byte("manifest payload")
				fake := &prefixReadS3{body: body, failures: tc.failures}
				store := &S3{Client: fake}
				invalid := errors.New("invalid manifest")
				size, sum, err := store.ReadObjectPrefix(t.Context(), "mar-dev-bucket", "result.json.gz", int64(len(body)), func(r io.Reader) error {
					buf := make([]byte, len("manifest"))
					if _, err := io.ReadFull(r, buf); err != nil || tc.failures == 0 {
						return invalid
					}
					if string(buf) != "manifest" {
						t.Fatalf("bad replayed prefix: %q", buf)
					}
					return nil
				})
				switch {
				case tc.storageErr:
					d, ok := ServiceDetails(err)
					if !ok || d.Operation != "ReadObject" || errors.Is(err, invalid) {
						t.Fatalf("transport failure became content corruption: %v", err)
					}
				case tc.failures == 0:
					if !errors.Is(err, invalid) {
						t.Fatalf("parser error not preserved: %v", err)
					}
				default:
					wantSize, wantSum := HashBytes(body)
					if err != nil || size != wantSize || sum != wantSum {
						t.Fatalf("body replay: %d %s %v", size, sum, err)
					}
				}
				if fake.gets != tc.gets {
					t.Fatalf("GET attempts=%d, want %d", fake.gets, tc.gets)
				}
			})
		})
	}
}

func TestPutImmutableNeverEmitsObjectLockHeaders(t *testing.T) {
	cases := []struct {
		name, key string
	}{
		{"snapshot", "snapshots/abcdefghijklmnop/" + strings.Repeat("f", 64) + ".tar.gz"},
		{"queue claim", "status-queue/item/claim.json"},
		{"queue receipt", "status-queue/item/result.json"},
		{"Prepare commit", "runs/abcdefghijklmnop/prepare/result.json.gz"},
		{"adjacent prefix", "status-queue-other/item/claim.json"},
	}
	for _, row := range cases {
		t.Run(row.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if mode := req.Header.Get("X-Amz-Object-Lock-Mode"); mode != "" {
					t.Errorf("unexpected X-Amz-Object-Lock-Mode %q", mode)
				}
				if date := req.Header.Get("X-Amz-Object-Lock-Retain-Until-Date"); date != "" {
					t.Errorf("unexpected X-Amz-Object-Lock-Retain-Until-Date %q", date)
				}
				for _, name := range []string{"x-amz-sdk-checksum-algorithm", "if-none-match"} {
					if !strings.Contains(req.Header.Get("Authorization"), name) {
						t.Errorf("%s was not signed", name)
					}
				}
			}))
			defer server.Close()
			store := &S3{Client: s3.New(s3.Options{
				Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
				BaseEndpoint: aws.String(server.URL), UsePathStyle: true,
			})}
			body := []byte("temporary artifact")
			size, digest := HashBytes(body)
			if err := store.PutImmutable(t.Context(), "mar-test", row.key, bytes.NewReader(body), size, digest, "text/plain"); err != nil {
				t.Fatal(err)
			}
		})
	}
}
