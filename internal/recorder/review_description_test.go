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

const storedDescriptionKey = "runs/" + runID + "/prepare/description.json"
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
		{name: "earlier release's capacity fallback", state: "ReviewMachinePrepareCapacityFallback"},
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
			record, err := DecodeExecutionEnd(firstEnd, runID, tc.generation, 0)
			if err != nil {
				t.Fatalf("description cost or damaged the end record: %v", err)
			}
			if tc.saved {
				got, err := reviewrecord.DecodeDescription(record.Description)
				if err != nil || got.Title == nil || *got.Title != "Fork pull request" ||
					got.AuthorID == nil || *got.AuthorID != 1<<53 || len(f.objects) != 1 {
					t.Fatalf("wrong description stored: %s (%v)", record.Description, err)
				}
			} else if len(record.Description) != 0 {
				t.Fatalf("unexpected description: %s", record.Description)
			}
			want := []string{"gate", "describe", "history", "history", "register", "put"}
			want = append(want, "finish-read", "finish")
			if !slices.Equal(f.operations, want) {
				t.Fatalf("AWS requests %v, want %v", f.operations, want)
			}
			keys := []string{endKey}
			if !slices.Equal(f.objectPuts, keys) {
				t.Fatalf("PUT order %v, want %v", f.objectPuts, keys)
			}
			assertLog(t, logs, tc.log)
			if tc.log != "" {
				t.Logf("malformed description Error uses %d bytes", logs.Len())
			}

			// Store the same history with every Lambda's result stripped of
			// the optional member. The retained history remains the same.
			f.objects = map[string][]byte{}
			f.pages, f.writes = 0, 0
			logs.Reset()
			output, decoy = bare, bare
			invoke(t, h, event, time.Now().Add(time.Minute), false)
			record.Description = nil
			if !bytes.Equal(jsonBytes(t, record), f.objects[endKey]) || f.writes != 1 {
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
	redriveKey := ExecutionEndKey(runID, 0, 1)
	redrive, err := DecodeExecutionEnd(f.objects[redriveKey], runID, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := reviewrecord.DecodeDescription(redrive.Description)
	if err != nil || recovered.Title == nil || *recovered.Title != "First observation" {
		t.Fatalf("redrive did not recover the missing original observation: %v", err)
	}

	f.pages = 0
	invoke(t, h, oldEvent, time.Now().Add(time.Minute), false)
	if f.pages != 1 {
		t.Fatal("older delivery read beyond its own terminal event")
	}
	winning := bytes.Clone(f.objects[firstEndKey])
	first, err := DecodeExecutionEnd(winning, runID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	winner, err := reviewrecord.DecodeDescription(first.Description)
	if err != nil || winner.Title == nil || *winner.Title != "First observation" {
		t.Fatalf("first Prepare result=%s (%v)", first.Description, err)
	}
	initial = later
	for _, event := range []string{newEvent, oldEvent} {
		f.pages = 0
		invoke(t, h, event, time.Now().Add(time.Minute), false)
	}
	if f.writes != 2 || len(f.objects) != 2 || !bytes.Equal(f.objects[firstEndKey], winning) {
		t.Fatalf("redelivery changed the committed winner: %v", f.objectPuts)
	}
	if !slices.Equal(f.objectPuts, []string{redriveKey, firstEndKey, redriveKey, firstEndKey}) {
		t.Fatalf("unexpected PUT keys: %v", f.objectPuts)
	}
	assertLog(t, logs, "")
}

func TestRecorderDescriptionChecksEarlierCutForObservation(t *testing.T) {
	h, f, logs := startHandler(t)
	secondStop := wireEndStop.Add(time.Second)
	describes(t, f, description(t, review, executionARN, "SUCCEEDED", testInput()))
	initial := lambdaPrepareOutput(t, reviewDescriptionBody(t, "First observation"), runID, "prepare", "recorded")
	f.history = func(int) *http.Response {
		return page(t, 0, timedEvent(1, 0, "ExecutionStarted", endStart),
			named(timedEvent(2, 1, "TaskStateEntered", endStart), "ReviewMachinePrepare"),
			lambdaSuccess(3, 2, initial, false), closing(4, 3, "ExecutionFailed", wireEndStop, "States.TaskFailed"),
			timedEvent(5, 4, "ExecutionRedriven", wireEndStop), timedEvent(6, 5, "ExecutionSucceeded", secondStop))
	}
	failed := endEvent(t, review, executionARN, "FAILED")
	later := endEventAt(t, review, executionARN, "SUCCEEDED", secondStop)
	invoke(t, h, failed, time.Now().Add(time.Minute), false)
	stored, err := DecodeExecutionEnd(f.objects[firstEndKey], runID, 0, 0)
	if err != nil || len(stored.Description) == 0 {
		t.Fatalf("original description missing: %v", err)
	}
	before := bytes.Clone(f.objects[firstEndKey])
	f.pages, f.objectPuts = 0, nil
	invoke(t, h, later, time.Now().Add(time.Minute), false)
	key := ExecutionEndKey(runID, 0, 1)
	end, err := DecodeExecutionEnd(f.objects[key], runID, 0, 1)
	if err != nil || !slices.Equal(f.objectPuts, []string{key}) || !bytes.Equal(f.objects[firstEndKey], before) {
		t.Fatalf("unexpected redrive records or keys: %v %v", err, f.objectPuts)
	}
	if len(end.Description) != 0 {
		t.Fatal("redrive repeated an already saved observation")
	}
	assertLog(t, logs, "")
}

// Preparation tasks store their observation. Each original attempt's record
// takes it unless an earlier one already has it; a Resume never does.
func TestRecorderStoredDescription(t *testing.T) {
	stored := reviewDescriptionBody(t, "Stored observation")
	later := wireEndStop.Add(time.Second)
	for _, tc := range []struct {
		name       string
		body       []byte
		generation int64
		saved      bool
		log        string
	}{
		{name: "saved once", body: stored, saved: true},
		{name: "not prepared"},
		{name: "Resume", body: stored, generation: 2},
		{name: "malformed", body: []byte(`{"title":"PRIVATE invalid"}`), log: "validate_review_description"},
		{name: "oversized", body: reviewDescriptionBody(t, strings.Repeat("<", 6000)), log: "validate_review_description"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f, logs := startHandler(t)
			req, arn := testInput(), executionARN
			if tc.generation != 0 {
				req.Recovery = &cloudstage.RecoveryReference{Generation: tc.generation}
				arn = execution(review, "resume-"+runID+"-2")
			}
			describes(t, f, description(t, review, arn, "SUCCEEDED", req))
			if tc.body != nil {
				f.objects[storedDescriptionKey] = tc.body
			}
			f.history = func(int) *http.Response {
				return page(t, 0, timedEvent(1, 0, "ExecutionStarted", endStart), closing(2, 1, "ExecutionFailed", wireEndStop, "States.TaskFailed"),
					timedEvent(3, 2, "ExecutionRedriven", wireEndStop), timedEvent(4, 3, "ExecutionSucceeded", later))
			}
			for redrive, event := range []string{endEvent(t, review, arn, "FAILED"), endEventAt(t, review, arn, "SUCCEEDED", later)} {
				f.pages = 0
				invoke(t, h, event, time.Now().Add(time.Minute), false)
				record, err := DecodeExecutionEnd(f.objects[ExecutionEndKey(runID, tc.generation, int32(redrive))], runID, tc.generation, int32(redrive))
				if err != nil {
					t.Fatal(err)
				}
				if want := tc.saved && redrive == 0; want != (len(record.Description) != 0) || want && !bytes.Contains(record.Description, []byte("Stored observation")) {
					t.Fatalf("redrive %d description %s", redrive, record.Description)
				}
				assertLog(t, logs, tc.log)
				logs.Reset()
			}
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
			key := ExecutionEndKey(runID, 0, 1)
			record, err := DecodeExecutionEnd(f.objects[key], runID, 0, 1)
			if err != nil || !slices.Equal(f.objectPuts, []string{key}) {
				t.Fatalf("end record and keys: %v, %v", err, f.objectPuts)
			}
			if tc.saved {
				got, err := reviewrecord.DecodeDescription(record.Description)
				if err != nil || got.Title == nil || *got.Title != "Redriven" {
					t.Fatalf("later valid description not saved: %s (%v)", record.Description, err)
				}
			} else if record.Description != nil {
				t.Fatalf("malformed members produced a description: %s", record.Description)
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

func TestRecorderRetainsJoinCallbackFactsInEndHistory(t *testing.T) {
	req := testInput()
	req.Providers = append(req.Providers, cloudstage.ProviderWork{
		ReviewerID: "claude-low", Provider: "claude", ProviderAttemptID: "bbbbbbbbbbbbbbbb",
	})
	const recorded = `{"reviewer_id":"grok","provider":"grok","provider_attempt_id":"aaaaaaaaaaaaaaaa","reconciliation":"recorded","extraction":"recorded"}`
	const normalizeFailed = `{"reviewer_id":"claude-low","provider":"claude","provider_attempt_id":"bbbbbbbbbbbbbbbb","reconciliation":"recorded","extraction":"failed","extraction_report_error":"Lambda.ServiceException"}`
	const unreconciled = `{"reviewer_id":"claude-low","provider":"claude","provider_attempt_id":"bbbbbbbbbbbbbbbb","reconciliation":"unreconciled","extraction":"skipped_native_failure","unreconciled_error":"States.Timeout"}`
	grok := reviewrecord.JoinInstance{ReviewerID: "grok", Provider: "grok", AttemptID: "aaaaaaaaaaaaaaaa",
		Reconciliation: "recorded", Normalization: "recorded"}
	failed := reviewrecord.JoinInstance{ReviewerID: "claude-low", Provider: "claude", AttemptID: "bbbbbbbbbbbbbbbb",
		Reconciliation: "recorded", Normalization: "failed", ReportError: "Lambda.ServiceException"}
	timeout := reviewrecord.JoinInstance{ReviewerID: "claude-low", Provider: "claude", AttemptID: "bbbbbbbbbbbbbbbb",
		Reconciliation: "unreconciled", Normalization: "skipped_native_failure", UnreconciledError: "States.Timeout"}
	missing := reviewrecord.JoinInstance{ReviewerID: "claude-low", Provider: "claude", AttemptID: "bbbbbbbbbbbbbbbb",
		Reconciliation: "missing", Normalization: "missing"}
	mismatch := reviewrecord.JoinInstance{ReviewerID: "claude-low", Provider: "claude", AttemptID: "bbbbbbbbbbbbbbbb",
		Reconciliation: "invalid", Normalization: "invalid", InvalidReason: "identity_mismatch"}
	for _, tc := range []struct {
		name, state, results, unavailable string
		received                          int
		instances                         []reviewrecord.JoinInstance
	}{
		{name: "roster order and Normalize reporting failure", state: "ReportJoined",
			results: "[" + recorded + "," + normalizeFailed + "]", received: 2, instances: []reviewrecord.JoinInstance{grok, failed}},
		{name: "unreconciled branch stops gate", state: "ReportUnreconciled",
			results: "[" + recorded + "," + unreconciled + "]", received: 2, instances: []reviewrecord.JoinInstance{grok, timeout}},
		{name: "extra result counts without retaining a third instance", state: "ReportUnreconciled",
			results:  "[" + recorded + "," + normalizeFailed + `,{"reviewer_id":"PRIVATE_PAYLOAD","reconciliation":"recorded"}]`,
			received: 3, instances: []reviewrecord.JoinInstance{grok, failed}},
		{name: "missing result retains its roster identity", state: "ReportUnreconciled",
			results: "[" + recorded + "]", received: 1, instances: []reviewrecord.JoinInstance{grok, missing}},
		{name: "result naming another reviewer is invalid", state: "ReportJoined",
			results:  "[" + recorded + "," + strings.Replace(normalizeFailed, "claude-low", "PRIVATE_PAYLOAD", 1) + "]",
			received: 2, instances: []reviewrecord.JoinInstance{grok, mismatch}},
		{name: "object results", state: "ReportUnreconciled", results: recorded, unavailable: "invalid"},
		{name: "null results", state: "ReportUnreconciled", results: "null", unavailable: "invalid"},
		{name: "truncated state data", state: "ReportJoined", results: "[" + recorded + "," + normalizeFailed + "]", unavailable: "execution_data_truncated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, f, logs := startHandler(t)
			status := "SUCCEEDED"
			terminal := timedEvent(4, 3, "ExecutionSucceeded", wireEndStop)
			if tc.state == "ReportUnreconciled" {
				status = "FAILED"
				terminal = closing(4, 3, "ExecutionFailed", wireEndStop, "provider_reconciliation_failed")
			}
			describes(t, f, description(t, review, executionARN, status, req))
			f.history = func(int) *http.Response {
				event := named(timedEvent(3, 2, "TaskStateEntered", endStart), "ReviewMachine"+tc.state)
				detail := event["stateEnteredEventDetails"].(map[string]any)
				detail["input"] = `{"provider_results":` + tc.results + `,"private":"PRIVATE_PAYLOAD"}`
				detail["inputDetails"] = map[string]any{"truncated": tc.unavailable == "execution_data_truncated"}
				return page(t, 0, timedEvent(1, 0, "ExecutionStarted", endStart),
					named(timedEvent(2, 1, "ChoiceStateEntered", endStart), "ReviewMachineReconciliationGate"),
					event, terminal)
			}
			invoke(t, h, endEvent(t, review, executionARN, status), time.Now().Add(time.Minute), false)
			if !slices.Equal(f.objectPuts, []string{firstEndKey}) || bytes.Contains(f.objects[firstEndKey], []byte("PRIVATE_PAYLOAD")) {
				t.Fatalf("unexpected object writes or private input retained: %v", f.objectPuts)
			}
			end, err := DecodeExecutionEnd(f.objects[firstEndKey], runID, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			history := *end.History
			n := slices.IndexFunc(history, func(e ExecutionHistoryEvent) bool {
				return e.State == "ReviewMachine"+tc.state && e.Type == "TaskStateEntered"
			})
			if n < 0 {
				t.Fatal("missing gate report state")
			}
			event := history[n]
			if tc.unavailable != "" {
				if event.Join != nil || event.Unavailable["join_results"] != tc.unavailable {
					t.Fatalf("expected %s for join results: %+v", tc.unavailable, event)
				}
			} else if event.Join == nil || event.Join.Received != tc.received ||
				!slices.Equal(event.Join.Instances, tc.instances) {
				t.Fatalf("wrong join: %+v, want %d received and %+v", event.Join, tc.received, tc.instances)
			}
			assertLog(t, logs, "")
		})
	}
}
