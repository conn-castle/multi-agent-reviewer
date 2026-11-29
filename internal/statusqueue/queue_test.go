package statusqueue

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
)

// queueARN has the width of the deployed status queue's ARN: the stack
// (infrastructure/lib/stack.ts) leaves the FIFO queue's name to
// CloudFormation, which names it <stack>-<logical ID>-<random suffix>.fifo.
const queueARN = "arn:aws:sqs:us-east-1:123456789012:MultiAgentReviewer-ReviewStatusQueue0123ABCD-0123456789ABC.fifo"

// messageID has the width of an SQS message ID.
const messageID = "059f36b4-87a3-44ab-83d2-661975830a7d"

type memory struct {
	objects                                map[string][]byte
	ambiguousClaim, crashReceipt, denyRead bool
	readErr                                error
}

func (m *memory) HeadBucket(context.Context, string) error { return nil }
func (m *memory) PutImmutable(_ context.Context, _, key string, in io.Reader, _ int64, _, _ string) error {
	if m.crashReceipt && strings.HasSuffix(key, "result.json") {
		return errors.New("write unavailable")
	}
	if _, ok := m.objects[key]; ok {
		return artifacts.ErrAlreadyExists
	}
	raw, _ := io.ReadAll(in)
	m.objects[key] = raw
	if m.ambiguousClaim && strings.HasSuffix(key, "claim.json") {
		return errors.New("ambiguous put")
	}
	return nil
}
func (m *memory) GetVerified(_ context.Context, _, key string, out io.Writer, size int64, sum string) error {
	raw := m.objects[key]
	n, hash := artifacts.HashBytes(raw)
	if n != size || hash != sum {
		return artifacts.ErrIntegrity
	}
	_, err := out.Write(raw)
	return err
}
func (m *memory) GetExact(_ context.Context, _, key string, out io.Writer, bound int64) (int64, string, error) {
	raw := m.objects[key]
	if int64(len(raw)) > bound {
		return 0, "", artifacts.ErrSizeLimit
	}
	_, err := out.Write(raw)
	n, sum := artifacts.HashBytes(raw)
	return n, sum, err
}
func (m *memory) ExactObjectExists(_ context.Context, _, key string) (bool, error) {
	if m.denyRead {
		return false, errors.New("denied")
	}
	if m.readErr != nil {
		return false, m.readErr
	}
	_, ok := m.objects[key]
	return ok, nil
}

type callbacks struct {
	probeError, sendError    error
	success, failure, probes int
	output, kind, cause      string
	store                    *memory
}

func (c *callbacks) SendTaskHeartbeat(context.Context, *sfn.SendTaskHeartbeatInput, ...func(*sfn.Options)) (*sfn.SendTaskHeartbeatOutput, error) {
	c.probes++
	return &sfn.SendTaskHeartbeatOutput{}, c.probeError
}
func (c *callbacks) SendTaskSuccess(_ context.Context, in *sfn.SendTaskSuccessInput, _ ...func(*sfn.Options)) (*sfn.SendTaskSuccessOutput, error) {
	c.success++
	c.output = aws.ToString(in.Output)
	return &sfn.SendTaskSuccessOutput{}, c.sendError
}
func (c *callbacks) SendTaskFailure(_ context.Context, in *sfn.SendTaskFailureInput, _ ...func(*sfn.Options)) (*sfn.SendTaskFailureOutput, error) {
	c.failure++
	c.kind = aws.ToString(in.Error)
	c.cause = aws.ToString(in.Cause)
	return &sfn.SendTaskFailureOutput{}, c.sendError
}
func envelope() Envelope {
	return Envelope{Version: 1, Kind: "workflow", TaskToken: "PRIVATE_CALLBACK_TOKEN", Deadline: time.Now().Add(time.Hour - time.Second).UTC().Format(time.RFC3339Nano), Event: reviewstatus.Event{ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:review:one"}}
}
func message(e Envelope) json.RawMessage {
	body, _ := json.Marshal(e)
	raw, _ := json.Marshal(events.SQSEvent{Records: []events.SQSMessage{{MessageId: messageID, EventSource: "aws:sqs", EventSourceARN: queueARN, Body: string(body), Attributes: map[string]string{"MessageGroupId": Group, "ApproximateReceiveCount": "2", "SentTimestamp": "1"}}}})
	return raw
}
func setup() (Worker, *memory, *callbacks, *int) {
	store := &memory{objects: map[string][]byte{}}
	cb := &callbacks{store: store}
	calls := new(int)
	w := Worker{Store: store, Bucket: "test-artifacts", QueueARN: queueARN, Callbacks: cb, Report: func(ctx context.Context, e reviewstatus.Event) (reviewstatus.Result, error) {
		*calls++
		if d, _ := ctx.Deadline(); time.Until(d) > WorkBudget {
			panic("work exceeds dequeue budget")
		}
		if e.StageStartedAt != "" {
			panic("queue charged against old stage")
		}
		return reviewstatus.Result{Status: "completed", Native: &reviewstatus.NativeOutcome{Outcome: "success"}}, nil
	}}
	return w, store, cb, calls
}

// deliver runs the worker through the wrappers the deployed function uses
// (cmd/review-status invocation), so its lines carry the invocation's request
// ID and a failed delivery writes what those wrappers add. Without a table the
// writer registration is skipped; it writes a line only when its cleanup fails.
func deliver(t *testing.T, w Worker, raw json.RawMessage) error {
	t.Helper()
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: logbudget.RequestID})
	_, err := logctxtest.Invoke(t, ctx, logctx.LambdaWithStart(maintenance.WrapWriter(w.Handle, aws.Config{}, "")), raw)
	return err
}

