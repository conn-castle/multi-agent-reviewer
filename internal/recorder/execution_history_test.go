package recorder

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
)

var endStart = time.Date(2026, time.November, 20, 20, 20, 0, 0, time.UTC)
var endStop = endStart.Add(time.Minute)

func endHistory(status types.ExecutionStatus) []types.HistoryEvent {
	events := []types.HistoryEvent{{Id: 1, Type: types.HistoryEventTypeExecutionStarted, Timestamp: &endStart}}
	prior := int64(1)
	for _, state := range []string{"ReviewMachineReportJoined", "ReviewMachineReportExtraction", "ReviewMachineGrokReconcile2", "ReviewMachineNormalizeRetryProbe2", "ReviewMachineReportComplete", "ReviewMachineReportRecovery"} {
		id := int64(len(events) + 1)
		entry := entered(id, strings.TrimPrefix(state, "ReviewMachine"))
		entry.PreviousEventId, entry.Timestamp = prior, aws.Time(endStart.Add(time.Duration(id)*time.Second))
		exit := ended(id+1, id, types.HistoryEventTypeTaskStateExited)
		exit.Timestamp = aws.Time(entry.Timestamp.Add(time.Second))
		exit.StateExitedEventDetails = &types.StateExitedEventDetails{Name: aws.String(state), Output: aws.String("PRIVATE_STATE_OUTPUT")}
		events = append(events, entry, exit)
		prior = exit.Id
	}
	for i, state := range []string{"ReviewMachinePrepareRetry2", "ReviewMachineGrokReview2", "ReviewMachineExtractRetry3", "ReviewMachineNormalize", "ReviewMachineFinalizeRetry2"} {
		id := int64(len(events) + 1)
		entry := entered(id, strings.TrimPrefix(state, "ReviewMachine"))
		entry.PreviousEventId, entry.Timestamp = prior, aws.Time(endStart.Add(time.Duration(id)*time.Second))
		submit := ended(id+1, id, types.HistoryEventTypeTaskSubmitted)
		submit.Timestamp = entry.Timestamp
		output := fmt.Sprintf(`{"Tasks":[{"TaskArn":"arn:aws:ecs:us-east-1:123456789012:task/review/%032x","Overrides":{"private":"PRIVATE_ECS_PAYLOAD"}}]}`, i+1)
		submit.TaskSubmittedEventDetails = &types.TaskSubmittedEventDetails{ResourceType: aws.String("ecs"), Resource: aws.String("runTask.sync"), Output: &output}
		events = append(events, entry, submit)
		prior = submit.Id
	}
	terminalType := map[types.ExecutionStatus]types.HistoryEventType{
		types.ExecutionStatusSucceeded: types.HistoryEventTypeExecutionSucceeded, types.ExecutionStatusFailed: types.HistoryEventTypeExecutionFailed,
		types.ExecutionStatusTimedOut: types.HistoryEventTypeExecutionTimedOut, types.ExecutionStatusAborted: types.HistoryEventTypeExecutionAborted,
	}[status]
	terminal := ended(prior+1, prior, terminalType)
	terminal.Timestamp = &endStop
	return append(events, terminal)
}

func endDescription(t *testing.T, status types.ExecutionStatus, arn string, input cloudstage.PrepareRequest) *sfn.DescribeExecutionOutput {
	t.Helper()
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	return &sfn.DescribeExecutionOutput{ExecutionArn: aws.String(arn), Input: aws.String(string(raw)),
		StateMachineArn: aws.String("arn:aws:states:us-east-1:123456789012:stateMachine:ReviewMachine49B6703C-j2EExb6HMc0p"),
		Name:            aws.String(arn[strings.LastIndexByte(arn, ':')+1:]), StartDate: &endStart, StopDate: &endStop,
		Status: status, RedriveCount: aws.Int32(0)}
}

