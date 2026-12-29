package recorder

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"path"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/taskproof"
)

const (
	account         = "123456789012"
	region          = "us-east-1"
	arnBase         = "arn:aws:"
	regionAccount   = region + ":" + account
	cluster         = arnBase + "ecs:" + regionAccount + ":cluster/review"
	taskPrefix      = arnBase + "ecs:" + regionAccount + ":task/review/"
	familyPrefix    = arnBase + "ecs:" + regionAccount + ":task-definition/"
	statePrefix     = arnBase + "states:" + regionAccount
	testQueue       = arnBase + "sqs:" + regionAccount + ":review-recorder"
	testBucket      = "test-artifacts"
	review          = "ReviewMachine49B6703C-j2EExb6HMc0p"
	canary          = "ResumeCanaryMachine-456"
	runID           = "abcdefghijklmnop"
	executionARN    = statePrefix + ":execution:" + review + ":" + runID
	task            = taskPrefix + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testMessageID   = "receive-1"
	testMaxReceives = 7
)

var testFamilies = map[string]uint8{
	"native-review": 3, "native-extract": 3, "native-normalize": 3,
	"fixture-review": 3, "fixture-extract": 3, "fixture-normalize": 3,
	"prepare": 3, "finalize": 3,
}

func testInput() cloudstage.PrepareRequest {
	return cloudstage.PrepareRequest{
		RunID: runID, Repository: "acme/widget", PullNumber: 7, Bucket: testBucket,
		ConsolidationAttemptID: "ponmlkjihgfedcba",
		Providers:              []cloudstage.ProviderWork{{Provider: "grok", ProviderAttemptID: "aaaaaaaaaaaaaaaa"}},
	}
}

type awsTransport struct {
	t                                          *testing.T
	open, flip, registered                     bool
	stallPut, uncertainPut, rejectRegistration bool
	loseRegistration, failPut, failFinish      bool
	dropRegistration                           bool
	raceBody                                   string
	readBackError                              int
	readBackCode                               string
	notBefore                                  string
	writer                                     string
	operations                                 []string
	objectPuts                                 []string
	writes                                     int
	putFault                                   func(*http.Request) (*http.Response, error)
	losePutResponse                            bool
	objects                                    map[string][]byte
	describe                                   func(int) (int, string)
	history                                    func(int) *http.Response
	descriptions, pages                        int
}

// cleanupKey accepts cleanup of this attempt's writer. After an unknown
// registration outcome the runtime cleans up a row that may not exist, and
// DynamoDB reads and deletes an absent item successfully.
func (f *awsTransport) cleanupKey(key map[string]any) {
	f.t.Helper()
	writer, _ := key["sk"].(map[string]any)["S"].(string)
	if key["pk"].(map[string]any)["S"] != "lifecycle-writer" || !strings.HasPrefix(writer, "writer/lambda-attempt-") ||
		(f.registered && writer != f.writer) {
		f.t.Fatalf("cleanup named another writer: %v", key)
	}
}

func (f *awsTransport) Do(req *http.Request) (*http.Response, error) {
	operation := path.Ext(req.Header.Get("X-Amz-Target"))
	if req.URL.Host == testBucket+".s3."+region+".amazonaws.com" {
		return f.object(req)
	}
	f.t.Helper()
	var input map[string]any
	if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
		f.t.Fatalf("decode %s request: %v", operation, err)
	}
	switch operation {
	case ".GetItem":
		if input["ConsistentRead"] != true {
			f.t.Fatalf("gate/writer lookup is not strongly consistent: %v", input)
		}
		key := input["Key"].(map[string]any)
		switch key["pk"].(map[string]any)["S"] {
		case "lifecycle":
			f.operations = append(f.operations, "gate")
			return response(200, fmt.Sprintf(`{"Item":{"writers_open":{"BOOL":%t}}}`, f.open)), nil
		case "lifecycle-writer":
			f.cleanupKey(key)
			f.operations = append(f.operations, "finish-read")
			return response(200, "{}"), nil
		}
	case ".TransactWriteItems":
		items := input["TransactItems"].([]any)
		switch len(items) {
		case 2:
			f.operations = append(f.operations, "register")
			check := items[0].(map[string]any)["ConditionCheck"].(map[string]any)
			key := check["Key"].(map[string]any)
			if check["ExpressionAttributeNames"].(map[string]any)["#gate"] != "writers_open" ||
				key["pk"].(map[string]any)["S"] != "lifecycle" || key["sk"].(map[string]any)["S"] != "control" {
				f.t.Fatalf("registration does not atomically check writers_open: %v", check)
			}
			put := items[1].(map[string]any)["Put"].(map[string]any)["Item"].(map[string]any)
			f.notBefore = put["not_before"].(map[string]any)["N"].(string)
			f.writer = put["sk"].(map[string]any)["S"].(string)
			if !strings.HasPrefix(f.writer, "writer/lambda-attempt-") || put["pk"].(map[string]any)["S"] != "lifecycle-writer" {
				f.t.Fatalf("recorder registered the wrong ownership: %v", put)
			}
			if f.flip {
				f.open = false
				return response(400, `{"__type":"TransactionCanceledException","CancellationReasons":[{"Code":"ConditionalCheckFailed"}]}`), nil
			}
			if f.rejectRegistration {
				return response(400, `{"__type":"UnrecognizedClientException","message":"PRIVATE registration result"}`), nil
			}
			if f.dropRegistration {
				return nil, io.ErrUnexpectedEOF
			}
			f.registered = true
			if f.loseRegistration {
				return nil, io.ErrUnexpectedEOF
			}
			return response(200, "{}"), nil
		case 1:
			f.operations = append(f.operations, "finish")
			f.cleanupKey(items[0].(map[string]any)["Delete"].(map[string]any)["Key"].(map[string]any))
			if f.failFinish {
				return response(400, `{"__type":"AccessDeniedException"}`), nil
			}
			f.registered = false
			return response(200, "{}"), nil
		}
	case ".DescribeExecution":
		f.operations = append(f.operations, "describe")
		f.descriptions++
		status, body := f.describe(f.descriptions)
		return response(status, body), nil
	case ".GetExecutionHistory":
		f.operations = append(f.operations, "history")
		if input["includeExecutionData"] != true || input["maxResults"] != float64(50) || input["reverseOrder"] == true {
			f.t.Fatalf("unexpected history read parameters: %v", input)
		}
		f.pages++
		if f.pages > 1 && input["nextToken"] != fmt.Sprintf("page-%d", f.pages) {
			f.t.Fatalf("wrong page token: %v", input)
		}
		return f.history(f.pages), nil
	}
	f.t.Fatalf("unexpected AWS operation %s %s %s", req.Method, req.URL.Host, operation)
	return nil, nil
}

