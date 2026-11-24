package lifecycleruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambdacontext"
	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
)

// The update's own workflow, as named in testdata/events.
const updateMachine = "arn:aws:states:us-east-1:111122223333:stateMachine:MultiAgentReviewerLifecycle"

// expected is testdata/events/expected.json: for each event, the lifecycle
// stack rule that delivers it to the Failure function (none for events that
// are not the update's), and what the function then does. The CDK tests check
// the rules against the same events.
type expected map[string]struct {
	Rule   *string `json:"rule"`
	Action *string `json:"action"`
}

func readEvents(t *testing.T) (expected, map[string]events.CloudWatchEvent) {
	t.Helper()
	dir := filepath.Join("testdata", "events")
	raw, e := os.ReadFile(filepath.Join(dir, "expected.json"))
	if e != nil {
		t.Fatal(e)
	}
	var want expected
	if e = json.Unmarshal(raw, &want); e != nil {
		t.Fatal(e)
	}
	got := map[string]events.CloudWatchEvent{}
	for name := range want {
		raw, e := os.ReadFile(filepath.Join(dir, name+".json"))
		if e != nil {
			t.Fatal(e)
		}
		var event events.CloudWatchEvent
		if e = json.Unmarshal(raw, &event); e != nil {
			t.Fatalf("%s: %v", name, e)
		}
		got[name] = event
	}
	return want, got
}

// recorder notes what the Failure function did, in order.
type recorder struct {
	calls    []string
	fail     map[string]error
	released bool
}

func (r *recorder) target() failureTarget {
	return failureTarget{
		Interrupted: func(_ context.Context, execution, status string) error {
			r.calls = append(r.calls, "interrupted "+execution+" "+status)
			return r.fail["interrupted"]
		},
		Native: func(_ context.Context, event events.CloudWatchEvent) error {
			r.calls = append(r.calls, "native "+event.Source)
			return r.fail["native"]
		},
		Wake: func(context.Context) (bool, error) {
			r.calls = append(r.calls, "wake")
			return r.released, r.fail["wake"]
		},
	}
}

func TestEveryDeliveredEventAttemptsToWakeOrHandlesAnInterruption(t *testing.T) {
	want, all := readEvents(t)
	delivered := 0
	for name, w := range want {
		if w.Rule == nil {
			continue // no rule delivers it; see the CDK tests
		}
		delivered++
		t.Run(name, func(t *testing.T) {
			event := all[name]
			var expect []string
			switch *w.Action {
			case "wake":
				expect = []string{"wake"}
			case "native+wake":
				// The receipt is recorded before the woken step looks for it.
				expect = []string{"native " + event.Source, "wake"}
			case "interrupted":
				var d struct {
					Execution string `json:"executionArn"`
					Status    string `json:"status"`
				}
				_ = json.Unmarshal(event.Detail, &d)
				expect = []string{"interrupted " + d.Execution + " " + d.Status}
			default:
				t.Fatalf("unknown action %q", *w.Action)
			}
			// A recent timestamp keeps the delay's sub-microsecond precision, and
			// its monotonic reading keeps the delay bounds below immune to a
			// wall-clock adjustment.
			event.Time = time.Now().Add(-5 * time.Second)
			// Ordinary reviews cause no stack or backup events, so each one is
			// logged; other events are logged only when they ended a wait.
			everyEvent := event.Source == "aws.cloudformation" || event.Source == "aws.backup"
			for _, confirmation := range []struct {
				name     string
				released bool
			}{{"unconfirmed", false}, {"confirmed", true}} {
				t.Run(confirmation.name, func(t *testing.T) {
					logs := captureFailureLogs(t)
					r := &recorder{released: confirmation.released}
					target := r.target()
					recordWake := target.Wake
					var atWake float64
					target.Wake = func(ctx context.Context) (bool, error) {
						atWake = time.Since(event.Time).Seconds()
						if len(logctxtest.Without(t, logs.Bytes(), "work_phase")) != 0 {
							t.Fatalf("wake logged before the callback returned: %s", logs)
						}
						return recordWake(ctx)
					}
					started := time.Since(event.Time).Seconds()
					if e := onFailureEvent(context.Background(), updateMachine, target, event); e != nil {
						t.Fatal(e)
					}
					if !slices.Equal(r.calls, expect) {
						t.Fatalf("calls %q, want %q", r.calls, expect)
					}
					if *w.Action == "interrupted" || !confirmation.released && !everyEvent {
						if len(logctxtest.Without(t, logs.Bytes(), "work_phase")) != 0 {
							t.Fatalf("unexpected wake log: %s", logs)
						}
						return
					}
					line := assertWakeLog(t, logs.Bytes(), event, confirmation.released)
					delay, ok := line["delay_seconds"].(float64)
					if !ok || delay < started || delay > atWake {
						t.Fatalf("delay_seconds = %v, want between %v and %v before the wake", line["delay_seconds"], started, atWake)
					}
				})
			}
		})
	}
	if delivered < 10 {
		t.Fatalf("only %d delivered events are covered", delivered)
	}
}

func captureFailureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	t.Setenv("MAR_LOG_LEVEL", "DEBUG")
	logctx.Start(&logs, "lifecycle")
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

func assertWakeLog(t *testing.T, raw []byte, event events.CloudWatchEvent, released bool) map[string]any {
	t.Helper()
	lines := logctxtest.Lines(t, logctxtest.Without(t, raw, "work_phase"))
	if len(lines) != 1 {
		t.Fatalf("want one wake log, got %v", lines)
	}
	line := lines[0]
	// The wake fields and the standard log envelope leave no token field. A
	// detail type that fails the screen is left out.
	fields, detail := 9, any(logctx.Name(event.DetailType))
	if detail == "" {
		fields, detail = 8, nil
	}
	if len(line) != fields || line["msg"] != "lifecycle_wake" || line["level"] != map[bool]string{true: "INFO", false: "DEBUG"}[released] ||
		line["released"] != released ||
		line["component"] != "lifecycle" || line["time"] == nil ||
		line["source"] != event.Source || line["detail_type"] != detail ||
		line["event_time"] != event.Time.Format(time.RFC3339Nano) || line["delay_seconds"] == nil {
		t.Fatalf("unexpected wake log: %v", line)
	}
	return line
}

// parkedWaiter holds one parked wait's task token.
type parkedWaiter struct{ token string }

func (w *parkedWaiter) Look(context.Context) (int64, error)               { return 1, nil }
func (w *parkedWaiter) Park(context.Context, string, int64) (bool, error) { return true, nil }
func (w *parkedWaiter) Wake(context.Context) (string, error) {
	token := w.token
	w.token = ""
	return token, nil
}

// throttledTasks is Step Functions refusing every callback.
type throttledTasks struct{ sent int }

func (f *throttledTasks) SendTaskSuccess(context.Context, *sfn.SendTaskSuccessInput, ...func(*sfn.Options)) (*sfn.SendTaskSuccessOutput, error) {
	f.sent++
	return nil, &smithy.OperationError{ServiceID: "SFN", OperationName: "SendTaskSuccess", Err: &smithy.GenericAPIError{Code: "ThrottlingException", Message: "PRIVATE_SFN_RESPONSE"}}
}