// endPages splits events into pages of size, chained by next tokens as
// GetExecutionHistory returns them.
func endPages(events []types.HistoryEvent, size int) []*sfn.GetExecutionHistoryOutput {
	var pages []*sfn.GetExecutionHistoryOutput
	for start := 0; start < len(events) || start == 0; start += size {
		end := min(start+size, len(events))
		page := &sfn.GetExecutionHistoryOutput{Events: events[start:end]}
		if end < len(events) {
			page.NextToken = aws.String(fmt.Sprint("page", len(pages)+1))
		}
		pages = append(pages, page)
		if end == len(events) {
			break
		}
	}
	return pages
}

func deriveEnd(ex *sfn.DescribeExecutionOutput, pages []*sfn.GetExecutionHistoryOutput) (ExecutionEnd, error) {
	history := NewExecutionHistory("", ex.Status, aws.ToTime(ex.StopDate).UnixMilli())
	for _, page := range pages {
		if err := history.Add(page); err != nil {
			return ExecutionEnd{}, err
		}
	}
	return DeriveExecutionEnd(ex, history)
}

// terminalFacts sets the error, cause or output that Step Functions records
// on the last event, a terminal execution event.
func terminalFacts(events []types.HistoryEvent, code, cause, output string) []types.HistoryEvent {
	last := &events[len(events)-1]
	switch last.Type {
	case types.HistoryEventTypeExecutionSucceeded:
		last.ExecutionSucceededEventDetails = &types.ExecutionSucceededEventDetails{Output: aws.String(output)}
	case types.HistoryEventTypeExecutionFailed:
		last.ExecutionFailedEventDetails = &types.ExecutionFailedEventDetails{Error: aws.String(code), Cause: aws.String(cause)}
	case types.HistoryEventTypeExecutionAborted:
		last.ExecutionAbortedEventDetails = &types.ExecutionAbortedEventDetails{Error: aws.String(code), Cause: aws.String(cause)}
	case types.HistoryEventTypeExecutionTimedOut:
		last.ExecutionTimedOutEventDetails = &types.ExecutionTimedOutEventDetails{Error: aws.String(code), Cause: aws.String(cause)}
	}
	return events
}

// storedEnd round-trips a derived record through the strict reader.
func storedEnd(t *testing.T, record ExecutionEnd) ([]byte, ExecutionEnd) {
	t.Helper()
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeExecutionEnd(raw, record.RunID, *record.Generation, aws.ToInt32(record.RedriveCount))
	if err != nil {
		t.Fatalf("derived record %s fails the strict reader: %v", raw, err)
	}
	return raw, decoded
}

