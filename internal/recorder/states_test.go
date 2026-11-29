package recorder

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
)

// EventBridge sends epoch milliseconds and the Step Functions API uses fractional seconds.
var wireEndStop = endStop.Add(347 * time.Millisecond)

func execution(name, run string) string { return statePrefix + ":execution:" + name + ":" + run }

func endEvent(t *testing.T, name, execution, status string) string {
	return endEventAt(t, name, execution, status, wireEndStop)
}

func endEventAt(t *testing.T, name, execution, status string, stop time.Time) string {
	return renderEvent(t, "aws.states", "Step Functions Execution Status Change", map[string]any{
		"stateMachineArn": machineARN(name), "executionArn": execution, "status": status,
		"stopDate": stop.UnixMilli(), "output": "PRIVATE OUT", "input": "PRIVATE IN",
	})
}

func apiTime(t time.Time) float64 { return float64(t.UnixMilli()) / 1000 }

func description(t *testing.T, name, arn, status string, input cloudstage.PrepareRequest) map[string]any {
	return map[string]any{
		"stateMachineArn": machineARN(name), "executionArn": arn, "status": status,
		"name": arn[strings.LastIndexByte(arn, ':')+1:], "startDate": float64(endStart.UnixMilli()) / 1000,
		"stopDate": float64(wireEndStop.UnixMilli()) / 1000, "input": string(jsonBytes(t, input)),
		"redriveCount": 0, "cause": "PRIVATE DESCRIPTION ERROR",
	}
}

func describes(t *testing.T, f *awsTransport, desc map[string]any) {
	t.Helper()
	f.describe = func(int) (int, string) { return 200, string(jsonBytes(t, desc)) }
}

func timedEvent(id, previous int, kind string, timestamp time.Time) map[string]any {
	return map[string]any{"id": id, "previousEventId": previous, "type": kind, "timestamp": float64(timestamp.UnixMilli()) / 1000}
}

// closing is a terminal execution event with the error and a private cause
// Step Functions records on an unsuccessful one.
func closing(id, previous int, kind string, timestamp time.Time, code string) map[string]any {
	e := timedEvent(id, previous, kind, timestamp)
	if detail := map[string]string{"ExecutionFailed": "executionFailedEventDetails", "ExecutionAborted": "executionAbortedEventDetails",
		"ExecutionTimedOut": "executionTimedOutEventDetails"}[kind]; detail != "" {
		e[detail] = map[string]string{"error": code, "cause": "PRIVATE CAUSE"}
	}
	return e
}

func named(e map[string]any, state string) map[string]any {
	key := "stateEnteredEventDetails"
	if strings.HasSuffix(e["type"].(string), "Exited") {
		key = "stateExitedEventDetails"
	}
	e[key] = map[string]any{"name": state, "input": "PRIVATE"}
	return e
}

func page(t *testing.T, next int, events ...map[string]any) *http.Response {
	doc := map[string]any{"events": events}
	if next != 0 {
		doc["nextToken"] = fmt.Sprintf("page-%d", next)
	}
	return response(200, string(jsonBytes(t, doc)))
}

func TestRecorderExecutionEnd(t *testing.T) {
	for _, tc := range []struct {
		name, status, terminal string
		machine, executionName string
		generation             int64
	}{
		{"review", "SUCCEEDED", "ExecutionSucceeded", review, runID, 0},
		{"review failed", "FAILED", "ExecutionFailed", review, runID, 0},
		{"canary timeout", "TIMED_OUT", "ExecutionTimedOut", canary, runID, 0},
		{"resume canary", "ABORTED", "ExecutionAborted", canary, "resume-" + runID + "-2", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f, logs := startHandler(t)
			arn := execution(tc.machine, tc.executionName)
			req := testInput()
			if tc.generation != 0 {
				req.Recovery = &cloudstage.RecoveryReference{Generation: tc.generation}
			}
			describes(t, f, description(t, tc.machine, arn, tc.status, req))
			f.history = func(p int) *http.Response {
				entry := timedEvent(2, 1, "TaskStateEntered", endStart)
				entry["stateEnteredEventDetails"] = map[string]any{"name": "ReviewMachineFinalizeRetry2", "input": "PRIVATE"}
				launch := timedEvent(3, 2, "TaskSubmitted", endStart)
				launch["taskSubmittedEventDetails"] = map[string]any{"resourceType": "ecs",
					"output": fmt.Sprintf(`{"Tasks":[{"TaskArn":%q,"Overrides":"PRIVATE"}]}`, task)}
				if p%2 == 1 {
					return page(t, p+1, timedEvent(1, 0, "ExecutionStarted", endStart), entry)
				}
				return page(t, 0, launch, closing(4, 3, tc.terminal, wireEndStop, "States.TaskFailed"))
			}
			body := endEvent(t, tc.machine, arn, tc.status)
			invoke(t, h, body, time.Now().Add(time.Minute), false)
			key := fmt.Sprintf("runs/abcdefghijklmnop/execution-end/%d-0.json", tc.generation)
			first := bytes.Clone(f.objects[key])
			var record ExecutionEnd
			if err := json.Unmarshal(first, &record); err != nil || record.Status != tc.status ||
				record.SchemaVersion != "execution-end.v1" || record.Generation == nil || *record.Generation != tc.generation ||
				record.ExecutionARN != arn || record.StoppedAt == nil || !record.StoppedAt.Equal(wireEndStop) ||
				record.History == nil || len(*record.History) != 4 || (*record.History)[3].Type != tc.terminal ||
				record.Tasks == nil || len(*record.Tasks) != 1 || (*record.Tasks)[0].TaskARN == nil ||
				*(*record.Tasks)[0].TaskARN != task || (*record.Tasks)[0].LaunchOrdinal == nil || *(*record.Tasks)[0].LaunchOrdinal != 1 ||
				(tc.status == "SUCCEEDED") != (record.Unavailable["cause"] == "not_reported") ||
				(tc.status == "SUCCEEDED") != (record.Error == nil) || bytes.Contains(first, []byte("PRIVATE")) {
				t.Fatalf("wrong end record at %s: %s (%v)", key, first, err)
			}
			want := []string{"gate", "describe", "history", "history", "register", "put", "finish-read", "finish"}
			if !slices.Equal(want, f.operations) {
				t.Fatalf("got %v, want %v", f.operations, want)
			}
			assertLog(t, logs, "")
			f.pages = 0
			invoke(t, h, body, time.Now().Add(time.Minute), false)
			if f.writes != 1 || !bytes.Equal(first, f.objects[key]) {
				t.Fatal("end was overwritten on redelivery")
			}
			assertLog(t, logs, "")
		})
	}
}

