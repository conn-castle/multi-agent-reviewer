package launchreconcile

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

// fakeS3 is the SDK surface beneath the production artifacts.S3 store, so these
// tests exercise the store's own error shaping, not a test double of it.
type fakeS3 struct {
	objects map[string][]byte
	putErr  map[string]error
	// putRace commits these bytes as a concurrent writer would, then answers
	// the conditional write with PreconditionFailed.
	putRace map[string][]byte
	getErr  map[string]error
	// stall blocks GetObject of this key until the caller's context ends.
	stall string
}

func newFakeS3(objects map[string][]byte) *fakeS3 {
	return &fakeS3{objects: objects, putErr: map[string]error{}, putRace: map[string][]byte{}, getErr: map[string]error{}}
}

func (f *fakeS3) HeadBucket(context.Context, *s3.HeadBucketInput, ...func(*s3.Options)) (*s3.HeadBucketOutput, error) {
	return &s3.HeadBucketOutput{}, nil
}

func (f *fakeS3) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	key := aws.ToString(in.Key)
	if err := f.putErr[key]; err != nil {
		return nil, err
	}
	if raced, ok := f.putRace[key]; ok {
		f.objects[key] = raced
	}
	if _, exists := f.objects[key]; exists {
		return nil, testAPIError{code: "PreconditionFailed", status: 412}
	}
	body, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	f.objects[key] = body
	return &s3.PutObjectOutput{}, nil
}

func (f *fakeS3) GetObject(ctx context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	key := aws.ToString(in.Key)
	if key == f.stall {
		<-ctx.Done()
		return nil, fmt.Errorf("operation error S3: GetObject: %w", ctx.Err())
	}
	if err := f.getErr[key]; err != nil {
		return nil, err
	}
	body, ok := f.objects[key]
	if !ok {
		return nil, testAPIError{code: "NoSuchKey", status: 404}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(body))}, nil
}

func (f *fakeS3) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	var keys []string
	for key := range f.objects {
		if strings.HasPrefix(key, aws.ToString(in.Prefix)) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	out := &s3.ListObjectsV2Output{}
	if len(keys) > 0 {
		out.Contents = []s3types.Object{{Key: aws.String(keys[0])}}
	}
	return out, nil
}

// stallingStore returns the bare context error from GetExact, the shape of a
// store that does not describe a context expiry as a storage failure.
type stallingStore struct {
	*memoryStore
	key string
}

func (s stallingStore) GetExact(ctx context.Context, bucket, key string, dest io.Writer, max int64) (int64, string, error) {
	if key == s.key {
		<-ctx.Done()
		return 0, "", ctx.Err()
	}
	return s.memoryStore.GetExact(ctx, bucket, key, dest, max)
}

func invokeLambda(ctx context.Context, r Reconciler, event Event) (Result, error) {
	raw, err := json.Marshal(event)
	if err != nil {
		panic(err)
	}
	out, err := lambda.NewHandler(r.HandleRaw).Invoke(ctx, raw)
	if err != nil {
		return Result{}, err
	}
	var result Result
	if decodeErr := json.Unmarshal(out, &result); decodeErr != nil {
		panic(decodeErr)
	}
	return result, nil
}

// aws-lambda-go reports a pointer error's element type name as errorType.
func errorType(err error) string { return reflect.TypeOf(err).Elem().Name() }