// A wait that an event could not end is reported with the event that tried.
func TestAFailedWakeNamesItsEvent(t *testing.T) {
	want, all := readEvents(t)
	for name, w := range want {
		if w.Action == nil || *w.Action == "interrupted" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			event := all[name]
			logs := captureFailureLogs(t)
			tasks := &throttledTasks{}
			u := lifecycle.Updater{Signals: &parkedWaiter{token: "PRIVATE-TASK-TOKEN"}, Tasks: tasks}
			target := failureTarget{
				Native: func(context.Context, events.CloudWatchEvent) error { return nil },
				Wake:   u.WakeWithConfirmation,
			}
			if e := onFailureEvent(context.Background(), updateMachine, target, event); e != nil || tasks.sent != 1 {
				t.Fatalf("a failed callback failed the event or was not attempted once: %v, %d attempts", e, tasks.sent)
			}
			if strings.Contains(logs.String(), "PRIVATE") {
				t.Fatalf("token or AWS text reached the log: %s", logs)
			}
			var failed []map[string]any
			for _, line := range logctxtest.Lines(t, logctxtest.Without(t, logs.Bytes(), "work_phase")) {
				switch line["msg"] {
				case "lifecycle_wake_failed":
					failed = append(failed, line)
				case "lifecycle_wake":
					if line["released"] != false {
						t.Fatalf("a failed callback was logged as released: %v", line)
					}
				default:
					t.Fatalf("unexpected log line: %v", line)
				}
			}
			if len(failed) != 1 {
				t.Fatalf("want one lifecycle_wake_failed line, got %d: %s", len(failed), logs)
			}
			line := failed[0]
			// Step Functions' five-word detail type is not an AWS name the
			// screen admits; the source alone identifies it.
			var detailType any = event.DetailType
			if event.Source == "aws.states" {
				detailType = nil
			}
			if line["level"] != "WARN" || line["error_code"] != "ThrottlingException" ||
				line["reason"] != "could not continue the update workflow: AWS ThrottlingException" ||
				line["source"] != event.Source || line["detail_type"] != detailType ||
				line["event_time"] != event.Time.Format(time.RFC3339Nano) {
				t.Fatalf("failed wake lost its cause or event: %v", line)
			}
		})
	}
}

// A failed receipt must not keep Pause waiting until its re-check. Both
// failures are returned so EventBridge's retry runs them again, and each is
// logged once under its own name with its own cause and the event's identity,
// with no invocation_failed line repeating either.
func TestAReceiptFailureStillEndsTheWait(t *testing.T) {
	_, all := readEvents(t)
	event := all["review-task-stopped"]
	receiptErr := &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "private receipt text"}
	wakeErr := &smithy.GenericAPIError{Code: "ThrottlingException", Message: "private counter text"}
	for _, c := range []struct {
		name         string
		native, wake error
		released     bool
		lines        map[string]string // message to error_code
	}{
		{"receipt failure with a released wait", receiptErr, nil, true, map[string]string{"lifecycle_receipt_failed": "AccessDeniedException", "lifecycle_wake": ""}},
		{"waiter record failure", nil, wakeErr, false, map[string]string{"lifecycle_event_unrecorded": "ThrottlingException"}},
		{"both failures", receiptErr, wakeErr, false, map[string]string{"lifecycle_receipt_failed": "AccessDeniedException", "lifecycle_event_unrecorded": "ThrottlingException"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			logs := captureFailureLogs(t)
			r := &recorder{released: c.released, fail: map[string]error{}}
			var joined []error
			if c.native != nil {
				r.fail["native"] = c.native
				joined = append(joined, c.native)
			}
			if c.wake != nil {
				r.fail["wake"] = c.wake
				joined = append(joined, c.wake)
			}
			handler := logctx.Lambda(func(ctx context.Context, event events.CloudWatchEvent) error {
				return onFailureEvent(ctx, updateMachine, r.target(), event)
			})
			_, e := logctxtest.Invoke(t, context.Background(), handler, event)
			if e == nil || e.Error() != errors.Join(joined...).Error() ||
				(c.native != nil && !errors.Is(e, c.native)) || (c.wake != nil && !errors.Is(e, c.wake)) ||
				!slices.Equal(r.calls, []string{"native aws.ecs", "wake"}) {
				t.Fatalf("calls %q, error %v", r.calls, e)
			}
			lines := logctxtest.Lines(t, logctxtest.Without(t, logs.Bytes(), "work_phase"))
			if len(lines) != len(c.lines) {
				t.Fatalf("want %d lines, got %s", len(c.lines), logs)
			}
			seen := map[string]bool{}
			for _, line := range lines {
				msg := fmt.Sprint(line["msg"])
				code, ok := c.lines[msg]
				if !ok || seen[msg] || line["source"] != event.Source || line["event_time"] != event.Time.Format(time.RFC3339Nano) {
					t.Fatalf("unexpected or repeated line: %v", line)
				}
				seen[msg] = true
				if code != "" && (line["level"] != "ERROR" || line["error_code"] != code) {
					t.Fatalf("failure line lost its cause: %v", line)
				}
			}
			if strings.Contains(logs.String(), "private") {
				t.Fatalf("logs carry AWS's message text: %s", logs)
			}
		})
	}
}