func TestRecorderExecutionEndRefusalsAndRetries(t *testing.T) {
	for _, tc := range []struct {
		name, operation string
		retry           bool
		setup           func(*testing.T, *awsTransport, map[string]any)
	}{
		{"missing description", "", true, func(_ *testing.T, f *awsTransport, _ map[string]any) {
			f.describe = func(int) (int, string) { return 400, `{"__type":"ExecutionDoesNotExist"}` }
		}},
		{"throttled description", "", true, func(_ *testing.T, f *awsTransport, _ map[string]any) {
			f.describe = func(int) (int, string) { return 400, `{"__type":"ThrottlingException"}` }
		}},
		{"unexpected description error", "describe_execution", true, func(_ *testing.T, f *awsTransport, _ map[string]any) {
			f.describe = func(int) (int, string) { return 400, `{"__type":"AccessDeniedException","message":"PRIVATE fail"}` }
		}},
		{"wrong bucket", "validate_execution_input", false, func(t *testing.T, _ *awsTransport, d map[string]any) {
			req := testInput()
			req.Bucket = "other-bucket"
			d["input"] = string(jsonBytes(t, req))
		}},
		{"wrong run", "validate_execution_input", false, func(t *testing.T, _ *awsTransport, d map[string]any) {
			req := testInput()
			req.RunID = "aaaaaaaaaaaaaaaa"
			d["input"] = string(jsonBytes(t, req))
		}},
		{"invalid generation", "validate_execution_input", false, func(t *testing.T, _ *awsTransport, d map[string]any) {
			req := testInput()
			req.Recovery = &cloudstage.RecoveryReference{Generation: -1}
			d["input"] = string(jsonBytes(t, req))
		}},
		{"terminal event not yet in history", "", true, func(t *testing.T, f *awsTransport, _ map[string]any) {
			f.history = func(int) *http.Response { return page(t, 0, timedEvent(1, 0, "ExecutionStarted", endStart)) }
		}},
		{"history starts with terminal event", "read_history", true, func(t *testing.T, f *awsTransport, _ map[string]any) {
			f.history = func(int) *http.Response { return page(t, 0, timedEvent(1, 0, "ExecutionSucceeded", wireEndStop)) }
		}},
		{"missing history page", "read_history", true, func(t *testing.T, f *awsTransport, _ map[string]any) {
			f.history = func(p int) *http.Response {
				if p == 1 {
					return page(t, 2, timedEvent(1, 0, "ExecutionStarted", endStart))
				}
				return page(t, 0, timedEvent(3, 2, "ExecutionSucceeded", wireEndStop))
			}
		}},
		{"repeated history page", "read_history", true, func(t *testing.T, f *awsTransport, _ map[string]any) {
			f.history = func(int) *http.Response { return page(t, 2, timedEvent(1, 0, "ExecutionStarted", endStart)) }
		}},
		{"invalid previous ID", "validate_history", false, func(t *testing.T, f *awsTransport, _ map[string]any) {
			f.history = func(int) *http.Response {
				return page(t, 0, timedEvent(1, 0, "ExecutionStarted", endStart), timedEvent(2, 2, "ExecutionSucceeded", wireEndStop))
			}
		}},
		// Nothing follows a success, so the event's own terminal event can never appear.
		{"success without its time", "validate_history", false, func(t *testing.T, f *awsTransport, _ map[string]any) {
			f.history = func(int) *http.Response {
				last := timedEvent(2, 1, "ExecutionSucceeded", wireEndStop)
				delete(last, "timestamp")
				return page(t, 0, timedEvent(1, 0, "ExecutionStarted", endStart), last)
			}
		}},
		// Only an earlier terminal event: a redrive's own may not be in the history yet.
		{"earlier terminal event only", "", true, func(t *testing.T, f *awsTransport, _ map[string]any) {
			f.history = func(int) *http.Response {
				return page(t, 0, timedEvent(1, 0, "ExecutionStarted", endStart), closing(2, 1, "ExecutionFailed", wireEndStop.Add(-time.Millisecond), "States.TaskFailed"),
					timedEvent(3, 2, "ExecutionRedriven", wireEndStop.Add(-time.Millisecond)))
			}
		}},
		// A terminal event at or after the stop time cannot be lagging behind it.
		{"terminal event of another status at the stop time", "validate_history", false, func(t *testing.T, f *awsTransport, _ map[string]any) {
			f.history = func(int) *http.Response {
				return page(t, 0, timedEvent(1, 0, "ExecutionStarted", endStart), closing(2, 1, "ExecutionFailed", wireEndStop, "States.TaskFailed"))
			}
		}},
		{"success before the stop time", "validate_history", false, func(t *testing.T, f *awsTransport, _ map[string]any) {
			f.history = func(int) *http.Response {
				return page(t, 0, timedEvent(1, 0, "ExecutionStarted", endStart), timedEvent(2, 1, "ExecutionSucceeded", wireEndStop.Add(-time.Second)))
			}
		}},
		{"terminal event after the stop time", "validate_history", false, func(t *testing.T, f *awsTransport, _ map[string]any) {
			f.history = func(int) *http.Response {
				return page(t, 0, timedEvent(1, 0, "ExecutionStarted", endStart), timedEvent(2, 1, "ExecutionSucceeded", wireEndStop.Add(time.Millisecond)))
			}
		}},
		{"second terminal event without a redrive", "validate_history", false, func(t *testing.T, f *awsTransport, _ map[string]any) {
			f.history = func(int) *http.Response {
				return page(t, 0, timedEvent(1, 0, "ExecutionStarted", endStart), closing(2, 1, "ExecutionFailed", endStart, "States.TaskFailed"),
					timedEvent(3, 2, "ExecutionSucceeded", wireEndStop))
			}
		}},
		{"oversized page", "read_history", false, func(_ *testing.T, f *awsTransport, _ map[string]any) {
			f.history = func(int) *http.Response { r := response(200, "{}"); r.ContentLength = (32 << 20) + 1; return r }
		}},
		{"page cap", "read_history", false, func(t *testing.T, f *awsTransport, _ map[string]any) {
			f.history = func(n int) *http.Response {
				if n == 1 {
					return page(t, 2, timedEvent(1, 0, "ExecutionStarted", endStart))
				}
				return page(t, n+1, timedEvent(n, n-1, "PassStateEntered", endStart))
			}
		}},
		{"event cap", "read_history", false, func(t *testing.T, f *awsTransport, _ map[string]any) {
			f.history = largeHistory(t, 25001)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f, logs := startHandler(t)
			desc := description(t, review, executionARN, "SUCCEEDED", testInput())
			describes(t, f, desc)
			f.history = func(int) *http.Response {
				return page(t, 0, timedEvent(1, 0, "ExecutionStarted", endStart), timedEvent(2, 1, "ExecutionSucceeded", wireEndStop))
			}
			tc.setup(t, f, desc)
			invoke(t, h, endEvent(t, review, executionARN, "SUCCEEDED"), time.Now().Add(time.Minute), tc.retry)
			assertDeliveryLog(t, logs, tc.operation, tc.retry)
			if f.writes != 0 || slices.Contains(f.operations, "register") {
				t.Fatalf("incomplete or invalid evidence reached the writer: %v", f.operations)
			}
			if tc.name == "page cap" && f.pages != 1024 {
				t.Fatalf("request cap hit at %d pages", f.pages)
			}
			if tc.name == "event cap" && f.pages != 501 {
				t.Fatalf("event cap hit at %d pages", f.pages)
			}
		})
	}
}