// A storage call that hangs until the Lambda deadline must end early enough to
// return the retryable type and retain its failure record, instead of letting
// the sandbox time out (Sandbox.Timedout is not retried).
func TestHandleRawRetriesWorkCutOffByTheHandlerDeadline(t *testing.T) {
	for _, tc := range []struct {
		name    string
		store   func(*memoryStore, Event) (artifacts.Store, func() string)
		service map[string]any
	}{
		{name: "production store read hangs", store: func(m *memoryStore, e Event) (artifacts.Store, func() string) {
			client := newFakeS3(m.objects)
			client.stall = "runs/" + e.RunID + "/run-manifest.json"
			return &artifacts.S3{Client: client}, func() string { return diagnosticIn(t, client.objects) }
		}, service: map[string]any{"service": "S3", "operation": "GetObject", "transport": "timeout"}},
		{name: "store returns the bare context error", store: func(m *memoryStore, e Event) (artifacts.Store, func() string) {
			return stallingStore{memoryStore: m, key: "runs/" + e.RunID + "/run-manifest.json"}, func() string { return retainedDiagnostic(t, m) }
		}, service: map[string]any{"service": "unavailable", "transport": "timeout"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memory, event := fixture(t)
			store, retained := tc.store(memory, event)
			remaining := 2
			event.RetriesRemaining = &remaining
			parent := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "lambda-request-9"})
			// The Lambda deadline leaves 150ms of work before the reserve.
			ctx, cancel := context.WithTimeout(parent, deadlineReserve+150*time.Millisecond)
			defer cancel()
			logs := captureReconcileLogs(t)
			_, err := invokeLambda(ctx, Reconciler{Store: store, ECR: fakeECR{}}, event)
			if err == nil || errorType(err) != "ReconciliationTransient" {
				t.Fatalf("hung storage call was not retryable: %T %v", err, err)
			}
			if ctx.Err() != nil {
				t.Fatal("handler did not return before the Lambda deadline")
			}
			if !strings.Contains(err.Error(), "canonical run manifest could not be verified") || !strings.Contains(err.Error(), "reason=handler_deadline") {
				t.Fatalf("transient message lost its classification: %v", err)
			}
			record := logs.one(t, "provider_reconciliation_failure")
			assertFields(t, record, map[string]any{"level": "WARN", "phase": "canonical_run", "code": "run_manifest_read_failed", "retryable": true,
				"reason": "handler_deadline", "retries_remaining": float64(2), "lambda_request_id": "lambda-request-9"})
			service, _ := record["service"].(map[string]any)
			assertFields(t, service, tc.service)
			diagnostic := retained()
			if !strings.Contains(diagnostic, `"transport":"timeout"`) || !strings.Contains(diagnostic, `"code":"run_manifest_read_failed"`) {
				t.Fatalf("failure record was not retained after the deadline: %s", diagnostic)
			}
		})
	}
}

// A deterministic failure that merely happens near the deadline stays
// deterministic: only a failure caused by the expiry is retried.
func TestHandleRawKeepsDeterministicFailuresNearTheDeadline(t *testing.T) {
	store, event := fixture(t)
	event.Error = "States.Timeout"
	ctx, cancel := context.WithTimeout(context.Background(), deadlineReserve-time.Second)
	defer cancel()
	_, err := invokeLambda(ctx, Reconciler{Store: store, ECR: fakeECR{}}, event)
	if err == nil || errorType(err) == "ReconciliationTransient" {
		t.Fatalf("deterministic failure became retryable: %T %v", err, err)
	}
}

// Concurrent invocations for one attempt race on the immutable manifest. An S3
// 409 conflict, or a failed readback of the winner's object, can succeed on
// retry and must be retried; only a verified content mismatch is final.
func TestHandleRawRetriesUnsettledManifestRaces(t *testing.T) {
	for _, tc := range []struct {
		name, phase, code, serviceCode string
		setup                          func(*fakeS3, string)
		transient                      bool
	}{
		{name: "conditional write conflict", phase: "provider_manifest_persistence", code: "manifest_write_failed", serviceCode: "ConditionalRequestConflict", transient: true,
			setup: func(c *fakeS3, key string) {
				c.putErr[key] = &smithy.GenericAPIError{Code: "ConditionalRequestConflict", Message: "sensitive-detail"}
			}},
		{name: "winner readback fails", phase: "provider_manifest_persistence", code: "conflict_verification_failed", serviceCode: "ServiceUnavailable", transient: true,
			setup: func(c *fakeS3, key string) {
				c.putRace[key] = []byte("{}")
				c.getErr[key] = testAPIError{code: "ServiceUnavailable", status: 503}
			}},
		{name: "winner content differs", phase: "provider_manifest_validation", code: "conflicting_existing_manifest",
			setup: func(c *fakeS3, key string) { c.putRace[key] = []byte("{}") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memory, event := fixture(t)
			event.LaunchAttempt = maxLaunchTry
			client := newFakeS3(memory.objects)
			key, _ := artifacts.AttemptKey(event.RunID, event.Provider, event.ProviderAttemptID, "manifest.json")
			tc.setup(client, key)
			r := Reconciler{Store: &artifacts.S3{Client: client}, ECR: fakeECR{notFound: true}}
			logs := captureReconcileLogs(t)
			_, err := invokeLambda(context.Background(), r, event)
			if err == nil || (errorType(err) == "ReconciliationTransient") != tc.transient {
				t.Fatalf("errorType=%T transient=%v: %v", err, tc.transient, err)
			}
			if strings.Contains(err.Error(), "sensitive-detail") || strings.Contains(logs.raw(), "sensitive-detail") {
				t.Fatalf("service text leaked: %v %s", err, logs.raw())
			}
			record := logs.one(t, "provider_reconciliation_failure")
			assertFields(t, record, map[string]any{"level": "ERROR", "phase": tc.phase, "code": tc.code, "retryable": tc.transient})
			if !tc.transient {
				return
			}
			if service, _ := record["service"].(map[string]any); service["code"] != tc.serviceCode {
				t.Fatalf("service diagnosis lost: %v", record)
			}
			// The retry sees the settled race and completes.
			delete(client.putErr, key)
			delete(client.getErr, key)
			delete(client.putRace, key)
			delete(client.objects, key)
			if result, err := invokeLambda(context.Background(), r, event); err != nil || result.Status != "recorded" {
				t.Fatalf("retry did not complete: %+v %v", result, err)
			}
		})
	}
}

