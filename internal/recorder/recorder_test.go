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
	"path"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

const (
	account       = "123456789012"
	region        = "us-east-1"
	arnBase       = "arn:aws:"
	regionAccount = region + ":" + account
	cluster       = arnBase + "ecs:" + regionAccount + ":cluster/review"
	taskPrefix    = arnBase + "ecs:" + regionAccount + ":task/review/"
	familyPrefix  = arnBase + "ecs:" + regionAccount + ":task-definition/"
	statePrefix   = arnBase + "states:" + regionAccount
	testQueue     = arnBase + "sqs:" + regionAccount + ":review-recorder"
	testBucket    = "test-artifacts"
	review        = "ReviewMachine49B6703C-j2EExb6HMc0p"
	fixture       = "FixtureMachine-123"
	canary        = "ResumeCanaryMachine-456"
	runID         = "abcdefghijklmnop"
	executionARN  = statePrefix + ":execution:" + review + ":" + runID
	task          = taskPrefix + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testMessageID = "receive-1"
)

var testFamilies = map[string]uint8{
	"native-review": 7, "native-extract": 7, "native-normalize": 7,
	"fixture-review": 7, "fixture-extract": 7, "fixture-normalize": 7,
	"prepare": 5, "finalize": 5, "fixture-prepare": 2, "fixture-finalize": 2, "fixture-launch-failed": 2,
}

func testInput() cloudstage.PrepareRequest {
	return cloudstage.PrepareRequest{
		RunID: runID, Repository: "acme/widget", PullNumber: 7, Bucket: testBucket,
		NormalizationAttemptID: "ponmlkjihgfedcba",
		Providers:              []cloudstage.ProviderWork{{Provider: "grok", ProviderAttemptID: "aaaaaaaaaaaaaaaa"}},
	}
}

type awsTransport struct {
	t                                          *testing.T
	open, flip, registered                     bool
	stallPut, uncertainPut, rejectRegistration bool
	loseRegistration, failPut, failFinish      bool
	dropRegistration                           bool
	stallObject                                string
	raceBody                                   string
	readBackError                              int
	readBackCode                               string
	notBefore                                  string
	writer                                     string
	operations                                 []string
	objectPuts                                 []string
	writes                                     int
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
		if f.stallPut || key == f.stallObject {
			<-req.Context().Done()
			return nil, req.Context().Err()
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
		if f.uncertainPut {
			<-req.Context().Done()
			return nil, context.DeadlineExceeded
		}
		return response(200, ""), nil
	case http.MethodGet:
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
		"MAR_LIFECYCLE_TABLE": "test-table",
		"MAR_RECORDER_NAMESPACE": string(jsonBytes(t, map[string]any{
			"machines": []string{machineARN(review), machineARN(fixture), machineARN(canary)},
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
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	ctx = lambdacontext.NewContext(ctx, &lambdacontext.LambdaContext{AwsRequestID: "lambda-attempt"})
	batch := events.SQSEvent{Records: []events.SQSMessage{{
		MessageId: testMessageID, EventSource: "aws:sqs", EventSourceARN: testQueue,
		Attributes: map[string]string{"ApproximateReceiveCount": "3"}, Body: body,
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
	if operation == "" {
		if logs.Len() != 0 {
			t.Fatalf("expected zero application bytes, got %s", logs.String())
		}
		return
	}
	var entry map[string]any
	if err := json.Unmarshal(logs.Bytes(), &entry); err != nil || logs.Len() > 768 ||
		entry["level"] != "ERROR" || entry["msg"] != "review_recorder_failed" ||
		entry["operation"] != operation || entry["receive_count"] != float64(3) ||
		strings.Contains(logs.String(), "PRIVATE") {
		t.Fatalf("wanted one bounded Error for %s, got %s (%v)", operation, logs.String(), err)
	}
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
			assertLog(t, logs, tc.operation)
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
	assertLog(t, logs, "put_record")
}

func TestRecorderCleansUpAfterRegistrationRequestIsLost(t *testing.T) {
	h, f, logs := startHandler(t)
	f.dropRegistration = true
	invoke(t, h, stopEvent(t, ecsDetail(review, "native-review", task)), time.Now().Add(time.Minute), true)
	want := []string{"gate", "register", "register", "finish-read", "finish"}
	if !reflect.DeepEqual(f.operations, want) || f.registered || f.writes != 0 {
		t.Fatalf("unknown registration outcome was not cleaned up: %v, registered=%t, writes=%d", f.operations, f.registered, f.writes)
	}
	assertLog(t, logs, "put_record")
}

func TestRecorderLogsWriteAndCleanupFailures(t *testing.T) {
	h, f, logs := startHandler(t)
	f.failPut, f.failFinish = true, true
	invoke(t, h, stopEvent(t, ecsDetail(review, "native-review", task)), time.Now().Add(time.Minute), true)
	want := []string{"gate", "register", "put", "finish-read", "finish"}
	if !reflect.DeepEqual(f.operations, want) || !f.registered || f.writes != 0 {
		t.Fatalf("write and cleanup did not both fail: %v, registered=%t, writes=%d", f.operations, f.registered, f.writes)
	}
	lines := bytes.SplitAfterN(logs.Bytes(), []byte("\n"), 2)
	if len(lines) != 2 || len(lines[1]) > 768 {
		t.Fatalf("wanted two bounded Errors, got %s", logs)
	}
	assertLog(t, bytes.NewBuffer(lines[0]), "put_record")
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
	for _, family := range []string{"native-review", "native-extract", "native-normalize", "fixture-review", "fixture-extract", "fixture-normalize", "prepare", "finalize", "fixture-prepare", "fixture-finalize", "fixture-launch-failed"} {
		for j, machine := range []string{review, fixture, canary} {
			i++
			arn := taskPrefix + fmt.Sprintf("%032x", i)
			detail := ecsDetail(machine, family, arn)
			invoke(t, h, stopEvent(t, detail), deadline, false)
			key := fmt.Sprintf("ecs-stop-reports/%x.json", sha256.Sum256([]byte(arn)))
			var want bool
			switch family {
			case "prepare", "finalize":
				want = j != 1
			case "fixture-prepare", "fixture-finalize", "fixture-launch-failed":
				want = j == 1
			default:
				want = true
			}
			if !want {
				assertLog(t, logs, "validate_event")
				logs.Reset()
				if f.objects[key] != nil {
					t.Fatalf("untrusted family %s for %s was written", family, machine)
				}
				continue
			}
			assertLog(t, logs, "")
			var stored StopReport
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

func TestRecorderStopReasonCategories(t *testing.T) {
	for _, code := range types.TaskStopCode("").Values() {
		if !validStopCode(string(code)) {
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
			var report StopReport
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
	detail := ecsDetail(fixture, "fixture-launch-failed", task)
	detail["stopCode"] = "TaskFailedToStart"
	delete(detail, "containers")
	invoke(t, h, stopEvent(t, detail), time.Now().Add(time.Minute), false)
	body := f.objects[fmt.Sprintf("ecs-stop-reports/%x.json", sha256.Sum256([]byte(task)))]
	var stored StopReport
	if err := json.Unmarshal(body, &stored); err != nil ||
		aws.ToString(stored.StopCode) != "TaskFailedToStart" ||
		stored.Unavailable["exit_code"] != "not_reported" ||
		stored.Unavailable["container_reason"] != "not_reported" {
		t.Fatalf("missing host facts caused failed-start evidence loss: %s (%v)", body, err)
	}
	assertLog(t, logs, "")
}