// The conflict read-back validates a stored record with the derivation's own
// rules, so it refuses a record the derivation could not have written.
func TestRecorderRefusesIncompleteStoredHistoryOnConflict(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*ExecutionEnd)
	}{
		{"missing start", func(r *ExecutionEnd) { (*r.History)[0].Type = "PassStateEntered" }},
		{"missing middle event", func(r *ExecutionEnd) { *r.History = slices.Delete(*r.History, 1, 2) }},
		{"missing terminal", func(r *ExecutionEnd) { *r.History = (*r.History)[:6] }},
		{"second terminal event without a redrive", func(r *ExecutionEnd) {
			(*r.History)[1].Type, (*r.History)[1].Unavailable = "ExecutionTimedOut", map[string]string{"error": "not_reported"}
		}},
		{"exit of another entry of the same state", func(r *ExecutionEnd) {
			(*r.ControlStates)[0].ExitedAt = (*r.ControlStates)[1].ExitedAt
		}},
		{"own exit left out", func(r *ExecutionEnd) {
			(*r.ControlStates)[0].ExitedAt, (*r.ControlStates)[0].Unavailable = nil, map[string]string{"exited_at": "not_reported"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f, logs := startHandler(t)
			describes(t, f, description(t, review, executionARN, "SUCCEEDED", testInput()))
			at := func(i int) time.Time { return endStart.Add(time.Duration(i) * time.Second) }
			f.history = func(int) *http.Response {
				return page(t, 0, timedEvent(1, 0, "ExecutionStarted", at(1)), timedEvent(2, 1, "PassStateEntered", at(2)),
					named(timedEvent(3, 2, "TaskStateEntered", at(3)), "ReviewMachineReportFailure"),
					named(timedEvent(4, 3, "TaskStateExited", at(4)), "ReviewMachineReportFailure"),
					named(timedEvent(5, 4, "TaskStateEntered", at(5)), "ReviewMachineReportFailure"),
					named(timedEvent(6, 5, "TaskStateExited", at(6)), "ReviewMachineReportFailure"),
					timedEvent(7, 6, "ExecutionSucceeded", wireEndStop))
			}
			event := endEvent(t, review, executionARN, "SUCCEEDED")
			invoke(t, h, event, time.Now().Add(time.Minute), false)
			assertLog(t, logs, "")
			key := ExecutionEndKey(runID, 0, 0)
			first, err := DecodeExecutionEnd(f.objects[key], runID, 0, 0)
			if err != nil || first.History == nil || len(*first.History) != 7 || len(*first.ControlStates) != 2 ||
				!(*first.ControlStates)[0].ExitedAt.Equal(at(4)) || !(*first.ControlStates)[1].ExitedAt.Equal(at(6)) {
				t.Fatalf("first delivery did not write the complete history: %s (%v)", f.objects[key], err)
			}
			tc.edit(&first)
			bad := jsonBytes(t, first)
			f.objects[key], f.pages = bytes.Clone(bad), 0
			invoke(t, h, event, time.Now().Add(time.Minute), false)
			assertLog(t, logs, "compare_record")
			if f.writes != 1 || !bytes.Equal(f.objects[key], bad) {
				t.Fatal("conflict read-back overwrote a stored object")
			}
		})
	}
}

