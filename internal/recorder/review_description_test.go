package recorder

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewrecord"
)

const descriptionKey = "runs/" + runID + "/review-description.json"
const firstEndKey = "runs/" + runID + "/execution-end/0-0.json"

func reviewDescriptionBody(t *testing.T, title string) []byte {
	t.Helper()
	return jsonBytes(t, map[string]any{
		"schema_version": "review-description.v1", "source": "github_preparation", "observed_at": "2026-11-22T12:03:04Z",
		"run_manifest": map[string]any{"path": "run-manifest.json", "size_bytes": 700, "sha256": strings.Repeat("a", 64)},
		"title":        title, "author_id": int64(1 << 53), "head_repository": "fork/project",
		"unavailable": map[string]string{"author_login": "not_reported", "head_ref": "withheld", "base_ref": "invalid", "base_repository": "not_reported"},
	})
}

func lambdaPrepareOutput(t *testing.T, body []byte, run, stage, status string) string {
	t.Helper()
	payload := map[string]any{"run_id": run, "stage": stage, "status": status, "classification": "success"}
	if body != nil {
		payload["review_description"] = json.RawMessage(body)
	}
	return string(jsonBytes(t, map[string]any{
		"Payload": payload, "StatusCode": 200, "SdkHttpMetadata": map[string]any{"private": "PRIVATE"},
	}))
}

func lambdaSuccess(id, previous int, output any, truncated bool) map[string]any {
	event := timedEvent(id, previous, "TaskSucceeded", endStart)
	event["taskSucceededEventDetails"] = map[string]any{"resourceType": "lambda", "resource": "invoke",
		"output": output, "outputDetails": map[string]any{"truncated": truncated}}
	return event
}