func TestDeriveExecutionEndRecordsAWSFacts(t *testing.T) {
	for _, tc := range []struct {
		status                              types.ExecutionStatus
		errorCode, cause, output, admission string
	}{
		{types.ExecutionStatusSucceeded, "", "", "", ""},
		{types.ExecutionStatusFailed, "provider_reconciliation_failed", "one or more provider outcomes could not be authoritatively reconciled", "", ""},
		{types.ExecutionStatusTimedOut, "States.Timeout", "private timeout payload", "", ""},
		{types.ExecutionStatusAborted, "States.TaskFailed", "private cancellation payload", "", ""},
		{types.ExecutionStatusAborted, "", "", "", "admission_aborted"},
		{types.ExecutionStatusSucceeded, "", "", `"duplicate_head"`, "duplicate_head"},
		{types.ExecutionStatusSucceeded, "", "", `"no_changes"`, "no_changes"},
		{types.ExecutionStatusSucceeded, "", "", `"review_limit_reached"`, "review_limit_reached"},
		{types.ExecutionStatusSucceeded, "", "", `"license_blocked"`, "license_blocked"},
		{types.ExecutionStatusFailed, "resume_canary_target_rejected", "", "", "resume_canary_target_rejected"},
		// StopExecution accepts any error code; only a FAILED execution reports
		// an admission failure.
		{types.ExecutionStatusAborted, "invalid_admission_result", "", "", ""},
		{types.ExecutionStatusTimedOut, "resume_canary_target_rejected", "", "", ""},
	} {
		t.Run(string(tc.status)+tc.admission, func(t *testing.T) {
			d := endDescription(t, tc.status, executionARN, testInput())
			history := endHistory(tc.status)
			if tc.admission == "admission_aborted" {
				// Scheduling a retry makes Admission active again without another entry.
				history = []types.HistoryEvent{history[0], entered(2, "Admission"),
					ended(3, 2, types.HistoryEventTypeTaskSubmitFailed), ended(4, 3, types.HistoryEventTypeTaskScheduled),
					{Id: 5, PreviousEventId: 4, Type: types.HistoryEventTypeExecutionAborted, Timestamp: &endStop}}
			} else if tc.admission != "" {
				history = []types.HistoryEvent{history[0], entered(2, "Admission"),
					{Id: 3, PreviousEventId: 2, Type: history[len(history)-1].Type, Timestamp: &endStop}}
			}
			history = terminalFacts(history, tc.errorCode, tc.cause, tc.output)
			record, err := deriveEnd(d, endPages(history, 3))
			if err != nil {
				t.Fatal(err)
			}
			body, record := storedEnd(t, record)
			if record.ExecutionARN != executionARN || aws.ToString(record.ExecutionName) != runID ||
				aws.ToString(record.MachineARN) != *d.StateMachineArn || record.Status != string(tc.status) ||
				!record.StartedAt.Equal(endStart) || !record.StoppedAt.Equal(endStop) || record.RedriveCount == nil || *record.RedriveCount != 0 ||
				aws.ToString(record.Error) != tc.errorCode || aws.ToString(record.Admission) != tc.admission ||
				record.History == nil || len(*record.History) != len(history) || bytes.Contains(body, []byte("PRIVATE_")) {
				t.Fatalf("incorrect end record: %s", body)
			}
			if tc.cause != "" && tc.status != types.ExecutionStatusFailed && (record.Cause != nil || record.Unavailable["cause"] != "withheld") ||
				tc.cause != "" && tc.status == types.ExecutionStatusFailed && aws.ToString(record.Cause) != tc.cause {
				t.Fatalf("incorrect end cause: %s", body)
			}
			if tc.admission != "" {
				if len(*record.Tasks) != 0 || len(*record.ControlStates) != 0 {
					t.Fatalf("extra work after admission: %s", body)
				}
				return
			}
			tasks := *record.Tasks
			waits := *record.ControlStates
			if len(tasks) != 5 || len(waits) != 6 || waits[5].State != "ReviewMachineReportRecovery" || waits[5].ExitedAt == nil {
				t.Fatalf("missing execution details: %s", body)
			}
			for i, ordinal := range []int{1, 1, 2, 0, 1} {
				if waits[i].EnteredAt == nil || waits[i].ExitedAt == nil || tasks[i].LaunchOrdinal == nil || *tasks[i].LaunchOrdinal != ordinal ||
					aws.ToString(tasks[i].TaskARN) != fmt.Sprintf("arn:aws:ecs:us-east-1:123456789012:task/review/%032x", i+1) ||
					!waits[i].EnteredAt.Equal(endStart.Add(time.Duration(2+i*2)*time.Second)) ||
					waits[i].ExitedAt.Sub(*waits[i].EnteredAt) != time.Second {
					t.Fatalf("incorrect control instance or launch: %#v %#v", waits[i], tasks[i])
				}
			}

		})
	}
}