func TestRecorderQuietTransientDescriptionFailures(t *testing.T) {
	for _, tc := range []struct {
		status, attempts int
		code, operation  string
	}{
		{503, 2, "InternalError", ""},
		{504, 2, "GatewayTimeout", ""},
		{400, 1, "KmsThrottlingException", ""},
		{400, 1, "OtherKmsThrottlingException", "describe_execution"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			h, f, logs := startHandler(t)
			f.describe = func(int) (int, string) { return tc.status, fmt.Sprintf(`{"__type":%q}`, tc.code) }
			invoke(t, h, endEvent(t, review, executionARN, "SUCCEEDED"), time.Now().Add(time.Minute), true)
			assertDeliveryLog(t, logs, tc.operation, true)
			if f.descriptions != tc.attempts || f.pages != 0 || f.writes != 0 {
				t.Fatalf("unexpected operations: %v", f.operations)
			}
		})
	}
}

func largeHistory(t *testing.T, count int) func(int) *http.Response {
	return func(n int) *http.Response {
		events := make([]map[string]any, 0, 50)
		last := min(n*50, count)
		for i := (n-1)*50 + 1; i <= last; i++ {
			// Every event carries the largest new fact it can: a 96-character
			// error name or a verified callback binding.
			e := failing(i, i-1, "TaskFailed", "ecs", "E"+strings.Repeat("x", 95))
			if i%2 == 1 {
				e = completed(i, i-1, string(jsonBytes(t, map[string]string{"task_arn": task, "run_id": runID, "stage": "review",
					"committed_result_sha256": strings.Repeat("ab", 32)})), false)
			}
			if i == 1 {
				e["type"] = "ExecutionStarted"
				e["executionStartedEventDetails"] = map[string]string{"input": strings.Repeat("x", 256<<10)}
			}
			if i == count {
				e = timedEvent(i, i-1, "ExecutionSucceeded", wireEndStop)
			}
			events = append(events, e)
		}
		next := 0
		if last < count {
			next = n + 1
		}
		return page(t, next, events...)
	}
}

func TestRecorderLargestHistory(t *testing.T) {
	h, f, logs := startHandler(t)
	describes(t, f, description(t, review, executionARN, "SUCCEEDED", testInput()))
	f.history = largeHistory(t, 25000)
	// The function's configured 120-second timeout, so the work deadline is the deployed one.
	invoke(t, h, endEvent(t, review, executionARN, "SUCCEEDED"), time.Now().Add(120*time.Second), false)
	var record struct {
		History []json.RawMessage `json:"history"`
	}
	body := f.objects["runs/abcdefghijklmnop/execution-end/0-0.json"]
	if err := json.Unmarshal(body, &record); err != nil || len(record.History) != 25000 || f.pages != 500 ||
		bytes.Count(body, []byte(`"committed_result_sha256"`)) != 12499 || bytes.Count(body, []byte(`"error":"Ex`)) != 12499 {
		t.Fatalf("largest history lost events: %d events, %d pages, %v", len(record.History), f.pages, err)
	}
	t.Logf("25000 events, 500 pages, %d retained bytes", len(body))
	assertLog(t, logs, "")
}

// Reading stops at the page that holds the event's own terminal event, so a
// later page, here one over the size limit, is not requested. The caps count
// every page read, including all of the page that holds the terminal event,
// and the later attempt, whose history includes the oversized page, is refused.
func TestRecorderRequestsNoPageAfterTheEventsOwnTerminalEvent(t *testing.T) {
	h, f, logs := startHandler(t)
	describes(t, f, description(t, review, executionARN, "FAILED", testInput()))
	f.history = func(n int) *http.Response {
		if n == 1 {
			return page(t, 2, timedEvent(1, 0, "ExecutionStarted", endStart), closing(2, 1, "ExecutionFailed", wireEndStop, "States.TaskFailed"),
				timedEvent(3, 2, "ExecutionRedriven", wireEndStop.Add(time.Second)))
		}
		r := response(200, "{}")
		r.ContentLength = (32 << 20) + 1
		return r
	}
	invoke(t, h, endEventAt(t, review, executionARN, "FAILED", wireEndStop), time.Now().Add(time.Minute), false)
	assertLog(t, logs, "")
	record, err := DecodeExecutionEnd(f.objects[ExecutionEndKey(runID, 0, 0)], runID, 0, 0)
	if err != nil || len(*record.History) != 2 || f.pages != 1 {
		t.Fatalf("attempt 0 not recorded from the history up to its terminal event: %d pages (%v)", f.pages, err)
	}
	f.pages = 0
	invoke(t, h, endEventAt(t, review, executionARN, "SUCCEEDED", wireEndStop.Add(time.Minute)), time.Now().Add(time.Minute), false)
	assertLog(t, logs, "read_history")
	if f.writes != 1 {
		t.Fatal("a history over the limit was recorded")
	}
}