func TestRecorderDescriptionAttributionAndIsolation(t *testing.T) {
	for _, tc := range []struct {
		name, machine, state, run, stage, status string
		member                                   string
		generation                               int64
		truncated, saved                         bool
		log                                      string
	}{
		{name: "preparation after retry", saved: true},
		{name: "canary original", machine: canary, state: "ResumeCanaryMachinePrepare", saved: true},
		{name: "Resume", machine: canary, state: "ResumeCanaryMachinePrepare", generation: 2},
		{name: "other machine's state", state: "ResumeCanaryMachinePrepare"},
		{name: "fixture", machine: fixture, state: "FixtureMachinePrepare", member: "absent"},
		{name: "capacity fallback", state: "ReviewMachinePrepareCapacityFallback"},
		{name: "foreign run", run: "aaaaaaaaaaaaaaaa", member: "invalid"},
		{name: "foreign stage", stage: "admission"},
		{name: "unrecorded", status: "prepare_failed"},
		{name: "bare", member: "absent"},
		{name: "missing output", member: "missing"},
		{name: "invalid output", member: "invalid output"},
		{name: "truncated output", truncated: true},
		{name: "malformed member", member: "invalid", log: "validate_review_description"},
		{name: "explicit null member", member: "null", log: "validate_review_description"},
		{name: "oversized member", member: "large", log: "validate_review_description"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f, logs := startHandler(t)
			machine, state, payloadRun, stage, status := tc.machine, tc.state, tc.run, tc.stage, tc.status
			if machine == "" {
				machine = review
			}
			if state == "" {
				state = "ReviewMachinePrepare"
			}
			if payloadRun == "" {
				payloadRun = runID
			}
			if stage == "" {
				stage = "prepare"
			}
			if status == "" {
				status = "recorded"
			}
			req, name := testInput(), runID
			if tc.generation != 0 {
				req.Recovery = &cloudstage.RecoveryReference{Generation: tc.generation}
				name = "resume-" + runID + "-2"
			}
			arn := execution(machine, name)
			describes(t, f, description(t, machine, arn, "SUCCEEDED", req))
			member := reviewDescriptionBody(t, "Fork pull request")
			bare := lambdaPrepareOutput(t, nil, payloadRun, stage, status)
			var output any = lambdaPrepareOutput(t, member, payloadRun, stage, status)
			switch tc.member {
			case "invalid":
				output = lambdaPrepareOutput(t, []byte(`{"title":"PRIVATE invalid"}`), payloadRun, stage, status)
			case "null":
				output = lambdaPrepareOutput(t, []byte("null"), payloadRun, stage, status)
			case "large":
				output = lambdaPrepareOutput(t, reviewDescriptionBody(t, strings.Repeat("<", 6000)), payloadRun, stage, status)
			case "absent":
				output = bare
			case "missing":
				output = nil
			case "invalid output":
				output = `{"Payload":`
			}
			decoy := lambdaPrepareOutput(t, reviewDescriptionBody(t, "Decoy"), runID, "prepare", "recorded")
			// Both decoys carry a well-formed member and matching outcome. The
			// Prepare retry is the only success descended from its state entry.
			f.history = func(p int) *http.Response {
				if p == 1 {
					return page(t, 2, timedEvent(1, 0, "ExecutionStarted", endStart),
						named(timedEvent(2, 1, "TaskStateEntered", endStart), "ReviewMachineAdmission"),
						lambdaSuccess(3, 2, decoy, false),
						named(timedEvent(4, 3, "TaskStateEntered", endStart), state),
						timedEvent(5, 4, "TaskScheduled", endStart),
						timedEvent(6, 5, "TaskFailed", endStart))
				}
				return page(t, 0, timedEvent(7, 6, "TaskScheduled", endStart),
					timedEvent(8, 7, "TaskStarted", endStart), lambdaSuccess(9, 8, output, tc.truncated),
					named(timedEvent(10, 9, "TaskStateEntered", endStart), "ReviewMachineReconcile2"),
					lambdaSuccess(11, 10, decoy, false),
					timedEvent(12, 11, "ExecutionSucceeded", wireEndStop))
			}
			event := endEvent(t, machine, arn, "SUCCEEDED")
			invoke(t, h, event, time.Now().Add(time.Minute), false)
			endKey := ExecutionEndKey(runID, tc.generation, 0)
			firstEnd := bytes.Clone(f.objects[endKey])
			if _, err := DecodeExecutionEnd(firstEnd, runID, tc.generation, 0); err != nil {
				t.Fatalf("description cost or damaged the end record: %v", err)
			}
			if tc.saved {
				got, err := reviewrecord.DecodeDescription(f.objects[descriptionKey])
				if err != nil || got.Title == nil || *got.Title != "Fork pull request" ||
					got.AuthorID == nil || *got.AuthorID != 1<<53 || len(f.objects) != 2 {
					t.Fatalf("wrong description stored: %s (%v)", f.objects[descriptionKey], err)
				}
			} else if len(f.objects) != 1 {
				t.Fatalf("unexpected description: %s", f.objects[descriptionKey])
			}
			want := []string{"gate", "describe", "history", "history", "register", "put"}
			if tc.saved {
				want = append(want, "put")
			}
			want = append(want, "finish-read", "finish")
			if !slices.Equal(f.operations, want) {
				t.Fatalf("AWS requests %v, want %v", f.operations, want)
			}
			keys := []string{endKey}
			if tc.saved {
				keys = append(keys, descriptionKey)
			}
			if !slices.Equal(f.objectPuts, keys) {
				t.Fatalf("PUT order %v, want %v", f.objectPuts, keys)
			}
			assertLog(t, logs, tc.log)
			if tc.log != "" {
				t.Logf("malformed description Error uses %d bytes", logs.Len())
			}

			// Store the same history with every Lambda's result stripped of
			// the optional member. Every byte of the end record must match.
			f.objects = map[string][]byte{}
			f.pages, f.writes = 0, 0
			logs.Reset()
			output, decoy = bare, bare
			invoke(t, h, event, time.Now().Add(time.Minute), false)
			if !bytes.Equal(firstEnd, f.objects[endKey]) || f.writes != 1 {
				t.Fatal("the description changed execution-end.v1 or a Lambda row")
			}
			assertLog(t, logs, "")
		})
	}
}