func TestFinishedDeliveryReplaysOnlyCallbackAfterLostAcknowledgment(t *testing.T) {
	logs := captureQueueLogs(t)
	w, store, cb, calls := setup()
	e := envelope()
	raw := message(e)
	cb.sendError = errors.New("lost acknowledgment")
	if err := deliver(t, w, raw); err == nil {
		t.Fatal("unconfirmed callback acknowledged")
	}
	if *calls != 1 || len(store.objects) != 2 {
		t.Fatalf("calls=%d evidence=%d", *calls, len(store.objects))
	}
	first := bytes.Clone(logs.Bytes())
	logs.Reset()
	cb.sendError = nil
	if err := deliver(t, w, raw); err != nil {
		t.Fatal(err)
	}
	if *calls != 1 || cb.success != 2 || strings.Contains(cb.output, "Payload") {
		t.Fatalf("replayed report or wrapped Result: %d %s", *calls, cb.output)
	}
	for _, raw := range store.objects {
		if bytes.Contains(raw, []byte(e.TaskToken)) {
			t.Fatal("token retained")
		}
	}

	logbudgettest.Check(t, logbudget.QueueFailed, first)
	logbudgettest.Check(t, logbudget.QueueReplay, logs.Bytes())
}

func TestStatusQueueDeliveryLogBudget(t *testing.T) {
	logs := captureQueueLogs(t)
	w, store, cb, calls := setup()
	if err := deliver(t, w, message(envelope())); err != nil || *calls != 1 || cb.success != 1 || len(store.objects) != 2 {
		t.Fatalf("queue delivery: reports=%d callbacks=%d receipts=%d error=%v", *calls, cb.success, len(store.objects), err)
	}
	logbudgettest.Check(t, logbudget.Queue, logs.Bytes())
}
func TestClaimWithoutResultAndAmbiguousClaimNeverReplayReport(t *testing.T) {
	for _, ambiguous := range []bool{true, false} {
		t.Run(map[bool]string{true: "ambiguous claim response", false: "crash after report"}[ambiguous], func(t *testing.T) {
			logs := captureQueueLogs(t)
			w, store, cb, calls := setup()
			raw := message(envelope())
			store.ambiguousClaim = ambiguous
			store.crashReceipt = !ambiguous
			err := w.Handle(context.Background(), raw)
			if ambiguous {
				if err != nil || *calls != 0 {
					t.Fatalf("ambiguous claim ran report: %v %d", err, *calls)
				}
			} else {
				if err == nil || *calls != 1 {
					t.Fatalf("crash not simulated: %v %d", err, *calls)
				}
				store.crashReceipt = false
				if err := w.Handle(context.Background(), raw); err != nil {
					t.Fatal(err)
				}
				if *calls != 1 {
					t.Fatal("uncertain mutation repeated")
				}
			}
			if cb.kind != "ReportFailed.unknown" {
				t.Fatalf("unknown reported as success: %s", cb.kind)
			}
			checkQueueReportFailure(t, logs, cb.kind)
		})
	}
}