func (f *awsTransport) object(req *http.Request) (*http.Response, error) {
	key := strings.TrimPrefix(req.URL.Path, "/")
	switch req.Method {
	case http.MethodPut:
		f.operations = append(f.operations, "put")
		f.objectPuts = append(f.objectPuts, key)
		if !f.registered || !f.open {
			f.t.Fatal("unguarded AWS PUT")
		}
		if req.Header.Get("If-None-Match") != "*" {
			f.t.Fatal("nonconditional AWS PUT")
		}
		if f.failPut {
			return response(403, "<Error><Code>AccessDenied</Code></Error>"), nil
		}
		if f.stallPut {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		if f.putFault != nil {
			if resp, err := f.putFault(req); resp != nil || err != nil {
				return resp, err
			}
		}
		if f.raceBody != "" {
			f.objects[key] = []byte(f.raceBody)
			f.raceBody = ""
			f.writes++
			return response(409, "<Error><Code>ConditionalRequestConflict</Code></Error>"), nil
		}
		if f.objects[key] != nil {
			return response(412, "<Error><Code>PreconditionFailed</Code></Error>"), nil
		}
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		f.writes++
		f.objects[key] = body
		if f.losePutResponse {
			return nil, io.ErrUnexpectedEOF
		}
		if f.uncertainPut {
			<-req.Context().Done()
			return nil, context.DeadlineExceeded
		}
		return response(200, ""), nil
	case http.MethodGet:
		if req.URL.Query().Get("list-type") == "2" {
			prefix := req.URL.Query().Get("prefix")
			description := prefix == storedDescriptionKey
			if !description {
				f.operations = append(f.operations, "probe-end")
			}
			if !description && (!strings.HasPrefix(prefix, "runs/"+runID+"/execution-end/0-") ||
				!strings.HasSuffix(prefix, ".json")) || req.URL.Query().Get("max-keys") != "1" {
				f.t.Fatalf("unexpected existence probe: %v", req.URL.Query())
			}
			body := "<ListBucketResult>"
			if _, found := f.objects[prefix]; found {
				body += "<Contents><Key>" + prefix + "</Key></Contents>"
			}
			return response(200, body+"</ListBucketResult>"), nil
		}
		f.operations = append(f.operations, "read-back")
		if f.readBackError != 0 {
			code := f.readBackCode
			if code == "" {
				code = "SlowDown"
			}
			return response(f.readBackError, "<Error><Code>"+code+"</Code><Message>PRIVATE</Message></Error>"), nil
		}
		if f.objects[key] == nil {
			f.t.Fatal("read back a missing object")
		}
		return response(200, string(f.objects[key])), nil
	default:
		f.t.Fatalf("unexpected object call %s", req.Method)
		return nil, nil
	}
}

func response(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
		ContentLength: int64(len(body)), Body: io.NopCloser(strings.NewReader(body)),
	}
}