func TestRecorderDescriptionRedriveAndDuplicate(t *testing.T) {
	h, f, logs := startHandler(t)
	secondStop := wireEndStop.Add(time.Second)
	describes(t, f, description(t, review, executionARN, "SUCCEEDED", testInput()))
	initial := lambdaPrepareOutput(t, reviewDescriptionBody(t, "First observation"), runID, "prepare", "recorded")
	later := lambdaPrepareOutput(t, reviewDescriptionBody(t, "Later observation"), runID, "prepare", "recorded")
	f.history = func(p int) *http.Response {
		if p == 1 {
			return page(t, 2, timedEvent(1, 0, "ExecutionStarted", endStart),
				named(timedEvent(2, 1, "TaskStateEntered", endStart), "ReviewMachinePrepare"),
				lambdaSuccess(3, 2, initial, false),
				closing(4, 3, "ExecutionFailed", wireEndStop, "States.TaskFailed"))
		}
		return page(t, 0, timedEvent(5, 4, "ExecutionRedriven", wireEndStop),
			named(timedEvent(6, 5, "TaskStateEntered", wireEndStop), "ReviewMachinePrepare"),
			lambdaSuccess(7, 6, later, false), timedEvent(8, 7, "ExecutionSucceeded", secondStop))
	}
	newEvent := endEventAt(t, review, executionARN, "SUCCEEDED", secondStop)
	oldEvent := endEvent(t, review, executionARN, "FAILED")
	invoke(t, h, newEvent, time.Now().Add(time.Minute), false)
	winning := bytes.Clone(f.objects[descriptionKey])
	winner, err := reviewrecord.DecodeDescription(winning)
	if err != nil || winner.Title == nil || *winner.Title != "First observation" {
		t.Fatalf("redrive lost its cumulative Prepare result: %s (%v)", winning, err)
	}
	for _, event := range []string{oldEvent, newEvent, oldEvent} {
		f.pages = 0
		invoke(t, h, event, time.Now().Add(time.Minute), false)
		if event == oldEvent && f.pages != 1 {
			t.Fatal("older delivery read beyond its own terminal event")
		}
		if !bytes.Equal(f.objects[descriptionKey], winning) {
			t.Fatal("redrive or duplicate overwrote the first description")
		}
	}
	if f.writes != 3 || f.objects[firstEndKey] == nil || f.objects[ExecutionEndKey(runID, 0, 1)] == nil {
		t.Fatalf("expected two end records and one description, got %d writes", f.writes)
	}
	assertLog(t, logs, "")

	// Exercise a differing, valid body on redelivery. The same run key can
	// already hold a prior observation, and its winner must stand as-is.
	initial = later
	f.pages = 0
	invoke(t, h, newEvent, time.Now().Add(time.Minute), false)
	if f.writes != 3 || !bytes.Equal(f.objects[descriptionKey], winning) {
		t.Fatal("a different valid observation displaced the winner")
	}
	assertLog(t, logs, "")
}

func TestRecorderDescriptionStallAndRedelivery(t *testing.T) {
	h, f, logs := startHandler(t)
	describes(t, f, description(t, review, executionARN, "SUCCEEDED", testInput()))
	output := lambdaPrepareOutput(t, reviewDescriptionBody(t, "Observed"), runID, "prepare", "recorded")
	f.history = func(int) *http.Response {
		return page(t, 0, timedEvent(1, 0, "ExecutionStarted", endStart),
			named(timedEvent(2, 1, "TaskStateEntered", endStart), "ReviewMachinePrepare"),
			lambdaSuccess(3, 2, output, false), timedEvent(4, 3, "ExecutionSucceeded", wireEndStop))
	}
	f.stallObject = descriptionKey
	event := endEvent(t, review, executionARN, "SUCCEEDED")
	start := time.Now()
	invoke(t, h, event, start.Add(time.Minute), true)
	if elapsed := time.Since(start); elapsed < 5*time.Second || elapsed > 15*time.Second {
		t.Fatalf("stalled description write took %s, expected the five-second I/O bound", elapsed)
	}
	first := bytes.Clone(f.objects[firstEndKey])
	if len(first) == 0 || f.writes != 1 || f.objects[descriptionKey] != nil {
		t.Fatal("stalled description must leave the end record committed")
	}
	assertDeliveryLog(t, logs, "save_review_description/put_record", true)
	t.Logf("stalled description Warning uses %d bytes", logs.Len())

	logs.Reset()
	f.operations = nil
	f.pages, f.stallObject = 0, ""
	invoke(t, h, event, time.Now().Add(time.Minute), false)
	if f.writes != 2 || !bytes.Equal(f.objects[firstEndKey], first) || f.objects[descriptionKey] == nil {
		t.Fatal("redelivery should commit only the missing description")
	}
	want := []string{"gate", "describe", "history", "register", "put", "read-back", "put", "finish-read", "finish"}
	if !slices.Equal(f.operations, want) {
		t.Fatalf("redelivery requested %v, want %v", f.operations, want)
	}
	assertLog(t, logs, "")
}