func TestApplicationFailureIsRecordedAcknowledgedAndTyped(t *testing.T) {
	logs := captureQueueLogs(t)
	w, _, cb, calls := setup()
	w.Report = func(context.Context, reviewstatus.Event) (reviewstatus.Result, error) {
		*calls++
		return reviewstatus.Result{}, errors.New("PRIVATE_SIGNED_BODY")
	}
	w.Classify = func(error) string { return "ReportFailed.github" }
	raw := message(envelope())
	for range 2 {
		if err := w.Handle(context.Background(), raw); err != nil {
			t.Fatal(err)
		}
	}
	if *calls != 1 || cb.failure != 2 || cb.kind != "ReportFailed.github" || strings.Contains(cb.cause, "PRIVATE") {
		t.Fatalf("bad failure delivery: calls=%d %+v", *calls, cb)
	}
	checkQueueReportFailure(t, logs, cb.kind)
}

func TestInvalidOrElapsedDeadlineIsLoggedBeforeReport(t *testing.T) {
	for _, tc := range []struct{ deadline, code string }{
		{"invalid", "StageBudget.invalid_request"},
		{"2000-01-01T00:00:00Z", "ExecutionDeadline.timed_out"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			logs := captureQueueLogs(t)
			w, _, cb, calls := setup()
			e := envelope()
			e.Deadline = tc.deadline
			if err := w.Handle(context.Background(), message(e)); err != nil {
				t.Fatal(err)
			}
			if *calls != 0 || cb.failure != 1 || cb.kind != tc.code {
				t.Fatalf("preclassified failure: calls=%d callback=%+v", *calls, cb)
			}
			checkQueueReportFailure(t, logs, tc.code)
		})
	}
}

func captureQueueLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "report"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