// Without the update machine's ARN, no execution can be mistaken for the
// update's own; each is a review workflow that ended.
func TestUpdateMachineIsRecognizedOnlyByItsExactARN(t *testing.T) {
	_, all := readEvents(t)
	for _, machine := range []string{"", updateMachine + "Other"} {
		r := &recorder{}
		if e := onFailureEvent(context.Background(), machine, r.target(), all["update-execution-aborted"]); e != nil {
			t.Fatal(e)
		}
		if !slices.Equal(r.calls, []string{"native aws.states", "wake"}) {
			t.Fatalf("machine %q: calls %q", machine, r.calls)
		}
	}
}

func TestAnEventFromAnotherSourceIsAnErrorAndWakesNothing(t *testing.T) {
	_, all := readEvents(t)
	event := all["stack-application-updated"]
	event.Source, event.DetailType = "aws.s3", "Object Created"
	r := &recorder{}
	e := onFailureEvent(context.Background(), updateMachine, r.target(), event)
	if e == nil || !strings.Contains(e.Error(), `"aws.s3"`) || len(r.calls) != 0 {
		t.Fatalf("calls %q, error %v", r.calls, e)
	}
}

// An event that could not be recorded is retried by Lambda. It writes one
// Error naming the event and no wake line, so a retry cannot look like a
// second delivery, whichever rule delivered it and whatever the target
// reports about the wait.
func TestAnUnrecordedEventIsNamedAndWritesNoWakeLine(t *testing.T) {
	_, all := readEvents(t)
	for _, name := range []string{"stack-application-updated", "backup-history-completed", "history-cluster-resumed", "review-task-stopped"} {
		t.Run(name, func(t *testing.T) {
			event, ok := all[name]
			if !ok {
				t.Fatalf("missing fixture %s", name)
			}
			logs := captureFailureLogs(t)
			failed := errors.New("counter write failed")
			target := (&recorder{}).target()
			target.Wake = func(context.Context) (bool, error) { return true, failed }
			if e := onFailureEvent(context.Background(), updateMachine, target, event); !errors.Is(e, failed) {
				t.Fatalf("error = %v", e)
			}
			lines := logctxtest.Lines(t, logctxtest.Without(t, logs.Bytes(), "work_phase"))
			if len(lines) != 1 {
				t.Fatalf("want one line, got %v", lines)
			}
			line := lines[0]
			if line["msg"] != "lifecycle_event_unrecorded" || line["level"] != "ERROR" || line["source"] != event.Source ||
				line["event_time"] != event.Time.Format(time.RFC3339Nano) || line["delay_seconds"] == nil ||
				fmt.Sprint(line["error_types"]) != "[*errors.errorString]" {
				t.Fatalf("unexpected line: %v", line)
			}
			if _, has := line["released"]; has {
				t.Fatalf("unrecorded event reports a wake: %v", line)
			}
		})
	}
}

func TestWakeLogVolume(t *testing.T) {
	_, fixtures := readEvents(t)
	for _, tc := range []struct {
		name, event string
		released    bool
	}{
		{"review delivery", "review-task-stopped", false},
		{"released wait", "review-task-stopped", true},
		{"shared delivery with no wait", "stack-application-updated", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureFailureLogs(t)
			event, ok := fixtures[tc.event]
			if !ok {
				t.Fatalf("missing %s fixture", tc.event)
			}
			event.Time = time.Now().Add(-5 * time.Second)
			r := &recorder{released: tc.released}
			ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: logbudget.RequestID})
			handler := logctx.Lambda(func(ctx context.Context, event events.CloudWatchEvent) error {
				return onFailureEvent(ctx, updateMachine, r.target(), event)
			})
			if _, err := logctxtest.Invoke(t, ctx, handler, event); err != nil {
				t.Fatal(err)
			}
			want := []string{"wake"}
			if event.Source == "aws.ecs" {
				want = []string{"native aws.ecs", "wake"}
			}
			if !slices.Equal(r.calls, want) {
				t.Fatalf("handled event with %v, want %v", r.calls, want)
			}
			if tc.event == "stack-application-updated" {
				logbudgettest.Shared(t, "wake with no update waiting", 1, 1, logs.Bytes()) // illustrative stack/backup event per day
			} else {
				logbudgettest.Check(t, logbudget.Wake, logs.Bytes())
			}
		})
	}
}