// The description write keeps the end record's outcome classes.
func TestRecorderDescriptionWriteOutcomeClasses(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		stored     []byte
		status     int
		retry      bool
		log        string
	}{
		{name: "throttled read-back retries quietly", status: http.StatusServiceUnavailable, retry: true},
		// S3 reports a request timeout as 400 RequestTimeout, which is
		// neither a throttling code nor a throttling status.
		{name: "timed-out read-back retries quietly", status: http.StatusBadRequest, code: "RequestTimeout", retry: true},
		// A gateway timeout with a code that is not a throttling code, so only
		// the status makes it a quiet retry.
		{name: "gateway-timeout read-back retries quietly", status: http.StatusGatewayTimeout, code: "GatewayTimeout", retry: true},
		{name: "denied read-back retries with an Error", status: http.StatusForbidden, code: "AccessDenied", retry: true,
			log: "save_review_description/read_record"},
		{name: "invalid stored body is acknowledged", stored: []byte(`{"schema_version":"review-description.v1"}`),
			log: "save_review_description/compare_record"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f, logs := startHandler(t)
			describes(t, f, description(t, review, executionARN, "SUCCEEDED", testInput()))
			output := lambdaPrepareOutput(t, reviewDescriptionBody(t, "Observed"), runID, "prepare", "recorded")
			f.history = func(int) *http.Response {
				return page(t, 0, timedEvent(1, 0, "ExecutionStarted", endStart),
					named(timedEvent(2, 1, "TaskStateEntered", endStart), "ReviewMachinePrepare"),
					lambdaSuccess(3, 2, output, false), timedEvent(4, 3, "ExecutionSucceeded", wireEndStop))
			}
			event := endEvent(t, review, executionARN, "SUCCEEDED")
			// Only the description exists, so its conditional create is the
			// write that loses and reads back.
			f.objects[descriptionKey] = reviewDescriptionBody(t, "Stored")
			if tc.stored != nil {
				f.objects[descriptionKey] = tc.stored
			}
			stored := bytes.Clone(f.objects[descriptionKey])
			f.readBackError, f.readBackCode = tc.status, tc.code
			invoke(t, h, event, time.Now().Add(time.Minute), tc.retry)
			want := []string{"gate", "describe", "history", "register", "put", "put", "read-back", "finish-read", "finish"}
			if !slices.Equal(f.operations, want) || f.objects[firstEndKey] == nil ||
				!bytes.Equal(f.objects[descriptionKey], stored) {
				t.Fatalf("AWS requests %v, want %v; stored %s", f.operations, want, f.objects[descriptionKey])
			}
			assertLog(t, logs, tc.log)
		})
	}
}

// A malformed member in an earlier attempt must not hide a later valid one.
func TestRecorderDescriptionScansPastMalformedMembers(t *testing.T) {
	malformed := lambdaPrepareOutput(t, []byte(`{"title":"PRIVATE invalid"}`), runID, "prepare", "recorded")
	valid := lambdaPrepareOutput(t, reviewDescriptionBody(t, "Redriven"), runID, "prepare", "recorded")
	for _, tc := range []struct {
		name   string
		later  string
		saved  bool
		logged string
	}{
		{name: "valid redrive success is saved", later: valid, saved: true},
		{name: "only malformed members log once", later: malformed, logged: "validate_review_description"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f, logs := startHandler(t)
			secondStop := wireEndStop.Add(time.Second)
			describes(t, f, description(t, review, executionARN, "SUCCEEDED", testInput()))
			f.history = func(int) *http.Response {
				return page(t, 0, timedEvent(1, 0, "ExecutionStarted", endStart),
					named(timedEvent(2, 1, "TaskStateEntered", endStart), "ReviewMachinePrepare"),
					lambdaSuccess(3, 2, malformed, false),
					closing(4, 3, "ExecutionFailed", wireEndStop, "States.TaskFailed"),
					timedEvent(5, 4, "ExecutionRedriven", wireEndStop),
					named(timedEvent(6, 5, "TaskStateEntered", wireEndStop), "ReviewMachinePrepare"),
					lambdaSuccess(7, 6, tc.later, false), timedEvent(8, 7, "ExecutionSucceeded", secondStop))
			}
			invoke(t, h, endEventAt(t, review, executionARN, "SUCCEEDED", secondStop), time.Now().Add(time.Minute), false)
			if f.objects[ExecutionEndKey(runID, 0, 1)] == nil {
				t.Fatal("the malformed member cost the end record")
			}
			if tc.saved {
				got, err := reviewrecord.DecodeDescription(f.objects[descriptionKey])
				if err != nil || got.Title == nil || *got.Title != "Redriven" {
					t.Fatalf("later valid description not saved: %s (%v)", f.objects[descriptionKey], err)
				}
			} else if f.objects[descriptionKey] != nil {
				t.Fatalf("malformed members produced a description: %s", f.objects[descriptionKey])
			}
			assertLog(t, logs, tc.logged)
			if tc.logged != "" {
				var entry map[string]any
				if err := json.Unmarshal(logctxtest.Without(t, logs.Bytes(), "work_phase"), &entry); err != nil ||
					entry["run_id"] != runID || entry["event_id"] == nil || entry["event_id"] == "" {
					t.Fatalf("Error does not name the run and event: %s", logs.String())
				}
			}
		})
	}
}