// No record is derived from a history that has not reached its terminal
// event, disagrees with the description, or is missing a page.
func TestDeriveExecutionEndRefusesIncompleteHistory(t *testing.T) {
	complete := endHistory(types.ExecutionStatusSucceeded)
	pages := endPages(complete, 6)
	if len(pages) < 3 {
		t.Fatalf("fixture needs at least three pages, has %d", len(pages))
	}
	succeeded := endDescription(t, types.ExecutionStatusSucceeded, executionARN, testInput())
	if _, err := deriveEnd(succeeded, pages); err != nil {
		t.Fatalf("complete history refused: %v", err)
	}
	// Reading ends at the terminal event, so a next token after it is not followed.
	whole := &sfn.GetExecutionHistoryOutput{Events: complete, NextToken: aws.String("more")}
	if _, err := deriveEnd(succeeded, []*sfn.GetExecutionHistoryOutput{whole}); err != nil {
		t.Fatalf("history read to its terminal event refused: %v", err)
	}
	failed := endDescription(t, types.ExecutionStatusFailed, executionARN, testInput())
	running := endDescription(t, types.ExecutionStatusRunning, executionARN, testInput())
	repeated := *pages[1]
	for _, tc := range []struct {
		name  string
		ex    *sfn.DescribeExecutionOutput
		pages []*sfn.GetExecutionHistoryOutput
	}{
		{"history ending at ExecutionStarted", succeeded, endPages(complete[:1], 6)},
		{"described FAILED, history ending in ExecutionSucceeded", failed, pages},
		{"page chain truncated before its last page", succeeded, pages[:len(pages)-1]},
		{"missed page", succeeded, append([]*sfn.GetExecutionHistoryOutput{pages[0]}, pages[2:]...)},
		{"repeated page", succeeded, append([]*sfn.GetExecutionHistoryOutput{pages[0], pages[1], &repeated}, pages[2:]...)},
		{"page after the last page", succeeded, append(append([]*sfn.GetExecutionHistoryOutput{}, pages...), &sfn.GetExecutionHistoryOutput{})},
		{"page that does not advance", succeeded, append([]*sfn.GetExecutionHistoryOutput{{NextToken: aws.String("stuck")}}, pages...)},
		{"execution still running", running, endPages(complete[:len(complete)-1], 6)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if record, err := deriveEnd(tc.ex, tc.pages); err == nil {
				t.Fatalf("derived a record from an incomplete history: %+v", record)
			}
		})
	}
}

// Each Resume generation is its own record; the generation comes from the
// validated execution input.
func TestDeriveExecutionEndForEachGeneration(t *testing.T) {
	for _, generation := range []int64{0, 1, 2} {
		input := testInput()
		if generation > 0 {
			input.Recovery = &cloudstage.RecoveryReference{Generation: generation}
		}
		arn := executionARN + fmt.Sprintf("-resume-%d", generation)
		d := endDescription(t, types.ExecutionStatusSucceeded, arn, input)
		record, err := deriveEnd(d, endPages(endHistory(types.ExecutionStatusSucceeded), 100))
		if err != nil {
			t.Fatal(err)
		}
		_, record = storedEnd(t, record)
		if *record.Generation != generation || record.ExecutionARN != arn || *record.RedriveCount != 0 {
			t.Fatalf("generation %d recorded as %+v", generation, record)
		}
	}
}