// MAR's race: attempt 0's first delivery arrives before its terminal event is
// in the history and is retried; the execution is redriven before the
// redelivery. The redelivery still writes attempt 0's record from the history
// cut at its own terminal event, and attempt 1's event writes attempt 1's.
func TestRecorderRecordsEachAttemptWhenARedriveWinsTheRace(t *testing.T) {
	h, f, logs := startHandler(t)
	desc := description(t, review, executionARN, "FAILED", testInput())
	describes(t, f, desc)
	started := timedEvent(1, 0, "ExecutionStarted", endStart)
	failedAt, redriveAt, succeededAt := wireEndStop, wireEndStop.Add(time.Minute), wireEndStop.Add(2*time.Minute)
	failed := closing(2, 1, "ExecutionFailed", failedAt, "States.TaskFailed")
	redriven := timedEvent(3, 2, "ExecutionRedriven", redriveAt)
	f.history = func(int) *http.Response { return page(t, 0, started) }
	firstEvent := endEventAt(t, review, executionARN, "FAILED", failedAt)
	invoke(t, h, firstEvent, time.Now().Add(time.Minute), true)
	assertLog(t, logs, "")

	// Redriven and still running: the description no longer describes attempt 0.
	desc["status"], desc["redriveCount"], desc["redriveDate"] = "RUNNING", 1, apiTime(redriveAt)
	delete(desc, "stopDate")
	describes(t, f, desc)
	f.history, f.pages = func(int) *http.Response { return page(t, 0, started, failed, redriven) }, 0
	invoke(t, h, firstEvent, time.Now().Add(time.Minute), false)
	assertLog(t, logs, "")
	first, err := DecodeExecutionEnd(f.objects[ExecutionEndKey(runID, 0, 0)], runID, 0, 0)
	if err != nil || first.Status != "FAILED" || aws.ToString(first.Error) != "States.TaskFailed" ||
		!first.StoppedAt.Equal(failedAt) || len(*first.History) != 2 {
		t.Fatalf("attempt 0 not recorded from its own history: %s (%v)", f.objects[ExecutionEndKey(runID, 0, 0)], err)
	}

	desc["status"], desc["stopDate"] = "SUCCEEDED", apiTime(succeededAt)
	describes(t, f, desc)
	f.history, f.pages = func(int) *http.Response {
		return page(t, 0, started, failed, redriven, timedEvent(4, 3, "ExecutionSucceeded", succeededAt))
	}, 0
	invoke(t, h, endEventAt(t, review, executionARN, "SUCCEEDED", succeededAt), time.Now().Add(time.Minute), false)
	assertLog(t, logs, "")
	second, err := DecodeExecutionEnd(f.objects[ExecutionEndKey(runID, 0, 1)], runID, 0, 1)
	if err != nil || second.Status != "SUCCEEDED" || second.Error != nil || len(*second.History) != 4 || !second.StoppedAt.Equal(succeededAt) {
		t.Fatalf("attempt 1 not recorded: %s (%v)", f.objects[ExecutionEndKey(runID, 0, 1)], err)
	}

	// Attempt 0's event delivered again after both are recorded is a duplicate.
	saved := bytes.Clone(f.objects[ExecutionEndKey(runID, 0, 0)])
	f.pages = 0
	invoke(t, h, firstEvent, time.Now().Add(time.Minute), false)
	assertLog(t, logs, "")
	if f.writes != 2 || !bytes.Equal(saved, f.objects[ExecutionEndKey(runID, 0, 0)]) {
		t.Fatal("a redelivered event changed the stored records")
	}
}

// History can lag the event: the delivery is retried quietly until the
// terminal event appears, then recorded.
func TestRecorderWaitsForTheTerminalEventInHistory(t *testing.T) {
	h, f, logs := startHandler(t)
	describes(t, f, description(t, review, executionARN, "SUCCEEDED", testInput()))
	started := timedEvent(1, 0, "ExecutionStarted", endStart)
	f.history = func(int) *http.Response { return page(t, 0, started, timedEvent(2, 1, "PassStateEntered", endStart)) }
	event := endEvent(t, review, executionARN, "SUCCEEDED")
	invoke(t, h, event, time.Now().Add(time.Minute), true)
	assertLog(t, logs, "")
	if f.writes != 0 {
		t.Fatal("recorded before the terminal event was in the history")
	}
	f.history, f.pages = func(int) *http.Response {
		return page(t, 0, started, timedEvent(2, 1, "PassStateEntered", endStart), timedEvent(3, 2, "ExecutionSucceeded", wireEndStop))
	}, 0
	invoke(t, h, event, time.Now().Add(time.Minute), false)
	assertLog(t, logs, "")
	if _, err := DecodeExecutionEnd(f.objects[ExecutionEndKey(runID, 0, 0)], runID, 0, 0); err != nil || f.writes != 1 {
		t.Fatalf("not recorded once the history caught up: %v", err)
	}
}

