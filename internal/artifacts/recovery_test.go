package artifacts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

type unreliableS3 struct {
	*memoryS3
	mode                string
	putsAttempted, gets int
}

func (c *unreliableS3) PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	c.putsAttempted++
	if c.mode == "denied" {
		return nil, testevidence.APIError{Code: "AccessDenied", Status: 403, RequestID: "denied"}
	}
	if c.putsAttempted == 1 || c.mode == "exhausted" {
		switch c.mode {
		case "lost-response":
			if _, err := c.memoryS3.PutObject(ctx, in, opts...); err != nil {
				return nil, err
			}
		case "mismatch":
			c.objects[aws.ToString(in.Key)] = []byte("different")
		}
		// Consume part of the stream before failure to exercise rewind.
		_, _ = io.CopyN(io.Discard, in.Body, 2)
		return nil, testevidence.APIError{Code: "ServiceUnavailable", Status: 503, RequestID: "upload-123"}
	}
	return c.memoryS3.PutObject(ctx, in, opts...)
}
func (c *unreliableS3) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	c.gets++
	if c.mode == "read-denied" {
		return nil, testevidence.APIError{Code: "AccessDenied", Status: 403, RequestID: "read-123"}
	}
	// A prefix-conditioned s3:ListBucket grant makes S3 answer a read of an
	// absent key with 403 instead of 404.
	if _, exists := c.objects[aws.ToString(in.Key)]; !exists && c.mode == "conditioned-transient" {
		return nil, testevidence.APIError{Code: "AccessDenied", Status: 403, RequestID: "read-absent"}
	}
	out, err := c.memoryS3.GetObject(ctx, in, opts...)
	if err == nil && (c.mode == "broken-download" && c.gets == 1 || c.mode == "broken-always") {
		out.Body = io.NopCloser(io.MultiReader(strings.NewReader("ab"), brokenReader{}))
	}
	if err == nil && c.mode == "oversized-interruption" && c.gets == 1 {
		out.Body = io.NopCloser(&oversizedInterruptedReader{})
	}
	return out, err
}

type oversizedInterruptedReader struct{}

func (*oversizedInterruptedReader) Read(p []byte) (int, error) {
	return copy(p, "abcdefg"), io.ErrUnexpectedEOF
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestVerifiedUploadRecovery(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		puts    int
		success bool
	}{
		{"lost-response", 1, true}, {"transient", 2, true}, {"exhausted", 3, false}, {"denied", 1, false}, {"mismatch", 1, false}, {"read-denied", 1, false},
		{"conditioned-transient", 2, true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()
			c := &unreliableS3{memoryS3: &memoryS3{t: t, objects: map[string][]byte{}}, mode: tc.mode}
			if tc.mode == "read-denied" {
				// A denied read and a denied exact-key probe never prove absence.
				c.listErr = testevidence.APIError{Code: "AccessDenied", Status: 403, RequestID: "list-denied"}
			}
			body := []byte("abcdef")
			size, sum := HashBytes(body)
			key := "runs/abcdefghijklmnop/publish/0-0/result.json"
			err := PutVerified(context.Background(), &S3{Client: c}, "mar-test", key, bytes.NewReader(body), size, sum, "text/plain")
			if (err == nil) != tc.success || c.putsAttempted != tc.puts {
				t.Fatalf("puts=%d err=%v", c.putsAttempted, err)
			}
			if tc.success && !bytes.Equal(c.objects[key], body) {
				t.Fatal("upload did not preserve bytes")
			}
			if tc.mode == "read-denied" {
				d, ok := ServiceDetails(err)
				if !ok || d.Operation != "ListObjectsV2" || d.RequestID != "list-denied" || failure.Message(err) != "artifact "+key+" upload could not be reconciled" {
					t.Fatalf("denied existence probe was not reported: %+v %v", d, err)
				}
			}
			if tc.mode == "mismatch" {
				if string(c.objects[key]) != "different" {
					t.Fatal("existing different object overwritten")
				}
				if !errors.Is(err, ErrIntegrity) || failure.Message(err) != "artifact "+key+" upload could not be reconciled" || err.Error() != failure.Message(err) {
					t.Fatalf("different existing bytes were not an authored integrity failure: %v", err)
				}
			}
		})
	}
}

func TestVerifiedDownloadRecovery(t *testing.T) {
	for _, mode := range []string{"broken-download", "oversized-interruption", "broken-always", "read-denied", "wrong-hash"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			body := []byte("abcdef")
			size, sum := HashBytes(body)
			key := "runs/abcdefghijklmnop/publish/0-0/result.json"
			c := &unreliableS3{memoryS3: &memoryS3{t: t, objects: map[string][]byte{key: body}}, mode: mode}
			if mode == "wrong-hash" {
				_, sum = HashBytes([]byte("ghijkl"))
			}
			file, err := os.Create(filepath.Join(t.TempDir(), "output"))
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			err = ReadVerified(context.Background(), &S3{Client: c}, "mar-test", key, file, size, sum)
			want := 1
			if mode == "broken-download" || mode == "oversized-interruption" {
				want = 2
			}
			if mode == "broken-always" {
				want = 3
			}
			if c.gets != want || (err == nil) != (mode == "broken-download" || mode == "oversized-interruption") {
				t.Fatalf("gets=%d err=%v", c.gets, err)
			}
			if err == nil {
				file.Seek(0, io.SeekStart)
				got, _ := io.ReadAll(file)
				if !bytes.Equal(got, body) {
					t.Fatalf("duplicated/partial bytes %q", got)
				}
			}
		})
	}
}