func TestExecutionEndReaderRejectsInvalidStoredFacts(t *testing.T) {
	d := endDescription(t, types.ExecutionStatusSucceeded, executionARN, testInput())
	record, err := deriveEnd(d, endPages(terminalFacts(endHistory(types.ExecutionStatusSucceeded), "", "", `"duplicate_head"`), 100))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := storedEnd(t, record)
	for _, tc := range []struct {
		name, from, to string
	}{
		{"duplicate", `"generation":0`, `"generation":0,"generation":0`},
		{"missing generation", `"generation":0,`, ""},
		{"null", `"redrive_count":0`, `"redrive_count":null`},
		{"unexplained missing fact", `"redrive_count":0,`, ""},
		{"unknown field", `"redrive_count":0`, `"redrive_count":0,"extra":1`},
		{"contradictory fact", `"unavailable":{"cause":`, `"unavailable":{"redrive_count":"not_reported","cause":`},
		{"wrong generation", `"generation":0`, `"generation":1`},
		{"wrong redrive count", `"redrive_count":0`, `"redrive_count":1`},
		{"wrong name", `"execution_name":"` + runID + `"`, `"execution_name":"another"`},
		{"unfinished execution", `"status":"SUCCEEDED"`, `"status":"RUNNING"`},
		{"invalid launch ordinal", `"launch_ordinal":0`, `"launch_ordinal":3`},
		{"exit without its exit event", `"exited_at":"2026-11-20T20:20:03Z"`, `"exited_at":"2026-11-20T20:20:04Z"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := bytes.Replace(raw, []byte(tc.from), []byte(tc.to), 1)
			if bytes.Equal(bad, raw) {
				t.Fatalf("test did not mutate the stored body: %s", raw)
			}
			if _, err := DecodeExecutionEnd(bad, runID, 0, 0); err == nil {
				t.Fatal("invalid stored record accepted")
			}
		})
	}
}

func TestDerivedEndNamesTruncatedSubmissionAndOpenControlState(t *testing.T) {
	d := endDescription(t, types.ExecutionStatusAborted, executionARN, testInput())
	d.Error = aws.String("States.TaskFailed")
	events := endHistory(types.ExecutionStatusAborted)
	for i := range events {
		if events[i].Type == types.HistoryEventTypeTaskSubmitted {
			events[i].TaskSubmittedEventDetails.OutputDetails = &types.HistoryEventExecutionDataDetails{Truncated: true}
			break
		}
	}
	wait := entered(int64(len(events)), "ExtractRetryWait1")
	wait.Type, wait.PreviousEventId, wait.Timestamp = types.HistoryEventTypeWaitStateEntered, events[len(events)-2].Id, &endStart
	events[len(events)-1] = wait
	terminal := ended(wait.Id+1, wait.Id, types.HistoryEventTypeExecutionAborted)
	terminal.Timestamp = &endStop
	events = append(events, terminal)
	record, err := deriveEnd(d, endPages(events, 100))
	if err != nil {
		t.Fatal(err)
	}
	raw, r := storedEnd(t, record)
	task := (*r.Tasks)[0]
	states := *r.ControlStates
	state := states[len(states)-1]
	if task.TaskARN != nil || task.Unavailable["task_arn"] != "execution_data_truncated" ||
		state.State != "ReviewMachineExtractRetryWait1" || state.EnteredAt == nil || state.ExitedAt != nil ||
		state.Unavailable["exited_at"] != "not_reported" {
		t.Fatalf("incomplete facts escaped without explanation: %s", raw)
	}
}

func entered(id int64, name string) types.HistoryEvent {
	return types.HistoryEvent{Id: id, Type: types.HistoryEventTypeTaskStateEntered, StateEnteredEventDetails: &types.StateEnteredEventDetails{Name: aws.String("ReviewMachine" + name)}}
}
func ended(id, previous int64, kind types.HistoryEventType) types.HistoryEvent {
	return types.HistoryEvent{Id: id, PreviousEventId: previous, Type: kind}
}

// A redriven execution ends once per attempt. Each attempt's record holds the
// complete history through its own terminal event and is read at its own key.
func TestDeriveExecutionEndForRedrivenAttempt(t *testing.T) {
	failed := endHistory(types.ExecutionStatusFailed)
	failedAt := *failed[len(failed)-1].Timestamp
	redriven := ended(int64(len(failed)+1), int64(len(failed)), types.HistoryEventTypeExecutionRedriven)
	redriven.Timestamp = aws.Time(failedAt.Add(time.Minute))
	succeeded := ended(redriven.Id+1, redriven.Id, types.HistoryEventTypeExecutionSucceeded)
	succeeded.Timestamp = aws.Time(failedAt.Add(2 * time.Minute))
	events := append(append([]types.HistoryEvent{}, failed...), redriven, succeeded)
	d := endDescription(t, types.ExecutionStatusSucceeded, executionARN, testInput())
	d.StopDate, d.RedriveCount = succeeded.Timestamp, aws.Int32(1)
	record, err := deriveEnd(d, endPages(events, 6))
	if err != nil {
		t.Fatal(err)
	}
	raw, decoded := storedEnd(t, record)
	if *decoded.RedriveCount != 1 || len(*decoded.History) != len(events) {
		t.Fatalf("redriven attempt recorded as %s", raw)
	}
	if _, err := DecodeExecutionEnd(raw, runID, 0, 0); err == nil {
		t.Fatal("the redriven attempt's record was accepted as the first attempt's")
	}
	if got, want := ExecutionEndKey(runID, 0, 1), "runs/"+runID+"/execution-end/0-1.json"; got != want {
		t.Fatalf("key %s, want %s", got, want)
	}
}