// Each attempt's admission outcome, error and control states come from its
// own events. Attempt 0 fails in Admission; attempt 1 resumes after it and
// fails in reporting, so it states no admission outcome of its own.
func TestRecorderKeepsEachAttemptsOwnFacts(t *testing.T) {
	h, f, logs := startHandler(t)
	at := func(i int) time.Time { return endStart.Add(time.Duration(i) * time.Second) }
	failed0, failed1 := wireEndStop, wireEndStop.Add(time.Minute)
	history := []map[string]any{
		timedEvent(1, 0, "ExecutionStarted", at(1)),
		named(timedEvent(2, 1, "TaskStateEntered", at(2)), "ReviewMachineAdmission"),
		timedEvent(3, 2, "TaskScheduled", at(3)),
		timedEvent(4, 3, "TaskFailed", at(4)),
		named(timedEvent(5, 4, "TaskStateEntered", at(5)), "ReviewMachineReportFailure"),
		named(timedEvent(6, 5, "TaskStateExited", at(6)), "ReviewMachineReportFailure"),
		closing(7, 6, "ExecutionFailed", failed0, "States.TaskFailed"),
		timedEvent(8, 7, "ExecutionRedriven", failed0.Add(time.Second)),
		named(timedEvent(9, 8, "TaskStateEntered", failed0.Add(2*time.Second)), "ReviewMachineReportFailure"),
		named(timedEvent(10, 9, "TaskStateExited", failed0.Add(3*time.Second)), "ReviewMachineReportFailure"),
		closing(11, 10, "ExecutionFailed", failed1, "States.Runtime"),
	}
	desc := description(t, review, executionARN, "FAILED", testInput())
	desc["redriveCount"], desc["stopDate"], desc["error"] = 1, apiTime(failed1), "States.Runtime"
	describes(t, f, desc)
	f.history = func(int) *http.Response { return page(t, 0, history...) }
	for _, stop := range []time.Time{failed0, failed1} {
		f.pages = 0
		invoke(t, h, endEventAt(t, review, executionARN, "FAILED", stop), time.Now().Add(time.Minute), false)
		assertLog(t, logs, "")
	}
	first, err0 := DecodeExecutionEnd(f.objects[ExecutionEndKey(runID, 0, 0)], runID, 0, 0)
	second, err1 := DecodeExecutionEnd(f.objects[ExecutionEndKey(runID, 0, 1)], runID, 0, 1)
	if err0 != nil || aws.ToString(first.Admission) != "admission_failed" || aws.ToString(first.Error) != "States.TaskFailed" ||
		len(*first.ControlStates) != 1 || (*first.ControlStates)[0].EnteredEventID != 5 || len(*first.History) != 7 {
		t.Fatalf("attempt 0 facts: %s (%v)", f.objects[ExecutionEndKey(runID, 0, 0)], err0)
	}
	if err1 != nil || second.Admission != nil || second.Unavailable["admission_outcome"] != "not_applicable" ||
		aws.ToString(second.Error) != "States.Runtime" || len(*second.ControlStates) != 1 ||
		(*second.ControlStates)[0].EnteredEventID != 9 || len(*second.History) != 11 {
		t.Fatalf("attempt 1 borrowed facts: %s (%v)", f.objects[ExecutionEndKey(runID, 0, 1)], err1)
	}
}

// Step Functions never redrives a successful execution, so a history that
// does is refused by the derivation rather than recorded.
func TestRecorderRefusesARedriveAfterSuccess(t *testing.T) {
	h, f, logs := startHandler(t)
	describes(t, f, description(t, review, executionARN, "FAILED", testInput()))
	later := wireEndStop.Add(time.Minute)
	f.history = func(int) *http.Response {
		return page(t, 0, timedEvent(1, 0, "ExecutionStarted", endStart), timedEvent(2, 1, "ExecutionSucceeded", wireEndStop),
			timedEvent(3, 2, "ExecutionRedriven", wireEndStop.Add(time.Second)), closing(4, 3, "ExecutionFailed", later, "States.TaskFailed"))
	}
	invoke(t, h, endEventAt(t, review, executionARN, "FAILED", later), time.Now().Add(time.Minute), false)
	assertLog(t, logs, "validate_history")
	if f.writes != 0 {
		t.Fatal("an impossible history was recorded")
	}
}

// failing is a failure or timeout event whose details carry an error name and
// a private cause.
func failing(id, previous int, kind, resourceType, code string) map[string]any {
	e := timedEvent(id, previous, kind, endStart.Add(time.Duration(id)*time.Second))
	detail := map[string]any{"error": code, "cause": "PRIVATE CAUSE"}
	if resourceType != "" {
		detail["resourceType"], detail["resource"] = resourceType, "invoke"
	}
	e[strings.ToLower(kind[:1])+kind[1:]+"EventDetails"] = detail
	return e
}

// completed is an ECS TaskSucceeded event with the given output.
func completed(id, previous int, output string, truncated bool) map[string]any {
	e := timedEvent(id, previous, "TaskSucceeded", endStart.Add(time.Duration(id)*time.Second))
	e["taskSucceededEventDetails"] = map[string]any{"resourceType": "ecs", "resource": "runTask.sync", "output": output,
		"outputDetails": map[string]bool{"truncated": truncated}}
	return e
}