func TestExactReadRecoversWithoutDuplicatingOutput(t *testing.T) {
	key := "runs/abcdefghijklmnop/prepare/result.json.gz"
	body := []byte(`{"hello":"world"}`)
	c := &unreliableS3{memoryS3: &memoryS3{t: t, objects: map[string][]byte{key: body}}, mode: "broken-download"}
	var output bytes.Buffer
	size, sum, err := (&S3{Client: c}).GetExact(context.Background(), "mar-test", key, &output, 1024)
	wantSize, wantSum := HashBytes(body)
	if err != nil || c.gets != 2 || size != wantSize || sum != wantSum || !bytes.Equal(output.Bytes(), body) {
		t.Fatalf("gets=%d body=%q err=%v", c.gets, output.Bytes(), err)
	}
}

func TestCancelledUploadDoesNotWrite(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := &unreliableS3{memoryS3: &memoryS3{t: t}}
	size, sum := HashBytes([]byte("a"))
	err := PutVerified(ctx, &S3{Client: c}, "mar-test", "runs/abcdefghijklmnop/publish/0-0/result.json", strings.NewReader("a"), size, sum, "text/plain")
	if !errors.Is(err, context.Canceled) || c.putsAttempted != 0 {
		t.Fatalf("puts=%d err=%v", c.putsAttempted, err)
	}
}

// expiringPutS3 ends the caller's budget while S3 answers the upload.
type expiringPutS3 struct {
	*memoryS3
	expire func()
	err    error
}

func (c *expiringPutS3) PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	c.expire()
	return nil, c.err
}

func TestUploadEndingWithCallerBudgetKeepsServiceDiagnosis(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      testevidence.APIError
		deadline bool
	}{
		{"transient failure unrecovered for lack of time", testevidence.APIError{Code: "ServiceUnavailable", Status: 503, RequestID: "upload-503"}, true},
		{"permanent denial is not relabeled", testevidence.APIError{Code: "AccessDenied", Status: 403, RequestID: "upload-403"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marker := errors.New("caller budget")
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			c := &expiringPutS3{memoryS3: &memoryS3{t: t, objects: map[string][]byte{}}, expire: func() { cancel(marker) }, err: tc.err}
			size, sum := HashBytes([]byte("a"))
			err := PutVerified(ctx, &S3{Client: c}, "mar-test", "runs/abcdefghijklmnop/prepare/result.json.gz", strings.NewReader("a"), size, sum, "application/json")
			if d, ok := ServiceDetails(err); !ok || d.RequestID != tc.err.RequestID || d.HTTPStatus != tc.err.Status {
				t.Fatalf("service diagnosis lost: %+v %v", d, err)
			}
			if errors.Is(err, context.Canceled) != tc.deadline || errors.Is(err, marker) != tc.deadline {
				t.Fatalf("caller budget classification = %v, want %v: %v", errors.Is(err, context.Canceled), tc.deadline, err)
			}
		})
	}
}

// An ambiguous upload failure under a prefix-conditioned ListBucket grant is
// resolved by the exact-key probe, so normal recovery never reads the absent
// object and never logs its 403 as an ERROR service_failure.
func TestAmbiguousUploadProbesBeforeReadingAbsentObject(t *testing.T) {
	logs := captureLogs(t)
	c := &unreliableS3{memoryS3: &memoryS3{t: t, objects: map[string][]byte{}}, mode: "conditioned-transient"}
	body := []byte("abcdef")
	size, sum := HashBytes(body)
	key := "runs/abcdefghijklmnop/publish/0-0/result.json"
	if err := PutVerified(context.Background(), &S3{Client: c}, "mar-test", key, bytes.NewReader(body), size, sum, "text/plain"); err != nil {
		t.Fatal(err)
	}
	if c.putsAttempted != 2 || c.gets != 0 || !bytes.Equal(c.objects[key], body) {
		t.Fatalf("puts=%d gets=%d", c.putsAttempted, c.gets)
	}
	for _, line := range strings.Split(strings.TrimSpace(logs()), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		if record["msg"] == "service_failure" && record["aws_operation"] == "GetObject" {
			t.Fatalf("recovery read the absent object: %v", record)
		}
		if record["msg"] == "operation_recovered" && record["operation"] != "s3_upload" {
			t.Fatalf("unexpected recovery record: %v", record)
		}
	}
}