func checkQueueReportFailure(t *testing.T, logs *bytes.Buffer, code string) {
	t.Helper()
	found := 0
	for _, line := range logctxtest.Lines(t, logs.Bytes()) {
		if line["msg"] == "status_queue_report_failed" {
			found++
			if line["level"] != "ERROR" || line["message_id"] != messageID || line["error_type"] != code {
				t.Fatalf("queue report failure=%v", line)
			}
		}
	}
	if found != 1 {
		t.Fatalf("want exactly one queue report failure, got %d: %s", found, logs)
	}
}
func TestExpiredCallbackNeverStartsOrClaims(t *testing.T) {
	for _, code := range []string{"TaskTimedOut", "TaskDoesNotExist", "InvalidToken"} {
		w, store, cb, calls := setup()
		cb.probeError = &smithy.GenericAPIError{Code: code, Message: "PRIVATE_CALLBACK_TOKEN"}
		if err := w.Handle(context.Background(), message(envelope())); err != nil {
			t.Fatal(err)
		}
		if *calls != 0 || len(store.objects) != 0 {
			t.Fatal("expired token caused writes")
		}
	}
}
func TestPoisonAndDirectEventsAreAcknowledgedWithoutEffects(t *testing.T) {
	w, store, _, calls := setup()
	valid := message(envelope())
	var batch events.SQSEvent
	_ = json.Unmarshal(valid, &batch)
	wrongGroup := batch
	wrongGroup.Records = append([]events.SQSMessage(nil), batch.Records...)
	wrongGroup.Records[0].Attributes = map[string]string{"MessageGroupId": "other"}
	group, _ := json.Marshal(wrongGroup)
	wrongSource := batch
	wrongSource.Records = append([]events.SQSMessage(nil), batch.Records...)
	wrongSource.Records[0].EventSourceARN = "foreign"
	source, _ := json.Marshal(wrongSource)
	bad := envelope()
	bad.Version = 2
	large := envelope()
	large.Event.ExecutionARN = strings.Repeat("a", MaxBytes)
	for _, raw := range []json.RawMessage{[]byte(`{"execution_arn":"direct"}`), []byte(`{`), group, source, message(bad), message(large)} {
		if err := w.Handle(context.Background(), raw); err != nil {
			t.Fatal(err)
		}
	}
	if *calls != 0 || len(store.objects) != 0 {
		t.Fatal("poison caused report")
	}
}
func TestPublicationProbeCannotEnterReportingQueue(t *testing.T) {
	for _, kind := range []string{"workflow", "refresh"} {
		t.Run(kind, func(t *testing.T) {
			w, store, cb, calls := setup()
			e := envelope()
			e.Event.Publish = &reviewstatus.PublicationRetryProbe{}
			if kind == "refresh" {
				e.Kind = "refresh"
				e.TaskToken = ""
				e.EventID = "refresh-1"
			}
			if err := w.Handle(context.Background(), message(e)); err != nil {
				t.Fatal(err)
			}
			wantFailure := 0
			if kind == "workflow" {
				wantFailure = 1 // Reject the waiting token through the normal poison callback.
			}
			if *calls != 0 || cb.success != 0 || cb.failure != wantFailure || len(store.objects) != 0 {
				t.Fatalf("%s probe reached report or callback: calls=%d callbacks=%d/%d evidence=%d", kind, *calls, cb.success, cb.failure, len(store.objects))
			}
		})
	}
}
func TestResumeControllerPrecedesClaimAndCanReenter(t *testing.T) {
	w, store, _, calls := setup()
	attempts := 0
	w.Resolve = func(context.Context, reviewstatus.Event) (reviewstatus.Event, bool, error) {
		attempts++
		if len(store.objects) != 0 {
			t.Fatal("controller called after claim")
		}
		if attempts == 1 {
			return reviewstatus.Event{}, false, errors.New("lost launch; reenter controller")
		}
		if attempts == 2 {
			return reviewstatus.Event{}, true, nil
		}
		return reviewstatus.Event{ExecutionARN: "resumed"}, false, nil
	}
	e := Envelope{Version: 1, Kind: "resume", RequestID: strings.Repeat("a", 32), Event: reviewstatus.Event{CheckAction: &reviewstatus.CheckActionRequest{}}}
	raw := message(e)
	if err := w.Handle(context.Background(), raw); err != nil {
		t.Fatal("incomplete Resume would stall the shared group", err)
	}
	if len(store.objects) != 0 || *calls != 0 {
		t.Fatal("failed Resume claimed or spent reporting")
	}
	if err := w.Handle(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	if len(store.objects) != 0 || *calls != 0 {
		t.Fatal("pre-root ignored click claimed")
	}
	if err := w.Handle(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	if *calls != 1 || attempts != 3 {
		t.Fatalf("reentry lost: %d %d", *calls, attempts)
	}
}
func TestRefreshAfterExecutionDeadlineStillReloads(t *testing.T) {
	w, _, cb, calls := setup()
	e := Envelope{Version: 1, Kind: "refresh", EventID: "event-1", Event: reviewstatus.Event{ExecutionARN: "ended", ExecutionDeadline: time.Now().Add(-time.Hour).Format(time.RFC3339Nano)}}
	if err := w.Handle(context.Background(), message(e)); err != nil {
		t.Fatal(err)
	}
	if *calls != 1 || cb.probes != 0 {
		t.Fatal("terminal refresh suppressed")
	}
}
func TestPreclaimReadFailureIsSafelyRetryable(t *testing.T) {
	w, store, _, calls := setup()
	store.denyRead = true
	raw := message(envelope())
	if err := w.Handle(context.Background(), raw); err == nil || *calls != 0 {
		t.Fatal("unresolved dependency crossed claim")
	}
	store.denyRead = false
	if err := w.Handle(context.Background(), raw); err != nil || *calls != 1 {
		t.Fatalf("safe retry failed: %v", err)
	}
}

func TestRejectedResumeIdentityIsAcknowledgedWithoutClaimOrBusinessSpend(t *testing.T) {
	w, store, _, calls := setup()
	resolves := 0
	w.Resolve = func(context.Context, reviewstatus.Event) (reviewstatus.Event, bool, error) {
		resolves++
		return reviewstatus.Event{}, false, &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "resume", Message: "invalid action"}
	}
	e := Envelope{Version: 1, Kind: "resume", RequestID: strings.Repeat("c", 32), Event: reviewstatus.Event{CheckAction: &reviewstatus.CheckActionRequest{}}}
	for range 2 {
		if err := w.Handle(context.Background(), message(e)); err != nil {
			t.Fatal(err)
		}
	}
	if *calls != 0 || resolves != 2 || len(store.objects) != 0 {
		t.Fatal("rejected Resume claimed or suppressed business reentry")
	}
}

func TestPrivateTransportTextNeverReachesLogsOrReceipt(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "status-queue"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	w, store, cb, _ := setup()
	e := envelope()
	cb.sendError = &smithy.GenericAPIError{Code: "ThrottlingException", Message: e.TaskToken + " PRIVATE_SDK_RESPONSE"}
	if err := w.Handle(context.Background(), message(e)); err == nil {
		t.Fatal("lost callback acknowledgment accepted")
	}
	found := false
	for _, line := range logctxtest.Lines(t, logs.Bytes()) {
		if line["msg"] == "status_queue_delivery_incomplete" {
			found = true
			if line["level"] != "ERROR" || line["message_id"] != messageID || line["aws_service"] != "StepFunctions" ||
				line["aws_operation"] != "SendTaskSuccess" || line["error_code"] != "ThrottlingException" ||
				line["failure"] != nil || line["error_types"] == nil {
				t.Fatalf("delivery failure lost its diagnosis: %v", line)
			}
		}
	}
	if !found {
		t.Fatalf("missing delivery failure: %s", &logs)
	}
	for _, private := range []string{e.TaskToken, "PRIVATE_SDK_RESPONSE"} {
		if strings.Contains(logs.String(), private) {
			t.Fatal("private transport text logged")
		}
		for _, raw := range store.objects {
			if bytes.Contains(raw, []byte(private)) {
				t.Fatal("private transport text retained")
			}
		}
	}
}

func TestJoinEnvelopeAboveOldLimitIsReported(t *testing.T) {
	w, _, cb, calls := setup()
	e := envelope()
	branch, err := json.Marshal(map[string]string{"diagnostics": strings.Repeat("x", 192*1024)})
	if err != nil {
		t.Fatal(err)
	}
	e.Event.Join = &reviewstatus.JoinObservation{Decision: "passed", Results: []json.RawMessage{branch}}
	raw := message(e)
	if err := w.Handle(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	if *calls != 1 || cb.success != 1 || cb.failure != 0 {
		t.Fatal("valid large join lost its callback")
	}
}

func TestRejectedWorkflowEnvelopeFailsItsCallbackWithoutClaim(t *testing.T) {
	for _, kind := range []string{"version", "oversized", "missing_execution"} {
		t.Run(kind, func(t *testing.T) {
			w, store, cb, calls := setup()
			e := envelope()
			switch kind {
			case "version":
				e.Version++
			case "oversized":
				e.Event.ExecutionARN = strings.Repeat("x", MaxBytes)
			case "missing_execution":
				e.Event.ExecutionARN = ""
			}
			if err := w.Handle(context.Background(), message(e)); err != nil {
				t.Fatal(err)
			}
			if cb.failure != 1 || cb.kind != "ReportFailed.invalid_request" || *calls != 0 || len(store.objects) != 0 {
				t.Fatal("rejected workflow did not fail promptly without effects")
			}
		})
	}
}

// PR #180 review: a storage failure behind the worker's fixed message keeps
// its AWS fields on the delivery record, and the runtime still receives only
// the fixed message.
func TestDeliveryFailureKeepsTheStorageCause(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "status-queue"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	w, store, _, _ := setup()
	store.readErr = &smithy.OperationError{ServiceID: "S3", OperationName: "HeadObject", Err: &smithy.GenericAPIError{Code: "SlowDown", Message: "PRIVATE_SDK_RESPONSE"}}
	err := w.Handle(context.Background(), message(envelope()))
	if err == nil || fmt.Sprintf("%T", err) != "*errors.errorString" || strings.Contains(err.Error(), "PRIVATE") {
		t.Fatalf("runtime error changed: %T %v", err, err)
	}
	for _, line := range logctxtest.Lines(t, logs.Bytes()) {
		if line["msg"] == "status_queue_delivery_incomplete" {
			if line["detail"] != err.Error() || line["aws_service"] != "S3" || line["aws_operation"] != "HeadObject" || line["error_code"] != "SlowDown" {
				t.Fatalf("delivery failure lost its storage cause: %v", line)
			}
			if strings.Contains(logs.String(), "PRIVATE") {
				t.Fatalf("dependency text logged: %s", &logs)
			}
			return
		}
	}
	t.Fatalf("missing delivery failure: %s", &logs)
}

type captureSender struct {
	inputs []*sqs.SendMessageInput
}

func (s *captureSender) SendMessage(_ context.Context, in *sqs.SendMessageInput, _ ...func(*sqs.Options)) (*sqs.SendMessageOutput, error) {
	s.inputs = append(s.inputs, in)
	return &sqs.SendMessageOutput{MessageId: aws.String("msg-1")}, nil
}

func TestSendScopesMessageGroupIDAndWorkerAcceptsScopedAndLegacyGroups(t *testing.T) {
	sender := &captureSender{}
	const url = "https://sqs.us-east-1.amazonaws.com/123456789012/status.fifo"

	// 1. ValidID RunID on resume envelope -> review-status/run/<runID>
	resumeValid := Envelope{
		Version:   Version,
		Kind:      "resume",
		RequestID: strings.Repeat("a", 32),
		Event:     reviewstatus.Event{CheckAction: &reviewstatus.CheckActionRequest{RunID: "testrun000000001"}},
	}
	if _, err := Send(context.Background(), sender, url, resumeValid); err != nil {
		t.Fatal(err)
	}
	if got := aws.ToString(sender.inputs[0].MessageGroupId); got != "review-status/run/testrun000000001" {
		t.Fatalf("valid RunID MessageGroupId = %q", got)
	}

	// 2. Non-standard / long RunID -> hashed <= 83 chars
	resumeLong := Envelope{
		Version:   Version,
		Kind:      "resume",
		RequestID: strings.Repeat("b", 32),
		Event:     reviewstatus.Event{CheckAction: &reviewstatus.CheckActionRequest{RunID: strings.Repeat("X", 200)}},
	}
	if _, err := Send(context.Background(), sender, url, resumeLong); err != nil {
		t.Fatal(err)
	}
	gotLong := aws.ToString(sender.inputs[1].MessageGroupId)
	if !strings.HasPrefix(gotLong, "review-status/run/") || len(gotLong) > 83 || !ValidGroup(gotLong) {
		t.Fatalf("long RunID MessageGroupId = %q (len=%d)", gotLong, len(gotLong))
	}

	// 3. Workflow / refresh with long ExecutionARN -> hashed <= 83 chars
	wf := envelope()
	wf.Event.ExecutionARN = "arn:aws:states:us-east-1:123456789012:execution:ReviewMachine:" + strings.Repeat("z", 120)
	if _, err := Send(context.Background(), sender, url, wf); err != nil {
		t.Fatal(err)
	}
	gotExec := aws.ToString(sender.inputs[2].MessageGroupId)
	if !strings.HasPrefix(gotExec, "review-status/exec/") || len(gotExec) > 83 || !ValidGroup(gotExec) {
		t.Fatalf("ExecutionARN MessageGroupId = %q (len=%d)", gotExec, len(gotExec))
	}

	// 4. Resume without RunID or ExecutionARN -> falls back to legacy Group
	resumeEmpty := Envelope{
		Version:   Version,
		Kind:      "resume",
		RequestID: strings.Repeat("c", 32),
		Event:     reviewstatus.Event{CheckAction: &reviewstatus.CheckActionRequest{Delivery: "d"}},
	}
	if _, err := Send(context.Background(), sender, url, resumeEmpty); err != nil {
		t.Fatal(err)
	}
	if got := aws.ToString(sender.inputs[3].MessageGroupId); got != Group {
		t.Fatalf("fallback MessageGroupId = %q want %q", got, Group)
	}

	// Worker.Handle accepts legacy Group as well as valid scoped groups.
	for _, grp := range []string{Group, "review-status/run/testrun000000001", gotExec} {
		w, _, cb, calls := setup()
		e := envelope()
		body, _ := json.Marshal(e)
		raw, _ := json.Marshal(events.SQSEvent{Records: []events.SQSMessage{{
			MessageId:      messageID,
			EventSource:    "aws:sqs",
			EventSourceARN: queueARN,
			Body:           string(body),
			Attributes:     map[string]string{"MessageGroupId": grp, "SentTimestamp": "1"},
		}}})
		if err := w.Handle(context.Background(), raw); err != nil || *calls != 1 || cb.success != 1 {
			t.Fatalf("group %q rejected: calls=%d success=%d err=%v", grp, *calls, cb.success, err)
		}
	}

	// Worker.Handle rejects empty, trailing-slash, oversized, whitespace, and foreign groups.
	for _, badGrp := range []string{"", "other", "review-status/", "review-status/" + strings.Repeat("a", 120), "review-status/bad group", "review-status/bad\ngroup"} {
		w, store, _, calls := setup()
		e := envelope()
		body, _ := json.Marshal(e)
		raw, _ := json.Marshal(events.SQSEvent{Records: []events.SQSMessage{{
			MessageId:      messageID,
			EventSource:    "aws:sqs",
			EventSourceARN: queueARN,
			Body:           string(body),
			Attributes:     map[string]string{"MessageGroupId": badGrp, "SentTimestamp": "1"},
		}}})
		if err := w.Handle(context.Background(), raw); err != nil || *calls != 0 || len(store.objects) != 0 {
			t.Fatalf("bad group %q caused side effects: calls=%d objects=%d err=%v", badGrp, *calls, len(store.objects), err)
		}
	}
}