// The end record keeps each failure's error name and each ECS callback's
// verified result binding, the two history facts that exist nowhere else once
// Step Functions history expires. Causes and unverifiable values never are.
func TestRecorderKeepsFailureNamesAndCallbackBindings(t *testing.T) {
	digest := strings.Repeat("ab", 32)
	callback := func(fields map[string]string) string { return string(jsonBytes(t, fields)) }
	bound := map[string]string{"task_arn": task, "run_id": runID, "stage": "review", "committed_result_sha256": digest}
	with := func(key, value string) map[string]string {
		out := maps.Clone(bound)
		out[key] = value
		return out
	}
	foreign := taskPrefix + "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	events := []map[string]any{
		timedEvent(1, 0, "ExecutionStarted", endStart),
		failing(2, 1, "TaskFailed", "lambda", "Lambda.ServiceException"),
		failing(3, 2, "TaskFailed", "ecs", "States.TaskFailed"),
		failing(4, 3, "TaskTimedOut", "ecs", "States.Timeout"),
		failing(5, 4, "LambdaFunctionFailed", "", "Custom.Error"),
		failing(6, 5, "TaskFailed", "lambda", "AKIA"+strings.Repeat("ABCDEFGH", 2)),
		failing(7, 6, "TaskFailed", "lambda", "E"+strings.Repeat("x", 96)),
		completed(8, 7, callback(bound), false),
		completed(9, 8, callback(with("run_id", "ponmlkjihgfedcba")), false),
		completed(10, 9, callback(with("task_arn", strings.Replace(foreign, account, "210987654321", 1))), false),
		completed(11, 10, callback(with("committed_result_sha256", "not-a-digest")), false),
		completed(12, 11, `{"task_arn":"`+task+`","extra":"PRIVATE"}`, false),
		completed(13, 12, `{"TaskArn":"`+foreign+`","LastStatus":"STOPPED","Overrides":"PRIVATE"}`, false),
		completed(14, 13, `{"Overrides":"PRIVATE`, true),
		failing(15, 14, "EvaluationFailed", "", "States.QueryEvaluationError"),
		completed(16, 15, `"done"`, false),
		completed(17, 16, `["task_arn"]`, false),
		completed(18, 17, `3`, false),
		completed(19, 18, `null`, false),
		completed(20, 19, `"PRIVATE`, false),
		closing(21, 20, "ExecutionFailed", wireEndStop, "States.TaskFailed"),
	}
	h, f, logs := startHandler(t)
	describes(t, f, description(t, review, executionARN, "FAILED", testInput()))
	f.history = func(int) *http.Response { return page(t, 0, events...) }
	invoke(t, h, endEventAt(t, review, executionARN, "FAILED", wireEndStop), time.Now().Add(time.Minute), false)
	assertLog(t, logs, "")
	key := ExecutionEndKey(runID, 0, 0)
	body := f.objects[key]
	record, err := DecodeExecutionEnd(body, runID, 0, 0)
	if err != nil {
		t.Fatalf("record not stored: %s (%v)", body, err)
	}
	if bytes.Contains(body, []byte("PRIVATE")) || bytes.Contains(body, []byte("AKIA")) || bytes.Contains(body, []byte("Exxx")) ||
		bytes.Contains(body, []byte("ponmlkjihgfedcba")) || bytes.Contains(body, []byte("210987654321")) {
		t.Fatalf("a cause, screened name or unverified binding was stored: %s", body)
	}
	history := *record.History
	type want struct {
		error, task, result string
		unavailable         map[string]string
	}
	unbound := func(reason string) map[string]string {
		return map[string]string{"task_arn": reason, "committed_result_sha256": reason}
	}
	for id, w := range map[int]want{
		2:  {error: "Lambda.ServiceException"},
		3:  {error: "States.TaskFailed"},
		4:  {error: "States.Timeout"},
		5:  {error: "Custom.Error"},
		6:  {unavailable: map[string]string{"error": "withheld"}},
		7:  {unavailable: map[string]string{"error": "withheld"}},
		8:  {task: task, result: digest},
		9:  {unavailable: unbound("invalid")},
		10: {unavailable: unbound("invalid")},
		11: {unavailable: unbound("invalid")},
		12: {unavailable: unbound("invalid")},
		13: {},
		14: {unavailable: unbound("execution_data_truncated")},
		15: {error: "States.QueryEvaluationError"},
		16: {},
		17: {},
		18: {},
		19: {},
		20: {unavailable: unbound("invalid")},
		21: {error: "States.TaskFailed"},
	} {
		e := history[id-1]
		if e.Error != w.error || e.TaskARN != w.task || e.ResultSHA256 != w.result || !maps.Equal(e.Unavailable, w.unavailable) {
			t.Errorf("event %d stored as %+v, want %+v", id, e, w)
		}
	}

	// The strict reader and the conflict read-back accept only facts an event
	// of that type can have, in their screened form.
	for name, edit := range map[string][2]string{
		"error on a non-failure event": {`"type":"ExecutionStarted",`, `"type":"ExecutionStarted","error":"States.TaskFailed",`},
		"credential-shaped error":      {`"error":"Custom.Error"`, `"error":"AKIAABCDEFGHABCDEFGH"`},
		"missing error":                {`,"error":"Custom.Error"`, ``},
		"half a binding":               {`,"committed_result_sha256":"` + digest + `"`, ``},
		"binding in another account":   {`"task_arn":"` + task + `"`, `"task_arn":"` + strings.Replace(task, account, "210987654321", 1) + `"`},
		"binding on another event":     {`"type":"ExecutionStarted",`, `"type":"ExecutionStarted","task_arn":"` + task + `","committed_result_sha256":"` + digest + `",`},
		"unknown binding reason":       {`"execution_data_truncated","task_arn":"execution_data_truncated"`, `"withheld","task_arn":"withheld"`},
	} {
		bad := bytes.Replace(body, []byte(edit[0]), []byte(edit[1]), 1)
		if bytes.Equal(bad, body) {
			t.Fatalf("%s: test did not mutate the stored body", name)
		}
		if _, err := DecodeExecutionEnd(bad, runID, 0, 0); err == nil {
			t.Errorf("%s: invalid stored record accepted", name)
		}
	}
}