// A retried storage failure names its object: operation_failed and
// operation_recovered carry the key as a field, and each record holds it once.
func TestRetriedStorageFailureNamesTheObjectKey(t *testing.T) {
	logs := captureLogs(t)
	c := &unreliableS3{memoryS3: &memoryS3{t: t, objects: map[string][]byte{}}, mode: "conditioned-transient"}
	body := []byte("abcdef")
	size, sum := HashBytes(body)
	key := "runs/abcdefghijklmnop/publish/0-0/result.json"
	if err := PutVerified(context.Background(), &S3{Client: c}, "mar-test", key, bytes.NewReader(body), size, sum, "text/plain"); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(logs()), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		msg, _ := record["msg"].(string)
		if msg != "operation_failed" && msg != "operation_recovered" && msg != "service_failure" {
			continue
		}
		seen[msg] = true
		if record["key"] != key || strings.Count(line, `"key":`) != 1 {
			t.Fatalf("%s does not name the object once: %s", msg, line)
		}
	}
	if !seen["operation_failed"] || !seen["operation_recovered"] || !seen["service_failure"] {
		t.Fatalf("records = %v, logs:\n%s", seen, logs())
	}
}

// serviceFailureLevels returns the level and expected_failure flag of each
// service_failure record, in order.
func serviceFailureLevels(t *testing.T, logs string) []string {
	t.Helper()
	var got []string
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		if record["msg"] != "service_failure" {
			continue
		}
		level, _ := record["level"].(string)
		if expected, _ := record["expected_failure"].(bool); expected {
			level += " expected"
		}
		got = append(got, level)
	}
	return got
}

// A service failure on an attempt the retry loop repeats logs DEBUG, so an
// operation that later recovers raises no ERROR; the final attempt keeps the
// caller's hint (or ERROR without one), and a caller's own predicate still
// applies on the attempts the loop adds its hint to.
func TestRetriedAttemptsLogServiceFailuresAtTheirRetryLevel(t *testing.T) {
	denials := func(err error) bool {
		d, ok := ServiceDetails(err)
		return ok && d.HTTPStatus == 403
	}
	for _, tc := range []struct {
		name, mode string
		hint       func(context.Context) context.Context
		want       []string
	}{
		{name: "recovered upload", mode: "transient", want: []string{"DEBUG expected"}},
		{name: "exhausted upload", mode: "exhausted", want: []string{"DEBUG expected", "DEBUG expected", "ERROR"}},
		{name: "caller hint kept on the final attempt", mode: "exhausted",
			hint: func(ctx context.Context) context.Context { return WithExpectedFailureLevel(ctx, slog.LevelWarn) },
			want: []string{"DEBUG expected", "DEBUG expected", "WARN expected"}},
		{name: "deterministic denial", mode: "denied", want: []string{"ERROR"}},
		{name: "caller predicate kept on a retryable attempt", mode: "denied",
			hint: func(ctx context.Context) context.Context { return WithExpectedFailure(ctx, slog.LevelWarn, denials) },
			want: []string{"WARN expected"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			c := &unreliableS3{memoryS3: &memoryS3{t: t, objects: map[string][]byte{}}, mode: tc.mode}
			body := []byte("abcdef")
			size, sum := HashBytes(body)
			ctx := context.Background()
			if tc.hint != nil {
				ctx = tc.hint(ctx)
			}
			_ = PutVerified(ctx, &S3{Client: c}, "mar-test", "runs/abcdefghijklmnop/publish/0-0/result.json", bytes.NewReader(body), size, sum, "text/plain")
			if got := serviceFailureLevels(t, logs()); strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("service_failure levels = %v, want %v\n%s", got, tc.want, logs())
			}
		})
	}
}

func TestRecoveredReadsLogInterruptedAttemptsAtDebug(t *testing.T) {
	logs := captureLogs(t)
	key := "runs/abcdefghijklmnop/prepare/result.json.gz"
	body := []byte(`{"hello":"world"}`)
	c := &unreliableS3{memoryS3: &memoryS3{t: t, objects: map[string][]byte{key: body}}, mode: "broken-download"}
	if _, _, err := (&S3{Client: c}).GetExact(context.Background(), "mar-test", key, io.Discard, 1024); err != nil {
		t.Fatal(err)
	}
	if got := serviceFailureLevels(t, logs()); len(got) != 1 || got[0] != "DEBUG expected" {
		t.Fatalf("GetExact service_failure levels = %v\n%s", got, logs())
	}

	logs = captureLogs(t)
	c = &unreliableS3{memoryS3: &memoryS3{t: t, objects: map[string][]byte{key: body}}, mode: "broken-always"}
	size, sum := HashBytes(body)
	file, err := os.Create(filepath.Join(t.TempDir(), "output"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := ReadVerified(context.Background(), &S3{Client: c}, "mar-test", key, file, size, sum); err == nil {
		t.Fatal("interrupted download reported success")
	}
	if got := serviceFailureLevels(t, logs()); strings.Join(got, ",") != "DEBUG expected,DEBUG expected,ERROR" {
		t.Fatalf("ReadVerified service_failure levels = %v\n%s", got, logs())
	}
}