func jsonBytes(t *testing.T, v any) []byte {
	t.Helper()
	body, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func startHandler(t *testing.T) (lambda.Handler, *awsTransport, *bytes.Buffer) {
	t.Helper()
	f := &awsTransport{t: t, open: true, objects: map[string][]byte{}}
	env := map[string]string{
		"MAR_BUCKET": testBucket, "MAR_CLUSTER_ARN": cluster, "MAR_RECORDER_QUEUE_ARN": testQueue,
		"MAR_LIFECYCLE_TABLE": "test-table", "MAR_RECORDER_MAX_RECEIVE_COUNT": strconv.Itoa(testMaxReceives),
		"MAR_RECORDER_NAMESPACE": string(jsonBytes(t, map[string]any{
			"machines": []string{machineARN(review), machineARN(canary)},
			"families": testFamilies,
		})),
	}
	cfg := aws.Config{
		Region: region, HTTPClient: f, Credentials: credentials.NewStaticCredentialsProvider("synthetic", "synthetic", ""),
	}
	handler, err := New(cfg, func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "review-recorder"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return handler, f, &logs
}

func invoke(t *testing.T, h lambda.Handler, body string, deadline time.Time, retry bool) {
	t.Helper()
	invokeAtReceive(t, h, body, deadline, 3, retry)
}

// invokeAtReceive sends the message with receiveCount as its receive count,
// or without the attribute when receiveCount is negative.
func invokeAtReceive(t *testing.T, h lambda.Handler, body string, deadline time.Time, receiveCount int, retry bool) {
	t.Helper()
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	ctx = lambdacontext.NewContext(ctx, &lambdacontext.LambdaContext{AwsRequestID: "lambda-attempt"})
	attributes := map[string]string{}
	if receiveCount >= 0 {
		attributes["ApproximateReceiveCount"] = strconv.Itoa(receiveCount)
	}
	batch := events.SQSEvent{Records: []events.SQSMessage{{
		MessageId: testMessageID, EventSource: "aws:sqs", EventSourceARN: testQueue,
		Attributes: attributes, Body: body,
	}}}
	out, err := h.Invoke(ctx, jsonBytes(t, batch))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"batchItemFailures":[]}`
	if retry {
		want = `{"batchItemFailures":[{"itemIdentifier":"receive-1"}]}`
	}
	if string(out) != want {
		t.Fatalf("batch response %s, want %s", out, want)
	}
}

func assertLog(t *testing.T, logs *bytes.Buffer, operation string) {
	t.Helper()
	assertDeliveryLog(t, logs, operation, false)
}

func assertDeliveryLog(t *testing.T, logs *bytes.Buffer, operation string, retry bool) map[string]any {
	t.Helper()
	// Phase records are this branch's Info trail; the outcome rules apply to
	// the other records.
	outcomeLogs := logctxtest.Without(t, logs.Bytes(), "work_phase")
	if operation == "" {
		if len(outcomeLogs) != 0 {
			t.Fatalf("expected no outcome logs, got %s", logs.String())
		}
		return nil
	}
	level := "ERROR"
	if retry {
		level = "WARN"
	}
	return assertFailureLog(t, logs, operation, level, 3)
}

// maxFailureLine bounds a review_recorder_failed line, which the queue can
// repeat for every delivery of a message.
const maxFailureLine = 1024

// assertFailureLog wants one bounded line. A negative receiveCount wants no
// receive_count field.
func assertFailureLog(t *testing.T, logs *bytes.Buffer, operation, level string, receiveCount int) map[string]any {
	t.Helper()
	var entry map[string]any
	outcomeLogs := logctxtest.Without(t, logs.Bytes(), "work_phase")
	err := json.Unmarshal(outcomeLogs, &entry)
	count, counted := entry["receive_count"]
	if err != nil || len(outcomeLogs) > maxFailureLine ||
		entry["level"] != level || entry["msg"] != "review_recorder_failed" ||
		entry["operation"] != operation || (receiveCount < 0 && counted) || (receiveCount >= 0 && count != float64(receiveCount)) ||
		strings.Contains(logs.String(), "PRIVATE") {
		t.Fatalf("wanted one bounded %s for %s, got %s (%v)", level, operation, logs.String(), err)
	}
	return entry
}

func machineARN(name string) string { return statePrefix + ":stateMachine:" + name }

func renderEvent(t *testing.T, source, kind string, detail map[string]any) string {
	t.Helper()
	return string(jsonBytes(t, map[string]any{
		"version": "0", "id": "5121d1c6-be39-5ca1-d9bd-457b76fa45b9", "source": source, "detail-type": kind,
		"region": region, "account": account, "time": "2026-11-20T20:22:00Z", "detail": detail,
	}))
}

func ecsDetail(name, family, taskARN string) map[string]any {
	return map[string]any{
		"clusterArn": cluster, "taskArn": taskARN, "group": statePrefix + ":execution:" + name + ":" + runID,
		"taskDefinitionArn": familyPrefix + family + ":73", "lastStatus": "STOPPED", "desiredStatus": "STOPPED",
		"stoppedAt": "2026-11-20T21:21:00+01:00", "createdAt": "2026-11-20T21:20:00+01:00",
		"stopCode": "EssentialContainerExited", "stoppedReason": "Essential container in task exited",
		"containers": []map[string]any{{"name": "host", "exitCode": 0, "reason": "CannotPullContainerError: private \"quotes\" and PRIVATE"}},
		"overrides":  map[string]any{"token": "PRIVATE"},
	}
}

func stopEvent(t *testing.T, detail map[string]any) string {
	return renderEvent(t, "aws.ecs", "ECS Task State Change", detail)
}

func TestRecorderRetriesConditionalPut(t *testing.T) {
	for _, tc := range []struct {
		name      string
		committed bool
		end       bool
	}{
		{name: "connection lost before commit"},
		{name: "connection lost after commit", committed: true},
		{name: "retryable service error on execution end", end: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f, logs := startHandler(t)
			body, key := stopEvent(t, ecsDetail(review, "native-review", task)), taskproof.ReportKey(task)
			if tc.end {
				describes(t, f, description(t, review, executionARN, "SUCCEEDED", testInput()))
				f.history = func(int) *http.Response {
					return page(t, 0, timedEvent(1, 0, "ExecutionStarted", endStart),
						timedEvent(2, 1, "ExecutionSucceeded", wireEndStop))
				}
				body, key = endEvent(t, review, executionARN, "SUCCEEDED"), firstEndKey
			}
			var attemptedBody []byte
			f.losePutResponse = tc.committed
			f.putFault = func(req *http.Request) (*http.Response, error) {
				if tc.committed || len(f.objectPuts) != 1 {
					return nil, nil
				}
				var err error
				if attemptedBody, err = io.ReadAll(req.Body); err != nil {
					t.Fatal(err)
				}
				if tc.end {
					return putError(http.StatusServiceUnavailable, "SlowDown"), nil
				}
				return nil, syscall.ECONNRESET
			}

			invokeAtReceive(t, h, body, time.Now().Add(time.Minute), 1, false)
			if !reflect.DeepEqual(f.objectPuts, []string{key, key}) || f.writes != 1 || len(f.objects) != 1 ||
				len(f.objects[key]) == 0 || (!tc.committed && !bytes.Equal(attemptedBody, f.objects[key])) {
				t.Fatalf("retry did not preserve the write: calls=%v writes=%d objects=%d", f.operations, f.writes, len(f.objects))
			}
			wantReads := 0
			if tc.committed {
				wantReads = 1
			}
			if got := strings.Count(strings.Join(f.operations, ","), "read-back"); got != wantReads {
				t.Fatalf("unexpected compare read-back: %v", f.operations)
			}
			assertLog(t, logs, "")
			logbudgettest.Check(t, logbudget.Recorder, logs.Bytes())
		})
	}
}

func putError(status int, code string) *http.Response {
	r := response(status, "<Error><Code>"+code+"</Code><Message>PRIVATE S3 response</Message></Error>")
	r.Header.Set("x-amz-request-id", "test-request-id")
	return r
}

func TestRecorderLogsFailedConditionalPut(t *testing.T) {
	for _, tc := range []struct {
		name, code, transport, phase, level string
		err                                 error
		status, receiveCount, attempts      int
		// first answers the first attempt with status and code, then fails
		// later attempts with err.
		first bool
	}{
		{name: "persistent service failure", code: "SlowDown", status: http.StatusServiceUnavailable,
			transport: "service", phase: "first_response_byte", level: "WARN", receiveCount: testMaxReceives - 1, attempts: 2},
		{name: "final service failure", code: "SlowDown", status: http.StatusServiceUnavailable,
			transport: "service", phase: "first_response_byte", level: "ERROR", receiveCount: testMaxReceives, attempts: 2},
		{name: "persistent connection failure", err: syscall.ECONNRESET,
			transport: "connection_reset", phase: "request_written", level: "WARN", receiveCount: 1, attempts: 2},
		{name: "unknown receive count", code: "SlowDown", status: http.StatusServiceUnavailable,
			transport: "service", phase: "first_response_byte", level: "ERROR", receiveCount: -1, attempts: 2},
		{name: "access denied", code: "AccessDenied", status: http.StatusForbidden,
			transport: "service", phase: "first_response_byte", level: "ERROR", receiveCount: 1, attempts: 1},
		{name: "validation refusal", code: "InvalidArgument", status: http.StatusBadRequest,
			transport: "service", phase: "first_response_byte", level: "ERROR", receiveCount: 1, attempts: 1},
		// The SDK classes these 400 codes as a timeout and a throttle.
		{name: "request timeout code", code: "RequestTimeoutException", status: http.StatusBadRequest,
			transport: "service", phase: "first_response_byte", level: "WARN", receiveCount: 1, attempts: 2},
		{name: "throttle code", code: "RequestThrottled", status: http.StatusBadRequest,
			transport: "service", phase: "first_response_byte", level: "WARN", receiveCount: 1, attempts: 2},
		{name: "too many requests", code: "TooManyRequests", status: http.StatusTooManyRequests,
			transport: "service", phase: "first_response_byte", level: "WARN", receiveCount: 1, attempts: 1},
		{name: "cancelled send", err: context.Canceled,
			transport: "cancelled", phase: "request_written", level: "WARN", receiveCount: 1, attempts: 2},
		// The context is still live, so the earlier 503 is not joined in.
		{name: "service failure then connection reset", code: "SlowDown", status: http.StatusServiceUnavailable, err: syscall.ECONNRESET, first: true,
			transport: "connection_reset", phase: "request_written", level: "WARN", receiveCount: 1, attempts: 2},
		// The SDK does not retry 501, and it is not a 4xx refusal either.
		{name: "not implemented", code: "NotImplemented", status: http.StatusNotImplemented,
			transport: "service", phase: "first_response_byte", level: "WARN", receiveCount: 1, attempts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f, logs := startHandler(t)
			f.putFault = func(req *http.Request) (*http.Response, error) {
				trace := httptrace.ContextClientTrace(req.Context())
				trace.GotConn(httptrace.GotConnInfo{Reused: true})
				trace.WroteRequest(httptrace.WroteRequestInfo{})
				if tc.err != nil && (!tc.first || len(f.objectPuts) > 1) {
					return nil, fmt.Errorf("PRIVATE transport detail: %w", tc.err)
				}
				trace.GotFirstResponseByte()
				return putError(tc.status, tc.code), nil
			}
			invokeAtReceive(t, h, stopEvent(t, ecsDetail(review, "native-review", task)), time.Now().Add(time.Minute), tc.receiveCount, true)
			entry := assertFailureLog(t, logs, "put_record", tc.level, tc.receiveCount)
			types, _ := entry["error_types"].([]any)
			if len(types) == 0 || len(types) > 8 ||
				entry["transport"] != tc.transport || entry["aws_service"] != "S3" || entry["aws_operation"] != "PutObject" ||
				entry["s3_connection_reused"] != true || entry["s3_last_phase"] != tc.phase ||
				entry["s3_requests_written"] != float64(tc.attempts) || entry["s3_phases"] != nil ||
				entry["s3_elapsed_ms"] == nil || entry["deadline_cause"] != "none" {
				t.Fatalf("unexpected failure line: %s", logs)
			}
			if tc.status != 0 && !tc.first {
				if entry["error_code"] != tc.code || entry["service_request_id"] != "test-request-id" ||
					entry["service_http_status"] != float64(tc.status) {
					t.Fatalf("missing service response metadata: %s", logs)
				}
			} else if entry["error_code"] != nil || entry["service_request_id"] != nil || entry["service_http_status"] != nil {
				t.Fatalf("logged metadata without a service response: %s", logs)
			}
			if len(f.objectPuts) != tc.attempts || f.writes != 0 {
				t.Fatalf("PUT attempts=%d, want %d, writes=%d", len(f.objectPuts), tc.attempts, f.writes)
			}
			t.Log(strings.TrimSpace(logs.String()))
		})
	}
}

// A delivery the SDK gave up on because the work deadline ended keeps the last
// S3 response with the deadline, not the SDK's status-0 placeholder for an
// attempt that got no response.
func TestRecorderLogsServiceResponseLostToDeadline(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		status     int
		work       time.Duration
		late       bool
	}{
		// Answering just before the deadline ends the backoff or the next attempt.
		{name: "deadline during backoff", code: "SlowDown", status: http.StatusServiceUnavailable, work: time.Second, late: true},
		// The backoff is under two seconds, so the second attempt always starts.
		{name: "deadline during the second attempt", code: "SlowDown", status: http.StatusServiceUnavailable, work: 3 * time.Second},
		// A retried 4xx that then ran out of time is not a refusal.
		{name: "deadline after a retried 4xx", code: "RequestTimeout", status: http.StatusBadRequest, work: 3 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f, logs := startHandler(t)
			f.putFault = func(req *http.Request) (*http.Response, error) {
				if len(f.objectPuts) > 1 {
					<-req.Context().Done()
					return nil, req.Context().Err()
				}
				if tc.late {
					deadline, _ := req.Context().Deadline()
					time.Sleep(time.Until(deadline) - 50*time.Millisecond)
				}
				return putError(tc.status, tc.code), nil
			}
			invoke(t, h, stopEvent(t, ecsDetail(review, "native-review", task)), time.Now().Add(workReserve+tc.work), true)
			entry := assertDeliveryLog(t, logs, "put_record", true)
			if entry["error_code"] != tc.code || entry["service_http_status"] != float64(tc.status) ||
				entry["service_request_id"] != "test-request-id" || entry["aws_service"] != "S3" ||
				entry["transport"] != "timeout" || entry["deadline_cause"] != "caller_deadline" {
				t.Fatalf("deadline failure lost the S3 response: %s", logs)
			}
			if !tc.late && len(f.objectPuts) != 2 {
				t.Fatalf("second attempt did not run: %v", f.objectPuts)
			}
		})
	}
}

// The line stays bounded whatever lengths a dependency's codes, request IDs
// and error chain have.
func TestRecorderFailureLineIsBounded(t *testing.T) {
	h, f, logs := startHandler(t)
	f.putFault = func(req *http.Request) (*http.Response, error) {
		trace := httptrace.ContextClientTrace(req.Context())
		for range 20 {
			trace.GetConn("")
			trace.DNSStart(httptrace.DNSStartInfo{})
			trace.ConnectStart("", "")
			trace.TLSHandshakeStart()
		}
		r := putError(http.StatusServiceUnavailable, strings.Repeat("C", 100))
		r.Header.Set("x-amz-request-id", strings.Repeat("R", 128))
		return r, nil
	}
	invoke(t, h, stopEvent(t, ecsDetail(review, "native-review", task)), time.Now().Add(time.Minute), true)
	entry := assertDeliveryLog(t, logs, "put_record", true)
	types, _ := entry["error_types"].([]any)
	if entry["error_code"] != nil || entry["service_request_id"] != nil || len(types) == 0 || len(types) > maxLoggedTypes ||
		entry["s3_phases"] != nil || entry["service_http_status"] != float64(http.StatusServiceUnavailable) {
		t.Fatalf("unbounded failure line: %s", logs)
	}
	t.Logf("failure line uses %d bytes", logs.Len())
}

// Quiet retries stay silent until the final receive, which can move the
// message to the dead-letter queue. An unknown receive count may be final.
func TestRecorderLogsQuietRetryOnFinalReceive(t *testing.T) {
	for _, tc := range []struct {
		name            string
		receiveCount    int
		end             bool
		operation, code string
		silent          bool
	}{
		{name: "closed writer gate before the final receive", receiveCount: testMaxReceives - 1, silent: true},
		{name: "closed writer gate on the final receive", receiveCount: testMaxReceives, operation: "read_writer_gate"},
		{name: "closed writer gate with an unknown receive count", receiveCount: -1, operation: "read_writer_gate"},
		{name: "throttled description on the final receive", receiveCount: testMaxReceives, end: true,
			operation: "describe_execution", code: "ThrottlingException"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f, logs := startHandler(t)
			body := stopEvent(t, ecsDetail(review, "native-review", task))
			if tc.end {
				f.describe = func(int) (int, string) { return 400, `{"__type":"ThrottlingException"}` }
				body = endEvent(t, review, executionARN, "SUCCEEDED")
			} else {
				f.open = false
			}
			invokeAtReceive(t, h, body, time.Now().Add(time.Minute), tc.receiveCount, true)
			if tc.silent {
				assertLog(t, logs, "")
				return
			}
			entry := assertFailureLog(t, logs, tc.operation, "ERROR", tc.receiveCount)
			if entry["error_code"] != nilIfEmpty(tc.code) {
				t.Fatalf("unexpected cause on the final quiet retry: %s", logs)
			}
		})
	}
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// A cancelled S3 request got no response, so it is never a refusal, although
// the SDK does not retry it.
func TestCancelledS3RequestIsNotARefusal(t *testing.T) {
	err := &smithy.OperationError{ServiceID: "S3", OperationName: "PutObject", Err: &smithy.CanceledError{Err: context.Canceled}}
	if s3Refusal(err, logctx.CauseOf(err)) {
		t.Fatal("cancelled request counted as a refusal")
	}
}

func TestRecorderMaintenance(t *testing.T) {
	for _, tc := range []struct {
		name, operation string
		setup           func(*awsTransport)
		calls           []string
		retry           bool
		writes          int
	}{
		{"open", "", func(*awsTransport) {}, []string{"gate", "register", "put", "finish-read", "finish"}, false, 1},
		{"closed", "", func(f *awsTransport) { f.open = false }, []string{"gate"}, true, 0},
		{"closed after preflight", "", func(f *awsTransport) { f.flip = true }, []string{"gate", "register", "gate"}, true, 0},
		{"registration rejected", "put_record", func(f *awsTransport) { f.rejectRegistration = true }, []string{"gate", "register"}, true, 0},
		{"stalled PUT", "put_record", func(f *awsTransport) { f.stallPut = true }, []string{"gate", "register", "put", "finish-read", "finish"}, true, 0},
		{"uncertain committed PUT", "put_record", func(f *awsTransport) { f.uncertainPut = true }, nil, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f, logs := startHandler(t)
			tc.setup(f)
			deadline := time.Now().Add(2 * time.Minute)
			if f.stallPut || f.uncertainPut {
				deadline = time.Now().Add(15*time.Second + 250*time.Millisecond)
			}
			start := time.Now()
			invoke(t, h, stopEvent(t, ecsDetail(review, "native-review", task)), deadline, tc.retry)
			if f.stallPut && (time.Since(start) < 150*time.Millisecond || time.Since(start) > 3*time.Second) {
				t.Fatalf("stalled store did not obey the work deadline: %s", time.Since(start))
			}
			if (tc.calls != nil && !reflect.DeepEqual(f.operations, tc.calls)) || f.writes != tc.writes || f.registered {
				t.Fatalf("unexpected calls/writes: %v, %d, registered=%t", f.operations, f.writes, f.registered)
			}
			if f.notBefore != "" && f.notBefore != fmt.Sprint(deadline.Add(2*time.Minute).Unix()) {
				t.Fatalf("registration retirement=%s, want %s", f.notBefore, deadline.Add(2*time.Minute))
			}
			// A rejected registration is a refusal the SDK does not retry: Error.
			entry := assertDeliveryLog(t, logs, tc.operation, tc.retry && !f.rejectRegistration)
			if f.stallPut || f.uncertainPut {
				if entry["transport"] != "timeout" || entry["deadline_cause"] != "caller_deadline" {
					t.Fatalf("missing deadline diagnostics: %s", logs)
				}
			}
			if f.uncertainPut {
				logs.Reset()
				f.uncertainPut = false
				invoke(t, h, stopEvent(t, ecsDetail(review, "native-review", task)), time.Now().Add(time.Minute), false)
				assertLog(t, logs, "")
				if f.writes != 1 || !strings.Contains(strings.Join(f.operations, ","), "put,read-back,finish-read,finish") {
					t.Fatalf("redelivery did not prove the ambiguous write: %v", f.operations)
				}
			}
		})
	}
}

func TestRecorderCleansUpAfterLostRegistrationResponse(t *testing.T) {
	h, f, logs := startHandler(t)
	f.loseRegistration = true
	invoke(t, h, stopEvent(t, ecsDetail(review, "native-review", task)), time.Now().Add(time.Minute), true)
	want := []string{"gate", "register", "register", "finish-read", "finish"}
	if !reflect.DeepEqual(f.operations, want) || f.registered || f.writes != 0 {
		t.Fatalf("lost response left an unconfirmed registration: %v, registered=%t, writes=%d", f.operations, f.registered, f.writes)
	}
	assertDeliveryLog(t, logs, "put_record", true)
}

func TestRecorderCleansUpAfterRegistrationRequestIsLost(t *testing.T) {
	h, f, logs := startHandler(t)
	f.dropRegistration = true
	invoke(t, h, stopEvent(t, ecsDetail(review, "native-review", task)), time.Now().Add(time.Minute), true)
	want := []string{"gate", "register", "register", "finish-read", "finish"}
	if !reflect.DeepEqual(f.operations, want) || f.registered || f.writes != 0 {
		t.Fatalf("unknown registration outcome was not cleaned up: %v, registered=%t, writes=%d", f.operations, f.registered, f.writes)
	}
	assertDeliveryLog(t, logs, "put_record", true)
}

func TestRecorderLogsWriteAndCleanupFailures(t *testing.T) {
	h, f, logs := startHandler(t)
	f.failPut, f.failFinish = true, true
	invoke(t, h, stopEvent(t, ecsDetail(review, "native-review", task)), time.Now().Add(time.Minute), true)
	want := []string{"gate", "register", "put", "finish-read", "finish"}
	if !reflect.DeepEqual(f.operations, want) || !f.registered || f.writes != 0 {
		t.Fatalf("write and cleanup did not both fail: %v, registered=%t, writes=%d", f.operations, f.registered, f.writes)
	}
	lines := bytes.SplitAfterN(logctxtest.Without(t, logs.Bytes(), "work_phase"), []byte("\n"), 2)
	if len(lines) != 2 || len(lines[1]) > 768 {
		t.Fatalf("wanted a bounded recorder Error and cleanup Error, got %s", logs)
	}
	assertDeliveryLog(t, bytes.NewBuffer(lines[0]), "put_record", false)
	logbudgettest.Check(t, logbudget.RecorderError, logs.Bytes())
	finish := lines[1]
	var entry map[string]any
	if err := json.Unmarshal(finish, &entry); err != nil || entry["level"] != "ERROR" ||
		entry["msg"] != "maintenance_writer_finish_failed" || strings.Contains(string(finish), "PRIVATE") {
		t.Fatalf("unexpected cleanup Error: %s (%v)", finish, err)
	}
}

func TestRecorderStopFamiliesAndRedelivery(t *testing.T) {
	h, f, logs := startHandler(t)
	deadline := time.Now().Add(time.Minute)
	i := 0
	for _, family := range []string{"native-review", "native-extract", "native-normalize", "fixture-review", "fixture-extract", "fixture-normalize", "prepare", "finalize"} {
		for _, machine := range []string{review, canary} {
			i++
			arn := taskPrefix + fmt.Sprintf("%032x", i)
			detail := ecsDetail(machine, family, arn)
			invoke(t, h, stopEvent(t, detail), deadline, false)
			key := fmt.Sprintf("ecs-stop-reports/%x.json", sha256.Sum256([]byte(arn)))
			assertLog(t, logs, "")
			var stored taskproof.StopReport
			if err := json.Unmarshal(f.objects[key], &stored); err != nil ||
				stored.SchemaVersion != "ecs-stop-report.v1" || stored.Task != arn ||
				!stored.StoppedAt.Equal(endStop) || stored.StoppedAt.Location() != time.UTC ||
				aws.ToString(stored.ContainerReason) != "CannotPullContainerError" ||
				stored.ExitCode == nil || *stored.ExitCode != 0 ||
				stored.Unavailable["started_at"] != "not_reported" ||
				bytes.Contains(f.objects[key], []byte("PRIVATE")) {
				t.Fatalf("family %s did not produce the expected report: %s (%v)", family, f.objects[key], err)
			}
		}
	}

	detail := ecsDetail(review, "native-review", task)
	message := stopEvent(t, detail)
	invoke(t, h, message, deadline, false)
	key := fmt.Sprintf("ecs-stop-reports/%x.json", sha256.Sum256([]byte(task)))
	first := bytes.Clone(f.objects[key])
	writer := f.writer
	invoke(t, h, message, deadline.Add(time.Second), false)
	if f.writer == writer {
		t.Fatal("redelivery used the previous invocation writer")
	}
	detail["stoppedReason"] = "Other known category: newer optional details"
	invoke(t, h, stopEvent(t, detail), deadline, false)
	assertLog(t, logs, "")
	detail["stoppedAt"] = "2026-11-20T20:21:01Z"
	invoke(t, h, stopEvent(t, detail), deadline, false)
	assertLog(t, logs, "compare_record")
	if !bytes.Equal(first, f.objects[key]) {
		t.Fatal("redelivery replaced the first report")
	}
	logs.Reset()
	delete(f.objects, key)
	invoke(t, h, message, deadline.Add(2*time.Second), false)
	if !bytes.Equal(first, f.objects[key]) {
		t.Fatal("same event produced different bytes")
	}
	assertLog(t, logs, "")
}

func TestRecorderRejectsInvalidStop(t *testing.T) {
	for _, change := range []struct {
		key   string
		value any
	}{
		{"stoppedAt", nil}, {"stoppedAt", "invalid"}, {"clusterArn", "arn:aws:ecs:us-east-1:123456789012:cluster/other"},
		{"taskDefinitionArn", familyPrefix + "native-review:0"}, {"taskDefinitionArn", familyPrefix + "catalog:10"},
		{"group", "family:prepare"}, {"lastStatus", "RUNNING"},
		{"taskArn", taskPrefix + "invalid"},
	} {
		t.Run(fmt.Sprint(change.key, "/", change.value), func(t *testing.T) {
			h, f, logs := startHandler(t)
			detail := ecsDetail(review, "native-review", task)
			detail["stopCode"] = "TaskFailedToStart"
			if change.value == nil {
				delete(detail, change.key)
			} else {
				detail[change.key] = change.value
			}
			invoke(t, h, stopEvent(t, detail), time.Now().Add(time.Minute), false)
			assertLog(t, logs, "validate_event")
			if len(f.operations) != 0 {
				t.Fatalf("invalid event called AWS: %v", f.operations)
			}
		})
	}
}

func TestRecorderMalformedSidecar(t *testing.T) {
	h, f, _ := startHandler(t)
	detail := ecsDetail(review, "native-review", task)
	detail["containers"] = []map[string]any{{"name": "host", "exitCode": 143}, {"name": 7}}
	invoke(t, h, stopEvent(t, detail), time.Now().Add(time.Minute), false)
	var report taskproof.StopReport
	if err := json.Unmarshal(f.objects[taskproof.ReportKey(task)], &report); err != nil ||
		report.ExitCode != nil || report.Unavailable["exit_code"] != "invalid" || report.Unavailable["container_reason"] != "invalid" {
		t.Fatalf("unexpected host evidence: %+v (%v)", report, err)
	}
}

func TestRecorderStopReasonCategories(t *testing.T) {
	for _, code := range types.TaskStopCode("").Values() {
		if !taskproof.ValidReportStopCode(string(code)) {
			t.Errorf("pinned ECS SDK stop code %s is missing", code)
		}
	}
	for _, tc := range []struct {
		name                  string
		reason                any
		category, unavailable string
	}{
		{"known MAR reason", "MAR: workflow " + runID + " has ended", "workflow_ended", ""},
		{"known AWS reason", "container killed due to memory usage", "out_of_memory", ""},
		{"state aborted by Step Functions", "The Task state in AWS Step Functions execution [" + statePrefix + ":execution:" + review + ":" + runID + "] which was managing this resource was aborted", "task_state_aborted", ""},
		{"state aborted for another execution", "The Task state in AWS Step Functions execution [" + statePrefix + ":execution:" + review + ":otherrunotherrun] which was managing this resource was aborted", "", "not_categorised"},
		{"known ECS prefix", "OutOfMemoryError: PRIVATE", "out_of_memory", ""},
		{"valid prefix", "Cannot Pull 123: \"PRIVATE\"", "Cannot Pull 123", ""},
		{"64 boundary", strings.Repeat("A", 64) + ":PRIVATE", strings.Repeat("A", 64), ""},
		{"too long", strings.Repeat("A", 65) + ":PRIVATE", "", "not_categorised"},
		{"no colon", "Some PRIVATE reason", "", "not_categorised"},
		{"bad character", "PRIVATE-token: payload", "", "not_categorised"},
		{"credential-shaped prefix", "AKIA" + "ABCDEFGHIJKLMNOP" + ": payload", "", "not_categorised"},
		{"whitespace", " :PRIVATE", "", "not_categorised"},
		{"empty", "", "", "not_reported"},
		{"wrong kind", 7, "", "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f, logs := startHandler(t)
			d := ecsDetail(review, "native-review", task)
			d["stoppedReason"] = tc.reason
			d["stopCode"] = "NewStopCode"
			d["containers"] = []map[string]any{{"name": "host", "exitCode": 0}, {"name": "host", "exitCode": 42}}
			invoke(t, h, stopEvent(t, d), time.Now().Add(time.Minute), false)
			body := f.objects[fmt.Sprintf("ecs-stop-reports/%x.json", sha256.Sum256([]byte(task)))]
			var report taskproof.StopReport
			if json.Unmarshal(body, &report) != nil || aws.ToString(report.StoppedReason) != tc.category ||
				report.Unavailable["stopped_reason"] != tc.unavailable || report.Unavailable["stop_code"] != "invalid" ||
				report.Unavailable["exit_code"] != "invalid" || report.Unavailable["container_reason"] != "invalid" ||
				bytes.Contains(body, []byte("PRIVATE")) {
				t.Fatalf("unexpected projection: %s", body)
			}
			assertLog(t, logs, "")
		})
	}
}

func TestRecorderConflictReadBack(t *testing.T) {
	h, f, logs := startHandler(t)
	detail := ecsDetail(review, "native-review", task)
	body := stopEvent(t, detail)
	deadline := time.Now().Add(time.Minute)
	invoke(t, h, body, deadline, false)
	key := fmt.Sprintf("ecs-stop-reports/%x.json", sha256.Sum256([]byte(task)))
	first := bytes.Clone(f.objects[key])

	delete(f.objects, key)
	f.operations = nil
	f.raceBody = string(first)
	invoke(t, h, body, deadline, false)
	want := []string{"gate", "register", "put", "put", "read-back", "finish-read", "finish"}
	if !reflect.DeepEqual(want, f.operations) || f.writes != 2 || !bytes.Equal(first, f.objects[key]) {
		t.Fatalf("failed to establish winner of concurrent create: %v", f.operations)
	}
	assertLog(t, logs, "")

	f.operations = nil
	f.readBackError = http.StatusServiceUnavailable
	invoke(t, h, body, deadline, true)
	want = []string{"gate", "register", "put", "read-back", "finish-read", "finish"}
	if !reflect.DeepEqual(want, f.operations) {
		t.Fatalf("conflict read-back must defer to SQS after one GET: %v", f.operations)
	}
	assertLog(t, logs, "")
	f.readBackError = 0
	f.objects[key] = bytes.ReplaceAll(first, []byte(familyPrefix+"native-review:73"), []byte(familyPrefix+"native-extract:73"))
	invoke(t, h, body, deadline, false)
	assertLog(t, logs, "compare_record")
	if f.writes != 2 || bytes.Equal(f.objects[key], first) {
		t.Fatal("identity conflict overwrote the first writer")
	}
}

func TestRecorderRecordsFailedStartWithStopTime(t *testing.T) {
	h, f, logs := startHandler(t)
	detail := ecsDetail(review, "native-review", task)
	detail["stopCode"] = "TaskFailedToStart"
	delete(detail, "containers")
	invoke(t, h, stopEvent(t, detail), time.Now().Add(time.Minute), false)
	body := f.objects[fmt.Sprintf("ecs-stop-reports/%x.json", sha256.Sum256([]byte(task)))]
	var stored taskproof.StopReport
	if err := json.Unmarshal(body, &stored); err != nil ||
		aws.ToString(stored.StopCode) != "TaskFailedToStart" ||
		stored.Unavailable["exit_code"] != "not_reported" ||
		stored.Unavailable["container_reason"] != "not_reported" {
		t.Fatalf("missing host facts caused failed-start evidence loss: %s (%v)", body, err)
	}
	assertLog(t, logs, "")
}

func TestRecorderSingleMachineNamespace(t *testing.T) {
	f := &awsTransport{t: t, open: true, objects: map[string][]byte{}}
	env := map[string]string{
		"MAR_BUCKET": testBucket, "MAR_CLUSTER_ARN": cluster, "MAR_RECORDER_QUEUE_ARN": testQueue,
		"MAR_LIFECYCLE_TABLE": "test-table", "MAR_RECORDER_MAX_RECEIVE_COUNT": strconv.Itoa(testMaxReceives),
		"MAR_RECORDER_NAMESPACE": string(jsonBytes(t, map[string]any{
			"machines": []string{machineARN(review)},
			"families": map[string]uint8{"native-review": 1, "prepare": 1, "finalize": 1},
		})),
	}
	cfg := aws.Config{
		Region: region, HTTPClient: f, Credentials: credentials.NewStaticCredentialsProvider("synthetic", "synthetic", ""),
	}
	h, err := New(cfg, func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("single-machine namespace failed: %v", err)
	}
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "review-recorder"))
	t.Cleanup(func() { slog.SetDefault(previous) })

	invoke(t, h, stopEvent(t, ecsDetail(review, "native-review", task)), time.Now().Add(time.Minute), false)
	assertLog(t, &logs, "")
	if len(f.objects) != 1 {
		t.Fatalf("expected 1 stop report, got %d", len(f.objects))
	}

	// Unlisted machine is rejected.
	arn2 := taskPrefix + strings.Repeat("b", 32)
	invoke(t, h, stopEvent(t, ecsDetail(canary, "native-review", arn2)), time.Now().Add(time.Minute), false)
	assertLog(t, &logs, "validate_event")
}