// An abort's error name stays on its own history row, so a later attempt's
// record keeps why the earlier attempt was aborted. An abort without one
// names it as not reported.
func TestRecorderKeepsAbortErrorNames(t *testing.T) {
	h, f, logs := startHandler(t)
	desc := description(t, review, executionARN, "ABORTED", testInput())
	desc["redriveCount"] = 1
	describes(t, f, desc)
	aborted := closing(2, 1, "ExecutionAborted", endStart.Add(time.Second), "States.TaskFailed")
	last := closing(4, 3, "ExecutionAborted", wireEndStop, "")
	delete(last["executionAbortedEventDetails"].(map[string]string), "error")
	f.history = func(int) *http.Response {
		return page(t, 0, timedEvent(1, 0, "ExecutionStarted", endStart), aborted,
			timedEvent(3, 2, "ExecutionRedriven", endStart.Add(2*time.Second)), last)
	}
	invoke(t, h, endEventAt(t, review, executionARN, "ABORTED", wireEndStop), time.Now().Add(time.Minute), false)
	assertLog(t, logs, "")
	body := f.objects[ExecutionEndKey(runID, 0, 1)]
	record, err := DecodeExecutionEnd(body, runID, 0, 1)
	if err != nil || bytes.Contains(body, []byte("PRIVATE")) {
		t.Fatalf("record not stored or kept a cause: %s (%v)", body, err)
	}
	history := *record.History
	if history[1].Error != "States.TaskFailed" || history[1].Unavailable != nil ||
		history[3].Error != "" || !maps.Equal(history[3].Unavailable, map[string]string{"error": "not_reported"}) {
		t.Fatalf("abort error names not kept: %+v, %+v", history[1], history[3])
	}
}

// A reviewer ID or state name that fails its screen is left out of its event
// and named withheld; the rest of the record is kept. Diagnostics and the
// strict reader accept the withheld form.
func TestRecorderWithholdsOneScreenedValueNotTheRecord(t *testing.T) {
	h, f, logs := startHandler(t)
	input := testInput()
	reviewer := "sk-" + strings.Repeat("abcd", 5)
	input.Providers = []cloudstage.ProviderWork{{Provider: "grok", ReviewerID: reviewer, ProviderAttemptID: "aaaaaaaaaaaaaaaa"}}
	describes(t, f, description(t, review, executionARN, "SUCCEEDED", input))
	iteration := timedEvent(2, 1, "MapIterationStarted", endStart.Add(time.Second))
	iteration["mapIterationStartedEventDetails"] = map[string]any{"name": "Providers", "index": 0}
	submitted := timedEvent(5, 4, "TaskSubmitted", endStart.Add(4*time.Second))
	submitted["taskSubmittedEventDetails"] = map[string]any{"resourceType": "ecs", "resource": "runTask.sync",
		"output": string(jsonBytes(t, map[string]string{"TaskArn": task}))}
	f.history = func(int) *http.Response {
		return page(t, 0, timedEvent(1, 0, "ExecutionStarted", endStart), iteration,
			named(timedEvent(3, 2, "TaskStateEntered", endStart.Add(2*time.Second)), "CodexReview"),
			named(timedEvent(4, 1, "TaskStateEntered", endStart.Add(3*time.Second)), "Launch/1"),
			submitted, timedEvent(6, 5, "ExecutionSucceeded", wireEndStop))
	}
	invoke(t, h, endEvent(t, review, executionARN, "SUCCEEDED"), time.Now().Add(time.Minute), false)
	assertLog(t, logs, "")
	body := f.objects[ExecutionEndKey(runID, 0, 0)]
	record, err := DecodeExecutionEnd(body, runID, 0, 0)
	if err != nil || bytes.Contains(body, []byte(reviewer)) || bytes.Contains(body, []byte("Launch/1")) {
		t.Fatalf("record not stored or kept a screened value: %s (%v)", body, err)
	}
	history, tasks := *record.History, *record.Tasks
	withheld := func(name string) map[string]string { return map[string]string{name: "withheld"} }
	if history[2].Reviewer != "" || history[2].State != "CodexReview" || !maps.Equal(history[2].Unavailable, withheld("reviewer")) ||
		history[3].State != "" || !maps.Equal(history[3].Unavailable, withheld("state")) ||
		len(tasks) != 1 || aws.ToString(tasks[0].TaskARN) != task || tasks[0].State != nil ||
		!maps.Equal(tasks[0].Unavailable, map[string]string{"state": "withheld", "launch_ordinal": "not_reported"}) {
		t.Fatalf("screened values not withheld individually: %+v %+v %+v", history[2], history[3], tasks)
	}
	for name, edit := range map[string][2]string{
		"withheld value kept":       {`"state":"CodexReview","unavailable":{"reviewer":"withheld"}`, `"state":"CodexReview","unavailable":{"reviewer":"withheld","state":"withheld"}`},
		"other reason for reviewer": {`"reviewer":"withheld"`, `"reviewer":"not_reported"`},
	} {
		bad := bytes.Replace(body, []byte(edit[0]), []byte(edit[1]), 1)
		if bytes.Equal(bad, body) {
			t.Fatalf("%s: test did not mutate the stored body", name)
		}
		if _, err := DecodeExecutionEnd(bad, runID, 0, 0); err == nil {
			t.Errorf("%s: invalid stored record accepted", name)
		}
	}
}