// A retryable failure the workflow will retry again is WARN; the final (or
// unknown) attempt and every deterministic failure stay ERROR.
func TestHandleRawFailureLevelFollowsRemainingRetries(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		remaining *int
		level     string
	}{
		{name: "retryable with retries left", err: testAPIError{code: "SlowDown", status: 503}, remaining: ptr(1), level: "WARN"},
		{name: "retryable on the final attempt", err: testAPIError{code: "SlowDown", status: 503}, remaining: ptr(0), level: "ERROR"},
		{name: "retryable with unknown retries", err: testAPIError{code: "SlowDown", status: 503}, level: "ERROR"},
		{name: "deterministic with retries left", err: testAPIError{code: "AccessDenied", status: 403}, remaining: ptr(3), level: "ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, event := fixture(t)
			key, _ := artifacts.AttemptKey(event.RunID, event.Provider, event.ProviderAttemptID, "manifest.json")
			store.getErr[key] = tc.err
			event.RetriesRemaining = tc.remaining
			logs := captureReconcileLogs(t)
			if _, err := invokeLambda(context.Background(), Reconciler{Store: store, ECR: fakeECR{}}, event); err == nil {
				t.Fatal("storage failure succeeded")
			}
			record := logs.one(t, "provider_reconciliation_failure")
			assertFields(t, record, map[string]any{"level": tc.level})
			if got, ok := record["retries_remaining"]; (tc.remaining != nil) != ok || ok && got != float64(*tc.remaining) {
				t.Fatalf("retries_remaining=%v in %v", got, record)
			}
		})
	}
}

// The store's own service_failure record follows the same rule: only an S3
// failure the reconciler would retry, with retries left, is lowered to WARN
// (and marked expected_failure); a denial with retries left and a retryable
// failure on the final or unknown attempt stay ERROR.
func TestServiceFailureLevelFollowsRetryabilityAndRemainingRetries(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		remaining *int
		level     string
		expected  bool
	}{
		{name: "retryable with retries left", err: testAPIError{code: "SlowDown", status: 503}, remaining: ptr(2), level: "WARN", expected: true},
		{name: "retryable on the final attempt", err: testAPIError{code: "SlowDown", status: 503}, remaining: ptr(0), level: "ERROR"},
		{name: "retryable with unknown retries", err: testAPIError{code: "SlowDown", status: 503}, level: "ERROR"},
		{name: "denial with retries left", err: testAPIError{code: "AccessDenied", status: 403}, remaining: ptr(3), level: "ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memory, event := fixture(t)
			client := newFakeS3(memory.objects)
			key := "runs/" + event.RunID + "/run-manifest.json"
			client.getErr[key] = tc.err
			event.RetriesRemaining = tc.remaining
			logs := captureReconcileLogs(t)
			if _, err := invokeLambda(context.Background(), Reconciler{Store: &artifacts.S3{Client: client}, ECR: fakeECR{}}, event); err == nil {
				t.Fatal("storage failure succeeded")
			}
			found := 0
			for _, line := range bytes.Split(bytes.TrimSpace([]byte(logs.raw())), []byte("\n")) {
				var record map[string]any
				if err := json.Unmarshal(line, &record); err != nil {
					t.Fatalf("log line is not JSON: %s", line)
				}
				if record["msg"] != "service_failure" || record["key"] != key {
					continue
				}
				found++
				if record["level"] != tc.level || (record["expected_failure"] == true) != tc.expected {
					t.Fatalf("service_failure = %v", record)
				}
			}
			if found == 0 {
				t.Fatalf("no service_failure record for %s: %s", key, logs.raw())
			}
			assertFields(t, logs.one(t, "provider_reconciliation_failure"), map[string]any{"level": tc.level})
		})
	}
}

func ptr(v int) *int { return &v }

func diagnosticIn(t *testing.T, objects map[string][]byte) string {
	t.Helper()
	for key, body := range objects {
		if strings.Contains(key, "/evidence/reconciliation-failures/") {
			return string(body)
		}
	}
	t.Fatal("reconciliation failure diagnostic was not retained")
	return ""
}