// A lifecycle page that cannot read its installation binding or sign-in
// configuration answers 503. With the response itself at Debug, one Error per
// failed dependency carries the operation, cause and HTTP request. A binding
// that installation has not written yet is one Info refusal.
func TestLifecycleHTTPDependencyFailureIsAnError(t *testing.T) {
	for _, tc := range []struct {
		name, operation string
		binding, empty  bool
	}{
		{"binding", "read_installation_binding", false, false},
		{"binding not yet written", "read_installation_binding", false, true},
		{"sign-in configuration", "read_sign_in_configuration", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			aws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				target := r.Header.Get("X-Amz-Target")
				if target == "DynamoDB_20120810.GetItem" && tc.empty {
					w.Header().Set("Content-Type", "application/x-amz-json-1.0")
					fmt.Fprint(w, `{}`)
					return
				}
				if target == "DynamoDB_20120810.GetItem" && tc.binding {
					w.Header().Set("Content-Type", "application/x-amz-json-1.0")
					fmt.Fprint(w, `{"Item":{"data":{"S":"{\"binding\":{\"owner_id\":7,\"origin\":\"https://controller.example\"}}"}}}`)
					return
				}
				w.Header().Set("Content-Type", "application/x-amz-json-1.1")
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprintf(w, `{"__type":"ResourceNotFoundException","message":"PRIVATE_SERVICE_TEXT %s"}`, target)
			}))
			defer aws.Close()
			cfg := awssdk.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("id", "secret", ""),
				BaseEndpoint: awssdk.String(aws.URL), RetryMaxAttempts: 1, HTTPClient: aws.Client()}
			handler, err := Handler("lifecycle-http", cfg, func(name string) string {
				return map[string]string{"MAR_LIFECYCLE_TABLE": "lifecycle"}[name]
			})
			if err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			prior := slog.Default()
			slog.SetDefault(logctx.New(&logs, "lifecycle"))
			t.Cleanup(func() { slog.SetDefault(prior) })
			serve := handler.(func(context.Context, events.LambdaFunctionURLRequest) (events.LambdaFunctionURLResponse, error))
			response, err := serve(context.Background(), events.LambdaFunctionURLRequest{RawPath: "/", RequestContext: events.LambdaFunctionURLRequestContext{
				RequestID: "http-one", DomainName: "controller.example", HTTP: events.LambdaFunctionURLRequestContextHTTPDescription{Method: http.MethodGet},
			}})
			if err != nil || response.StatusCode != 503 {
				t.Fatalf("response=%+v err=%v", response, err)
			}
			lines := logctxtest.Lines(t, logs.Bytes())
			if tc.empty {
				if len(lines) != 1 || lines[0]["level"] != "INFO" || lines[0]["msg"] != "lifecycle_http_unavailable" ||
					lines[0]["operation"] != "read_installation_binding" || lines[0]["reason"] != "binding_missing" || lines[0]["http_request_id"] != "http-one" {
					t.Fatalf("missing binding records: %s", &logs)
				}
				return
			}
			var errors []map[string]any
			for _, line := range lines {
				if line["level"] == "ERROR" {
					errors = append(errors, line)
				}
			}
			if len(errors) != 1 || errors[0]["msg"] != "lifecycle_http_unavailable" || errors[0]["operation"] != tc.operation ||
				errors[0]["reason"] != "read_failed" || errors[0]["http_request_id"] != "http-one" || errors[0]["error_code"] != "ResourceNotFoundException" ||
				strings.Contains(logs.String(), "PRIVATE_SERVICE_TEXT") {
				t.Fatalf("dependency failure records: %s", &logs)
			}
		})
	}
}