// A launch-evidence write that loses a race is resolved by reading the
// winner back: an unreadable winner and a winner for another execution are
// distinct, deterministic failures.
func TestHandleRawClassifiesLaunchEvidenceRaces(t *testing.T) {
	// The evidence a first invocation would retain for this terminal task.
	seed, seedEvent := fixture(t)
	if _, err := (Reconciler{Store: seed, ECR: fakeECR{}}).Handle(context.Background(), seedEvent); err != nil {
		t.Fatal(err)
	}
	evidenceKey, _ := artifacts.RunKey(seedEvent.RunID, "providers/antigravity/review/"+seedEvent.ProviderAttemptID+"/evidence/launch/0.json")
	var evidence map[string]any
	if err := json.Unmarshal(seed.objects[evidenceKey], &evidence); err != nil {
		t.Fatal(err)
	}
	evidence["execution_arn"] = "arn:aws:states:us-east-1:123456789012:execution:review:other"
	conflicting, _ := json.Marshal(evidence)
	for _, tc := range []struct {
		name, code, detail string
		setup              func(*fakeS3)
	}{
		{name: "winner unreadable", code: "conflict_verification_failed", detail: "launch evidence conflict could not be verified", setup: func(c *fakeS3) {
			c.putRace[evidenceKey] = conflicting
			c.getErr[evidenceKey] = testAPIError{code: "AccessDenied", status: 403}
		}},
		{name: "winner for another execution", code: "conflicting_existing_evidence", detail: "existing launch evidence conflicts with the terminal task", setup: func(c *fakeS3) {
			c.putRace[evidenceKey] = conflicting
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memory, event := fixture(t)
			client := newFakeS3(memory.objects)
			tc.setup(client)
			logs := captureReconcileLogs(t)
			_, err := invokeLambda(context.Background(), Reconciler{Store: &artifacts.S3{Client: client}, ECR: fakeECR{}}, event)
			if err == nil || errorType(err) == "ReconciliationTransient" {
				t.Fatalf("race was not a deterministic failure: %T %v", err, err)
			}
			phase := "launch_evidence_validation"
			if tc.code == "conflict_verification_failed" {
				phase = "launch_evidence_persistence"
			}
			assertFields(t, logs.one(t, "provider_reconciliation_failure"), map[string]any{"level": "ERROR", "phase": phase, "code": tc.code, "detail": tc.detail, "retryable": false})
		})
	}
}

func TestHandleRawRejectsOversizedRequest(t *testing.T) {
	logs := captureReconcileLogs(t)
	raw := json.RawMessage(`{"run_id":"` + strings.Repeat("a", artifacts.MaxManifestBytes) + `"}`)
	_, err := (Reconciler{Store: &memoryStore{objects: map[string][]byte{}, getErr: map[string]error{}}, ECR: fakeECR{}}).HandleRaw(context.Background(), raw)
	if err == nil || err.Error() != "launch reconciliation request exceeds the size limit" {
		t.Fatalf("oversized request: %v", err)
	}
	assertFields(t, logs.one(t, "provider_reconciliation_failure"), map[string]any{"level": "ERROR", "phase": "request", "code": "invalid_request", "detail": "launch reconciliation request exceeds the size limit", "run_id": ""})
}

// A service_failure logged by the store joins the reconciliation it served.
func TestServiceFailureRecordsCarryReconciliationCorrelation(t *testing.T) {
	memory, event := fixture(t)
	client := newFakeS3(memory.objects)
	evidenceKey, _ := artifacts.RunKey(event.RunID, "providers/antigravity/review/"+event.ProviderAttemptID+"/evidence/launch/0.json")
	client.putErr[evidenceKey] = testAPIError{code: "AccessDenied", status: 403}
	logs := captureReconcileLogs(t)
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "lambda-request-7"})
	if _, err := invokeLambda(ctx, Reconciler{Store: &artifacts.S3{Client: client}, ECR: fakeECR{}}, event); err == nil {
		t.Fatal("denied evidence write succeeded")
	}
	assertFields(t, logs.one(t, "service_failure"), map[string]any{"level": "ERROR", "operation": "PutObject", "key": evidenceKey, "error_code": "AccessDenied", "run_id": event.RunID, "reviewer_id": event.Provider,
		"provider": event.Provider, "provider_attempt_id": event.ProviderAttemptID, "launch_attempt": float64(event.LaunchAttempt), "execution_arn": event.ExecutionARN, "lambda_request_id": "lambda-request-7"})
}
