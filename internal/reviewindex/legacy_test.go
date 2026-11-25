package reviewindex_test

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/recorder"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewindex"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewrecord"
	"github.com/conn-castle/multi-agent-reviewer/internal/taskproof"
)

func TestPreRecorderLayoutProof(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	cases := []struct {
		name, reason string
		open         bool
	}{
		{"verified-old-deployment", "not_recorded_in_layout", false},
		{"v1-without-input", "not_recorded_in_layout", false},
		{"nonfixture-no-pin", "not_recorded_in_layout", false},
		{"fixture-no-pin", "missing_object", true},
		{"recorder-deployment", "missing_object", true},
		{"unverified-old-deployment", "missing_object", true},
		{"present-invalid-end", "missing_object", true},
		{"v1-recorder-resume", "not_recorded_in_layout", true},
	}
	for _, tc := range cases {
		i := historicalInput(tc.name)
		version := 2
		switch tc.name {
		case "v1-without-input", "v1-recorder-resume":
			version = 1
		case "fixture-no-pin":
			i.Providers[0].ProductOutcome = "success"
		case "recorder-deployment":
			i.Deployment = retainDeployment(t, s)
		case "verified-old-deployment":
			i.Deployment = retainDeploymentFor(t, s, false)
		case "unverified-old-deployment":
			i.Deployment = &manifests.FixedObjectIdentity{SizeBytes: 13, SHA256: strings.Repeat("a", 64)}
		case "present-invalid-end":
			put(t, s, recorder.ExecutionEndKey(i.RunID, 0, 0), []byte("{"))
		}
		m, _ := historicalRun(t, s, i, version, "", false)
		historicalPut(t, s, i.RunID, "run-manifest.json", m)
		if version != 1 {
			historicalPut(t, s, i.RunID, cloudstage.StoredInputPath, historicalInputWire(i, ""))
		}
		if tc.name == "v1-recorder-resume" {
			historicalPut(t, s, i.RunID, cloudstage.StoredInputPath, i)
			resume := recoveryInput(t, i)
			resume.Providers[0].ReuseNative = true
			resume.Deployment = retainDeployment(t, s)
			historicalPut(t, s, i.RunID, resume.StoredInputPath, resume)
		}
	}
	report := runLoad(t, url, s, false)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := syntheticID(tc.name)
			endKey := recorder.ExecutionEndKey(run, 0, 0)
			if tc.name == "v1-recorder-resume" {
				// The resumed generation's recorder deployment outweighs the v1 manifest.
				get(t, c, true, `SELECT open AND pending_keys ? $2::text AND NOT (pending_keys ? $3::text)
					FROM mar_index.load_state WHERE run_id=$1`, run, recorder.ExecutionEndKey(run, 1, 0), endKey)
				get(t, c, "missing_object", `SELECT unavailable->>'record_complete' FROM mar_index.executions
					WHERE run_id=$1 AND generation=1`, run)
				get(t, c, tc.reason, `SELECT unavailable->>'record_complete' FROM mar_index.executions
					WHERE run_id=$1 AND generation=0`, run)
				return
			}
			get(t, c, tc.open, `SELECT open FROM mar_index.load_state WHERE run_id=$1`, run)
			get(t, c, tc.open, `SELECT pending_keys ? $2::text FROM mar_index.load_state WHERE run_id=$1`, run, endKey)
			get(t, c, tc.reason, `SELECT unavailable->>'title' FROM mar_index.reviews WHERE run_id=$1`, run)
			reason := tc.reason
			if tc.name == "present-invalid-end" {
				reason = "invalid_record"
				hasIssue(t, report, endKey, reason)
			}
			get(t, c, reason, `SELECT unavailable->>'record_complete' FROM mar_index.executions WHERE run_id=$1`, run)
		})
	}
}

func putLegacyHistory(t *testing.T, s fixtureStore, run, name, version string, events ...wire) string {
	t.Helper()
	rel := "status/history/" + syntheticID(name) + ".json"
	historicalPut(t, s, run, rel, wire{"version": "workflow-timing." + version, "events": events})
	return runKey(run, rel)
}

func legacyHistoryEvent(id, previous int, kind string, at *time.Time) wire {
	return wire{"id": id, "previous": previous, "type": kind, "time": at}
}

func putLegacyJoin(t *testing.T, s fixtureStore, run, name, version, arn, bucket string) string {
	t.Helper()
	rel := "status/join/" + syntheticID(name) + ".json"
	instance := wire{"reviewer_id": "codex", "provider": "codex", "attempt_id": historicalProviderID,
		"manifest": runKey(run, manifests.ProviderAttemptPath("codex", historicalProviderID))}
	if version == "v1" {
		instance["outcome"] = "recorded"
	} else {
		instance["reconciliation"], instance["extraction"] = "recorded", "recorded"
		instance["extraction_manifest"] = runKey(run, manifests.NormalizationAttemptPath("codex", historicalNormID))
	}
	historicalPut(t, s, run, rel, wire{"version": "review-join." + version, "execution_arn": arn,
		"run_id": run, "bucket": bucket, "time": origin, "decision": "passed",
		"expected_count": 1, "received_count": 1, "instances": []wire{instance}})
	return runKey(run, rel)
}

func TestPreRecorderExecutionHistory(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	stop := origin.Add(2 * time.Second)
	cases := []struct{ name, version, terminal, status, reason, detail string }{
		{name: "merge-v1", version: "v1", terminal: "ExecutionSucceeded", status: "SUCCEEDED"},
		{name: "merge-v2", version: "v2", terminal: "ExecutionFailed", status: "FAILED"},
		{name: "aborted", version: "v2", terminal: "ExecutionAborted", status: "ABORTED"},
		{name: "timed-out", version: "v2", terminal: "ExecutionTimedOut", status: "TIMED_OUT"},
		{name: "disagreement", version: "v2", reason: "invalid_record", detail: "history snapshots disagree"},
		{name: "gap", version: "v2", reason: "invalid_record", detail: "history is not contiguous from event 1"},
		{name: "two-generations", version: "v2", reason: "ambiguous_attempt", detail: "history cannot be assigned across multiple generations"},
		{name: "no-proof", version: "v2"},
		{name: "missing-start", version: "v2", reason: "invalid_record", detail: "history does not start with ExecutionStarted"},
		{name: "terminal-before-last", version: "v2", reason: "invalid_record", detail: "history has an invalid terminal event"},
		{name: "duplicate-start", version: "v2", reason: "invalid_record", detail: "history is not contiguous from event 1"},
		{name: "v1-with-reviewer", version: "v1", reason: "invalid_record", detail: "unusable history snapshot"},
		{name: "case-variant-history-member", version: "v2", reason: "invalid_record", detail: "unusable history snapshot"},
		{name: "wrong-join-bucket", version: "v2", terminal: "ExecutionSucceeded", status: "SUCCEEDED"},
		{name: "conflicting-joins", version: "v2", terminal: "ExecutionSucceeded", status: "SUCCEEDED"},
		{name: "no-terminal", version: "v2"},
		{name: "redriven-succeeded", version: "v2", terminal: "ExecutionSucceeded", status: "SUCCEEDED"},
		{name: "redriven-unfinished", version: "v2"},
		{name: "redrive-without-terminal", version: "v2", reason: "invalid_record", detail: "history has a redrive that does not follow a failed, aborted or timed-out end"},
		{name: "redrive-after-success", version: "v2", reason: "invalid_record", detail: "history has a redrive that does not follow a failed, aborted or timed-out end"},
		{name: "redrive-clock-backwards", version: "v2", reason: "invalid_record", detail: "history start, end and redrive times are out of order"},
		{name: "unreported-boundary-clocks", version: "v2", terminal: "ExecutionSucceeded", status: "SUCCEEDED"},
		{name: "two-machines", version: "v2", reason: "invalid_record", detail: "history names more than one machine"},
		{name: "absent-history", version: "v2", reason: "missing_object", detail: "no workflow history is stored"},
		{name: "machine-conflict", version: "v2", reason: "invalid_record", detail: "history machine conflicts with other execution evidence"},
		{name: "mixed-versions", version: "v2", terminal: "ExecutionSucceeded", status: "SUCCEEDED"},
		{name: "v1-without-state-names", version: "v1", terminal: "ExecutionSucceeded", status: "SUCCEEDED"},
		{name: "v1-state-names-in-initial-only", version: "v1", terminal: "ExecutionSucceeded", status: "SUCCEEDED"},
		{name: "different-state-names", version: "v2", reason: "invalid_record", detail: "history snapshots disagree"},
		{name: "state-on-execution-started", version: "v1", reason: "invalid_record", detail: "invalid history event"},
	}
	for _, tc := range cases {
		i := historicalInput(tc.name)
		if tc.name == "machine-conflict" {
			// Fixture work under an old deployment cannot have run the review machine.
			i.Providers[0].ProductOutcome = "success"
			i.Deployment = retainDeploymentFor(t, s, false)
		}
		if tc.name != "no-proof" {
			historicalPut(t, s, i.RunID, cloudstage.StoredInputPath, i)
		}
		if tc.name == "two-generations" {
			next := recoveryInput(t, i)
			next.Providers[0].ReuseNative = true
			historicalPut(t, s, i.RunID, next.StoredInputPath, next)
		}
		first := legacyHistoryEvent(1, 0, "ExecutionStarted", &origin)
		state := legacyHistoryEvent(2, 1, "PassStateEntered", nil)
		state["state"] = "ReviewMachineReviewChoice"
		if tc.version == "v2" {
			state["reviewer"] = "codex"
		}
		switch tc.name {
		case "missing-start":
			first["type"] = "PassStateEntered"
		case "terminal-before-last":
			state = legacyHistoryEvent(2, 1, "ExecutionSucceeded", &stop)
			putLegacyHistory(t, s, i.RunID, "after-terminal", tc.version, legacyHistoryEvent(3, 2, "PassStateEntered", nil))
		case "duplicate-start":
			state = legacyHistoryEvent(2, 1, "ExecutionStarted", &stop)
		case "v1-with-reviewer":
			state["reviewer"] = "codex"
		case "redrive-without-terminal":
			putLegacyHistory(t, s, i.RunID, "redrive", tc.version, state, legacyHistoryEvent(3, 2, "ExecutionRedriven", &stop))
		case "redrive-after-success":
			succeeded, redriven := origin.Add(time.Second), origin.Add(1500*time.Millisecond)
			putLegacyHistory(t, s, i.RunID, "redrive", tc.version, state, legacyHistoryEvent(3, 2, "ExecutionSucceeded", &succeeded),
				legacyHistoryEvent(4, 3, "ExecutionRedriven", &redriven), legacyHistoryEvent(5, 4, "ExecutionFailed", &stop))
		case "redrive-clock-backwards":
			// Fails at 3s and is redriven at 4s, but reports success at 1s.
			failed, redriven, succeeded := origin.Add(3*time.Second), origin.Add(4*time.Second), origin.Add(time.Second)
			putLegacyHistory(t, s, i.RunID, "redrive", tc.version, state, legacyHistoryEvent(3, 2, "ExecutionFailed", &failed),
				legacyHistoryEvent(4, 3, "ExecutionRedriven", &redriven), legacyHistoryEvent(5, 4, "ExecutionSucceeded", &succeeded))
		case "two-machines":
			other := legacyHistoryEvent(3, 2, "PassStateEntered", nil)
			other["state"] = "FixtureMachineReviewChoice"
			putLegacyHistory(t, s, i.RunID, "other-machine", tc.version, state, other)
		case "redriven-unfinished":
			failed := origin.Add(time.Second)
			putLegacyHistory(t, s, i.RunID, "redrive", tc.version, state, legacyHistoryEvent(3, 2, "ExecutionFailed", &failed),
				legacyHistoryEvent(4, 3, "ExecutionRedriven", &stop), legacyHistoryEvent(5, 4, "PassStateEntered", nil))
		}
		switch tc.name {
		case "absent-history":
		case "v1-without-state-names":
			// The first v1 writer recorded no state names.
			unnamed := legacyHistoryEvent(2, 1, "PassStateEntered", nil)
			putLegacyHistory(t, s, i.RunID, "initial", "v1", first, unnamed)
		case "v1-state-names-in-initial-only":
			// The same merge with the snapshots in the other order.
			putLegacyHistory(t, s, i.RunID, "initial", "v1", first, state)
			state = legacyHistoryEvent(2, 1, "PassStateEntered", nil)
		case "different-state-names":
			renamed := legacyHistoryEvent(2, 1, "PassStateEntered", nil)
			renamed["state"], renamed["reviewer"] = "ReviewMachineOtherChoice", "codex"
			putLegacyHistory(t, s, i.RunID, "initial", tc.version, first, state)
			putLegacyHistory(t, s, i.RunID, "renamed", tc.version, first, renamed)
		case "state-on-execution-started":
			// The writers took state names only from state-entered and
			// state-exited events, so this one would classify the machine.
			named := legacyHistoryEvent(1, 0, "ExecutionStarted", &origin)
			named["state"] = "FixtureMachinePrepare"
			putLegacyHistory(t, s, i.RunID, "initial", "v1", first, legacyHistoryEvent(2, 1, "PassStateEntered", nil))
			putLegacyHistory(t, s, i.RunID, "named", "v2", named)
		case "mixed-versions":
			// The v1 reporter never recorded the reviewer the v2 snapshot names.
			unattributed := legacyHistoryEvent(2, 1, "PassStateEntered", nil)
			unattributed["state"] = state["state"]
			putLegacyHistory(t, s, i.RunID, "initial", "v1", first, unattributed)
		case "case-variant-history-member":
			key := runKey(i.RunID, "status/history/"+syntheticID("initial")+".json")
			put(t, s, key, withMember(t, wire{"version": "workflow-timing.v2", "events": []wire{first, state}}, "Version", "workflow-timing.v2"))
		default:
			putLegacyHistory(t, s, i.RunID, "initial", tc.version, first, state)
		}
		switch tc.name {
		case "disagreement":
			different := legacyHistoryEvent(1, 0, "ExecutionStarted", &stop)
			putLegacyHistory(t, s, i.RunID, "different", tc.version, different, state)
		case "gap":
			putLegacyHistory(t, s, i.RunID, "gap", tc.version, legacyHistoryEvent(4, 2, "ExecutionSucceeded", &stop))
		case "no-terminal":
			w := workflow{machine: "ReviewMachine", run: syntheticID("another-execution")}
			putLegacyJoin(t, s, i.RunID, "wrong-name", tc.version, w.arn(), testBucket)
		case "two-generations":
			w := workflow{machine: "ReviewMachine", run: i.RunID, generation: 1}
			putLegacyJoin(t, s, i.RunID, "resume-join", tc.version, w.arn(), testBucket)
		default:
			if tc.name == "unreported-boundary-clocks" {
				putLegacyHistory(t, s, i.RunID, "terminal", tc.version, state, legacyHistoryEvent(3, 2, "ExecutionFailed", nil),
					legacyHistoryEvent(4, 3, "ExecutionRedriven", nil), legacyHistoryEvent(5, 4, tc.terminal, &stop))
			} else if tc.name == "redriven-succeeded" {
				failed := origin.Add(time.Second)
				putLegacyHistory(t, s, i.RunID, "terminal", tc.version, state, legacyHistoryEvent(3, 2, "ExecutionFailed", &failed),
					legacyHistoryEvent(4, 3, "ExecutionRedriven", &failed), legacyHistoryEvent(5, 4, tc.terminal, &stop))
			} else if tc.terminal != "" {
				putLegacyHistory(t, s, i.RunID, "terminal", tc.version, state, legacyHistoryEvent(3, 2, tc.terminal, &stop))
			}
			if tc.terminal != "" {
				w := workflow{machine: "ReviewMachine", run: i.RunID}
				bucket := testBucket
				if tc.name == "wrong-join-bucket" {
					bucket = "another-bucket"
				}
				putLegacyJoin(t, s, i.RunID, "join", tc.version, w.arn(), bucket)
				if tc.name == "conflicting-joins" {
					w.machine = "DifferentMachine"
					putLegacyJoin(t, s, i.RunID, "second-join", tc.version, w.arn(), testBucket)
				}
			}
		}
	}
	report := runLoad(t, url, s, false)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := syntheticID(tc.name)
			switch {
			case tc.name == "no-proof":
				// Without a layout proof the history is unread inventory.
				if slices.ContainsFunc(report.Issues, func(i reviewindex.Issue) bool {
					return i.RunID == run && strings.HasPrefix(i.Key, runKey(run, "status/"))
				}) {
					t.Fatalf("unused history was reported: %+v", report.Issues)
				}
				get(t, c, 0, `SELECT count(*) FROM mar_index.executions WHERE run_id=$1`, run)
			case tc.detail != "":
				if !slices.ContainsFunc(report.Issues, func(i reviewindex.Issue) bool {
					return i.RunID == run && i.Key == runKey(run, "status/history") && i.Reason == tc.reason && i.Detail == tc.detail
				}) {
					t.Fatalf("missing history exclusion: %+v", report.Issues)
				}
				if tc.name == "absent-history" {
					get(t, c, false, `SELECT open FROM mar_index.load_state WHERE run_id=$1`, run)
				}
				want := 1
				if tc.name == "two-generations" {
					want = 2
					w := workflow{machine: "ReviewMachine", run: run, generation: 1}
					get(t, c, w.arn(), `SELECT execution_arn FROM mar_index.executions WHERE run_id=$1 AND generation=1`, run)
					get(t, c, "not_recorded_in_layout", `SELECT unavailable->>'execution_arn' FROM mar_index.executions WHERE run_id=$1 AND generation=0`, run)
				}
				get(t, c, want, `SELECT count(*) FROM mar_index.executions WHERE run_id=$1 AND started_at IS NULL
					AND ran IS NULL AND unavailable->>'started_at'=$2 AND unavailable->>'status'=$2`, run, tc.reason)
			case tc.status == "":
				// A read history that ends before the execution did.
				if tc.name == "no-terminal" {
					hasIssue(t, report, runKey(run, "status/join/"+syntheticID("wrong-name")+".json"), "invalid_record")
				}
				if slices.ContainsFunc(report.Issues, func(i reviewindex.Issue) bool { return i.Key == runKey(run, "status/history") }) {
					t.Fatalf("used history was reported: %+v", report.Issues)
				}
				get(t, c, true, `SELECT ran AND started_at=$2 AND status IS NULL AND stopped_at IS NULL
					AND unavailable->>'status'='not_recorded_in_layout' AND unavailable->>'stopped_at'='not_recorded_in_layout'
					AND execution_arn IS NULL AND unavailable->>'execution_arn'='not_recorded_in_layout'
					FROM mar_index.executions WHERE run_id=$1`, run, origin)
				get(t, c, true, `SELECT started_at=$2 AND ended_at IS NULL AND unavailable->>'elapsed_ms'='not_recorded_in_layout'
					FROM mar_index.timing WHERE run_id=$1 AND scope='execution'`, run, origin)
			default:
				w := workflow{machine: "ReviewMachine", run: run}
				get(t, c, true, `SELECT ran AND started_at=$2 AND stopped_at=$3 AND status=$4
					AND unavailable @> '{"state_machine_arn":"not_recorded_in_layout","error":"not_recorded_in_layout",
						"redrive_count":"not_recorded_in_layout","record_complete":"not_recorded_in_layout"}'
					FROM mar_index.executions WHERE run_id=$1`, run, origin, stop, tc.status)
				switch tc.name {
				case "wrong-join-bucket", "conflicting-joins":
					get(t, c, true, `SELECT execution_arn IS NULL AND unavailable->>'execution_arn'='not_recorded_in_layout'
						FROM mar_index.executions WHERE run_id=$1`, run)
					if tc.name == "wrong-join-bucket" {
						hasIssue(t, report, runKey(run, "status/join/"+syntheticID("join")+".json"), "invalid_record")
					}
				default:
					get(t, c, w.arn(), `SELECT execution_arn FROM mar_index.executions WHERE run_id=$1`, run)
				}
				get(t, c, true, `SELECT started_at=$2 AND ended_at=$3 AND elapsed_ms=2000
					FROM mar_index.timing WHERE run_id=$1 AND scope='execution' AND kind='execution'`, run, origin, stop)
				get(t, c, false, `SELECT fixture FROM mar_index.reviews WHERE run_id=$1`, run)
			}
		})
	}
}

// History and join records are read only for a generation that uses legacy
// evidence. Otherwise, like other reporter traces, they are unread inventory.
func TestUnusedHistoryAndJoinAreInventory(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := historicalInput("recorder-awaiting-end")
	i.Deployment = retainDeployment(t, s)
	historicalPut(t, s, i.RunID, cloudstage.StoredInputPath, i)
	fixture := start(t, s, "fixture", reviewer.Grok)
	prepareRun(t, s, fixture, false)
	ended := start(t, s, "pre-recorder", reviewer.Grok)
	prepareRun(t, s, ended, false)
	w := workflow{machine: "ReviewMachine", run: ended.RunID}
	w.end(t, s, ended, types.ExecutionStatusSucceeded, w.event(types.HistoryEventTypeExecutionStarted, 0).Id)
	runs := []string{i.RunID, fixture.RunID, ended.RunID}
	before := runLoad(t, url, s, false)
	for _, run := range runs {
		putLegacyHistory(t, s, run, "recorder", "v2", legacyHistoryEvent(1, 0, "ExecutionStarted", &origin))
		for _, rel := range []string{"status/history/Not_An_ID.json", "status/join/Not_An_ID.json"} {
			put(t, s, runKey(run, rel), []byte("{"))
		}
	}
	after := runLoad(t, url, s, false)
	if !reflect.DeepEqual(before.Issues, after.Issues) || !reflect.DeepEqual(before.Open, after.Open) || after.Runs["all"].Unchanged != len(runs) {
		t.Fatalf("unused history changed the runs: before=%+v after=%+v", before, after)
	}
	get(t, c, "missing_object", `SELECT unavailable->>'started_at' FROM mar_index.executions WHERE run_id=$1`, i.RunID)
}

func TestPreRecorderAdmissionAndEarlyRedrive(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "pre-recorder", reviewer.Grok)
	historicalPut(t, s, i.RunID, "admission.json", cloudstage.AdmissionHandoff{
		Schema: "admission.v1", RepositoryID: 42,
		InputSHA256: strings.Repeat("f", 64), // Digest of the workflow request received by admission.
		Admission:   reviewprogress.Admission{RunID: i.RunID, Rejection: "duplicate_head", Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40)},
	})
	// A pre-recorder execution redriven under the recorder follows the
	// recorder rules: its unwritten first-segment records stay pending.
	j := start(t, s, "pre-recorder", reviewer.Grok)
	prepareRun(t, s, j, false)
	w := workflow{machine: "ReviewMachine", run: j.RunID}
	early := taskARN(70)
	_, done := w.task("Unmapped", w.event(types.HistoryEventTypeExecutionStarted, 0).Id, early, strings.Repeat("a", 64), "review", "")
	initial := w.end(t, s, j, types.ExecutionStatusFailed, done)
	redrive := w.event(types.HistoryEventTypeExecutionRedriven, int64(len(w.events))).Id
	w.end(t, s, j, types.ExecutionStatusFailed, redrive)
	if err := os.Remove(s.path(initial)); err != nil {
		t.Fatal(err)
	}
	report := runLoad(t, url, s, false)
	if len(report.Open) != 1 || report.Open[0].RunID != j.RunID {
		t.Fatalf("open runs: %+v", report.Open)
	}
	hasIssue(t, report, initial, "missing_object")
	hasIssue(t, report, taskproof.ReportKey(early), "missing_object")
	get(t, c, true, `SELECT open AND pending_keys ? $2::text AND pending_keys ? $3::text
		FROM mar_index.load_state WHERE run_id=$1`, j.RunID, initial, taskproof.ReportKey(early))
	for _, issue := range report.Issues {
		if strings.HasPrefix(issue.Key, "runs/"+i.RunID+"/status/history") {
			t.Fatalf("a review rejected at admission reported a history issue: %+v", issue)
		}
	}
	get(t, c, true, `SELECT admission_outcome='duplicate_head' AND status IS NULL AND unavailable->>'status'='not_recorded_in_layout'
		FROM mar_index.executions WHERE run_id=$1`, i.RunID)
	get(t, c, "not_recorded_in_layout", `SELECT unavailable->>'prepared_at' FROM mar_index.reviews WHERE run_id=$1`, i.RunID)
	get(t, c, true, `SELECT status='FAILED' AND redrive_count=1 AND NOT record_complete FROM mar_index.executions WHERE run_id=$1`, j.RunID)
}

func TestPreRecorderV1ProjectAttemptsWithoutInput(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := historicalInput("v1-attempts-without-input")
	m, diff := historicalRun(t, s, i, 1, "", false)
	root := historicalPut(t, s, i.RunID, "run-manifest.json", m)
	p, native := historicalProvider(t, s, i, root, 1, false)
	pin := historicalPut(t, s, i.RunID, manifests.ProviderAttemptPath("codex", historicalProviderID), p)
	norm := historicalAggregate(t, s, i, root, diff, pin, native, 5)
	normPath := manifests.ConsolidationAttemptPath(i.ConsolidationAttemptID)
	historicalPut(t, s, i.RunID, normPath, norm)

	// A failed Consolidate attempt never had findings to record.
	f := historicalInput("v1-failed-normalization")
	fm, fdiff := historicalRun(t, s, f, 1, "", false)
	froot := historicalPut(t, s, f.RunID, "run-manifest.json", fm)
	fp, fnative := historicalProvider(t, s, f, froot, 1, false)
	fpin := historicalPut(t, s, f.RunID, manifests.ProviderAttemptPath("codex", historicalProviderID), fp)
	failed := historicalAggregate(t, s, f, froot, fdiff, fpin, fnative, 5)
	failed["outcome"], failed["classification"] = "failed", "launch_failed"
	delete(failed, "normalized_output")
	failedPath := runKey(f.RunID, manifests.ConsolidationAttemptPath(f.ConsolidationAttemptID))
	historicalPut(t, s, f.RunID, manifests.ConsolidationAttemptPath(f.ConsolidationAttemptID), failed)

	// Output discarded for a credential did exist, so its findings are missing.
	d := historicalInput("v1-discarded-normalization")
	dm, ddiff := historicalRun(t, s, d, 1, "", false)
	droot := historicalPut(t, s, d.RunID, "run-manifest.json", dm)
	dp, dnative := historicalProvider(t, s, d, droot, 1, false)
	dpin := historicalPut(t, s, d.RunID, manifests.ProviderAttemptPath("codex", historicalProviderID), dp)
	discarded := historicalAggregate(t, s, d, droot, ddiff, dpin, dnative, 5)
	discarded["outcome"], discarded["classification"] = "failed", "credential_detected"
	discarded["discarded_normalized_output"] = manifests.DiscardedObject{SHA256: strings.Repeat("d", 64), Reason: "credential_detected"}
	delete(discarded, "normalized_output")
	discardedPath := runKey(d.RunID, manifests.ConsolidationAttemptPath(d.ConsolidationAttemptID))
	historicalPut(t, s, d.RunID, manifests.ConsolidationAttemptPath(d.ConsolidationAttemptID), discarded)

	report := runLoad(t, url, s, false)
	if slices.ContainsFunc(report.Issues, func(i reviewindex.Issue) bool { return i.SourceKey == failedPath }) {
		t.Fatalf("failed Consolidate attempt was reported: %+v", report.Issues)
	}
	if !slices.ContainsFunc(report.Issues, func(i reviewindex.Issue) bool {
		return i.SourceKey == discardedPath && i.Reason == "not_recorded_in_layout" && i.Detail == "findings were not recorded"
	}) {
		t.Fatalf("discarded Consolidate output was not reported: %+v", report.Issues)
	}
	get(t, c, "failed", `SELECT outcome FROM mar_index.steps WHERE run_id=$1 AND kind='consolidate'`, f.RunID)
	if len(report.Open) != 0 {
		t.Fatalf("v1 run stayed open: %+v", report.Open)
	}
	get(t, c, true, `SELECT generation=0 AND ran IS NULL AND unavailable @>
		'{"ran":"not_recorded_in_layout","started_at":"not_recorded_in_layout","status":"not_recorded_in_layout",
		  "requested_by":"not_recorded_in_layout","deployment_sha256":"not_recorded_in_layout"}'
		FROM mar_index.executions WHERE run_id=$1`, i.RunID)
	get(t, c, 2, `SELECT count(*) FROM mar_index.steps WHERE run_id=$1 AND launch_ordinal=-1 AND outcome='success'`, i.RunID)
	get(t, c, 0, `SELECT count(*) FROM mar_index.findings`)
	if !slices.ContainsFunc(report.Issues, func(issue reviewindex.Issue) bool {
		return issue.SourceKey == runKey(i.RunID, normPath) && issue.Reason == "not_recorded_in_layout" && issue.Detail == "findings were not recorded"
	}) {
		t.Fatalf("missing finding coverage: %+v", report.Issues)
	}
}

func TestPreRecorderAttemptsAndLateEnd(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := completeRunMode(t, s, "pre-recorder", reviewer.Codex, reviewer.Muse)
	key := recorder.ExecutionEndKey(i.RunID, 0, 0)
	body := storedBytes(t, s, key)
	if err := os.Remove(s.path(key)); err != nil {
		t.Fatal(err)
	}
	stop := origin.Add(2 * time.Second)
	putLegacyHistory(t, s, i.RunID, "legacy", "v2", legacyHistoryEvent(1, 0, "ExecutionStarted", &origin),
		legacyHistoryEvent(2, 1, "ExecutionFailed", &stop))
	report := runLoad(t, url, s, false)
	if len(report.Open) != 0 {
		t.Fatalf("pre-recorder run stayed open: %+v", report.Open)
	}
	get(t, c, "FAILED", `SELECT status FROM mar_index.executions`)
	get(t, c, "Synthetic review", `SELECT title FROM mar_index.reviews`)
	get(t, c, 5, `SELECT count(*) FROM mar_index.steps WHERE launch_ordinal=-1 AND schedule_event_id IS NULL AND task_arn IS NULL
		AND unavailable @> '{"schedule_event_id":"not_recorded_in_layout","task_arn":"not_recorded_in_layout"}' AND outcome='success'`)
	get(t, c, 7, `SELECT count(*) FROM mar_index.timing WHERE launch_ordinal=-1 AND kind IN ('manifest','native')`)
	get(t, c, 3, `SELECT count(*) FROM mar_index.token_use WHERE launch_ordinal=-1`)
	get(t, c, 4, `SELECT count(*) FROM mar_index.findings WHERE launch_ordinal=-1`)
	get(t, c, 1, `SELECT count(*) FROM mar_index.warnings WHERE launch_ordinal=-1`)
	_, err := c.Exec(t.Context(), `UPDATE mar_index.steps SET schedule_event_id=123, unavailable=unavailable-'schedule_event_id'
		WHERE launch_ordinal=-1`)
	var pgerr *pgconn.PgError
	if !errors.As(err, &pgerr) || pgerr.ConstraintName != "steps_launch_ordinal_check" {
		t.Fatalf("schema allowed a recorded schedule with ordinal -1: %v", err)
	}
	var before string
	query := `SELECT xmin::text FROM mar_index.load_state`
	if err = c.QueryRow(t.Context(), query).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if unchanged := runLoad(t, url, s, false); unchanged.Runs["all"].Unchanged != 1 {
		t.Fatalf("second load rewrote the run: %+v", unchanged.Runs)
	}
	get(t, c, before, query)

	put(t, s, key, body)
	if late := runLoad(t, url, s, false); late.Runs["all"].Loaded != 1 || len(late.Open) != 0 {
		t.Fatalf("late end did not replace the projection: %+v", late)
	}
	get(t, c, "SUCCEEDED", `SELECT status FROM mar_index.executions`)
	get(t, c, 0, `SELECT count(*) FROM mar_index.steps WHERE launch_ordinal=-1`)
	get(t, c, 5, `SELECT count(*) FROM mar_index.steps WHERE launch_ordinal=0 AND schedule_event_id IS NOT NULL
		AND container_exit_code=0 AND stop_code='EssentialContainerExited'`)
	get(t, c, 0, `SELECT count(*) FROM mar_index.timing WHERE timing_key='execution'`)

	t.Run("missing-description-with-end", func(t *testing.T) {
		// With an end record the recorder rules apply: the absent description
		// is reported, as for any recorder run.
		descriptionKey := runKey(i.RunID, reviewrecord.DescriptionPath)
		description := storedBytes(t, s, descriptionKey)
		if err := os.Remove(s.path(descriptionKey)); err != nil {
			t.Fatal(err)
		}
		report := runLoad(t, url, s, false)
		hasIssue(t, report, descriptionKey, "missing_object")
		get(t, c, "missing_object", `SELECT unavailable->>'title' FROM mar_index.reviews WHERE run_id=$1`, i.RunID)
		put(t, s, descriptionKey, description)
	})
	t.Run("missing-full-stop-with-end", func(t *testing.T) {
		stopKey := taskproof.ReportKey(taskARN(10))
		if err := os.Remove(s.path(stopKey)); err != nil {
			t.Fatal(err)
		}
		report := runLoad(t, url, s, false)
		hasIssue(t, report, stopKey, "missing_object")
		get(t, c, true, `SELECT open AND pending_keys ? $2::text FROM mar_index.load_state WHERE run_id=$1`, i.RunID, stopKey)
		get(t, c, 1, `SELECT count(*) FROM mar_index.steps WHERE run_id=$1 AND launch_ordinal=0
			AND unavailable->>'stop_reason'='missing_object'`, i.RunID)
	})
}

func TestPreRecorderAttemptUsesEarliestMatchingInput(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "pre-recorder", reviewer.Codex, reviewer.Grok)
	m := prepareRun(t, s, i, false)
	work := i.Providers[0]
	provider(t, s, i, work, m, false)
	unselected := work
	unselected.ProviderAttemptID = syntheticID("unselected-attempt")
	provider(t, s, i, unselected, m, false)
	next := recoveryInput(t, i)
	for n := range next.Providers {
		next.Providers[n].ReuseNative = true
	}
	historicalPut(t, s, i.RunID, next.StoredInputPath, next)
	runLoad(t, url, s, false)
	get(t, c, 2, `SELECT count(*) FROM mar_index.executions`)
	get(t, c, 1, `SELECT count(*) FROM mar_index.steps`)
	get(t, c, true, `SELECT generation=0 AND launch_ordinal=-1 AND step_folder=$1 AND reviewer_id=$2 FROM mar_index.steps`,
		strings.TrimSuffix(manifests.ProviderAttemptPath(work.Provider, work.ProviderAttemptID), "/manifest.json"), work.ReviewerKey())

	w := workflow{machine: "ReviewMachine", run: i.RunID}
	t.Run("earliest-has-end", func(t *testing.T) {
		w.end(t, s, i, types.ExecutionStatusSucceeded, w.event(types.HistoryEventTypeExecutionStarted, 0).Id)
		report := runLoad(t, url, s, false)
		hasIssue(t, report, runKey(i.RunID, manifests.ProviderAttemptPath(work.Provider, work.ProviderAttemptID)), "ambiguous_attempt")
		get(t, c, 0, `SELECT count(*) FROM mar_index.steps WHERE run_id=$1`, i.RunID)
	})
	t.Run("earliest-has-rejected-end", func(t *testing.T) {
		key := recorder.ExecutionEndKey(i.RunID, 0, 0)
		if err := os.WriteFile(s.path(key), []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
		report := runLoad(t, url, s, false)
		hasIssue(t, report, key, "invalid_record")
		get(t, c, 0, `SELECT count(*) FROM mar_index.steps WHERE run_id=$1`, i.RunID)
	})

	for _, name := range []string{"launch-names-other-generation", "launch-disagrees-with-join"} {
		t.Run(name, func(t *testing.T) {
			input := historicalInput(name)
			historicalPut(t, s, input.RunID, cloudstage.StoredInputPath, input)
			launch := workflow{machine: "ReviewMachine", run: input.RunID}
			join := launch
			if name == "launch-names-other-generation" {
				launch.generation = 1
				resume := recoveryInput(t, input)
				resume.Providers[0].ReuseNative = true
				historicalPut(t, s, input.RunID, resume.StoredInputPath, resume)
			} else {
				join.machine = "DifferentMachine"
				putLegacyJoin(t, s, input.RunID, "join", "v2", join.arn(), testBucket)
			}
			attemptKey := putFailedNormalization(t, s, input.RunID, launch.arn(), taskARN(62))
			report := runLoad(t, url, s, false)
			if slices.ContainsFunc(report.Issues, func(i reviewindex.Issue) bool {
				return i.Key == attemptKey && i.Reason == "invalid_record"
			}) {
				t.Fatalf("launch fixture failed manifest checks: %+v", report.Issues)
			}
			if name == "launch-disagrees-with-join" {
				get(t, c, join.arn(), `SELECT execution_arn FROM mar_index.executions WHERE run_id=$1`, input.RunID)
			}
			get(t, c, 0, `SELECT count(*) FROM mar_index.steps WHERE run_id=$1`, input.RunID)
		})
	}
}

func putFailedNormalization(t *testing.T, s fixtureStore, run, execution, task string) string {
	t.Helper()
	x := historicalAttemptFacts(manifests.NormalizationAttemptSchema, run)
	x["agent"], x["provider"], x["provider_attempt_id"], x["normalization_attempt_id"] = "codex", "codex", historicalProviderID, historicalNormID
	x["outcome"], x["classification"], x["recorded_by"] = "failed", "launch_failed", "orchestration"
	x["launch_evidence"] = historicalPut(t, s, run, manifests.NormalizationPath("codex", historicalNormID, manifests.NormalizationLaunchEvidenceName),
		manifests.NormalizationLaunchEvidence{SchemaVersion: manifests.NormalizationLaunchEvidenceSchema, RunID: run, Provider: "codex",
			ProviderAttemptID: historicalProviderID, ConsolidationAttemptID: historicalNormID, RecordedAt: origin.Format(time.RFC3339),
			ExecutionARN: execution, TaskARN: task, Error: "States.TaskFailed"})
	rel := manifests.NormalizationAttemptPath("codex", historicalNormID)
	historicalPut(t, s, run, rel, x)
	return runKey(run, rel)
}

func TestPreRecorderVerifiedLaunchAndReceipt(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := historicalInput("verified-launch-and-receipt")
	m, _ := historicalRun(t, s, i, 2, "", true)
	root := historicalPut(t, s, i.RunID, "run-manifest.json", m)
	historicalPut(t, s, i.RunID, cloudstage.StoredInputPath, i)
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	p := historicalAttemptFacts(manifests.ProviderAttemptSchema, i.RunID)
	p["provider"], p["provider_attempt_id"] = "codex", historicalProviderID
	p["outcome"], p["classification"], p["recorded_by"] = "failed", "launch_failed", "orchestration"
	p["input"] = manifests.InputIdentity{RunManifestPath: root.Path, RunManifestSizeBytes: root.SizeBytes, RunManifestSHA256: root.SHA256}
	providerPath := manifests.ProviderAttemptPath("codex", historicalProviderID)
	p["launch_evidence"] = historicalPut(t, s, i.RunID, strings.TrimSuffix(providerPath, "manifest.json")+"evidence/launch/0.json",
		manifests.ProviderLaunchEvidence{SchemaVersion: manifests.LaunchEvidenceSchema, RunID: i.RunID, Provider: "codex",
			ProviderAttemptID: historicalProviderID, RecordedAt: origin.Format(time.RFC3339), ExecutionARN: w.arn(),
			Error: "ECS.AmazonECSException", OriginalRequestID: "request", ExpectedCluster: clusterARN,
			ExpectedTaskDefinition: "task-definition", ExpectedExecutionRole: "role", ExpectedImage: "image", RetryReason: "failure",
			Failures: []manifests.ProviderLaunchFailure{{Reason: "synthetic"}}, ECRProbe: manifests.ProviderLaunchECRProbe{
				At: origin.Format(time.RFC3339), Identity: "image", RequestID: "probe", Status: "not_found"}})
	historicalPut(t, s, i.RunID, providerPath, p)
	task := taskARN(61)
	putFailedNormalization(t, s, i.RunID, w.arn(), task)
	writeReceipt(t, s, task, w.arn(), "EssentialContainerExited")
	if report := runLoad(t, url, s, false); len(report.Open) != 0 {
		t.Fatalf("missing full report opened the pre-recorder run: %+v", report.Open)
	}
	get(t, c, 1, `SELECT count(*) FROM mar_index.steps WHERE kind='review'`)
	get(t, c, true, `SELECT launch_ordinal=0 AND workflow_error='ECS.AmazonECSException' AND outcome='failed'
		FROM mar_index.steps WHERE kind='review'`)
	get(t, c, true, `SELECT launch_ordinal=-1 AND workflow_error='States.TaskFailed' AND task_arn=$1
		AND stop_code='EssentialContainerExited' AND task_definition_arn IS NOT NULL AND outcome='failed'
		AND unavailable->>'stop_reason'='not_recorded_in_layout'
		FROM mar_index.steps WHERE kind='normalize'`, task)
}

func TestPreRecorderLaunchDisagreesWithJoin(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := historicalInput("launch-disagrees-with-join")
	m, _ := historicalRun(t, s, i, 2, "", true)
	root := historicalPut(t, s, i.RunID, "run-manifest.json", m)
	historicalPut(t, s, i.RunID, cloudstage.StoredInputPath, i)
	launch := workflow{machine: "ReviewMachine", run: i.RunID}
	join := workflow{machine: "DifferentMachine", run: i.RunID}
	putLegacyJoin(t, s, i.RunID, "join", "v2", join.arn(), testBucket)
	p := historicalAttemptFacts(manifests.ProviderAttemptSchema, i.RunID)
	p["provider"], p["provider_attempt_id"] = "codex", historicalProviderID
	p["outcome"], p["classification"], p["recorded_by"] = "failed", "launch_failed", "orchestration"
	p["input"] = manifests.InputIdentity{RunManifestPath: root.Path, RunManifestSizeBytes: root.SizeBytes, RunManifestSHA256: root.SHA256}
	providerPath := manifests.ProviderAttemptPath("codex", historicalProviderID)
	launchRel := strings.TrimSuffix(providerPath, "manifest.json") + "evidence/launch/0.json"
	p["launch_evidence"] = historicalPut(t, s, i.RunID, launchRel,
		manifests.ProviderLaunchEvidence{SchemaVersion: manifests.LaunchEvidenceSchema, RunID: i.RunID, Provider: "codex",
			ProviderAttemptID: historicalProviderID, RecordedAt: origin.Format(time.RFC3339), ExecutionARN: launch.arn(),
			Error: "ECS.AmazonECSException", OriginalRequestID: "request", ExpectedCluster: clusterARN,
			ExpectedTaskDefinition: "task-definition", ExpectedExecutionRole: "role", ExpectedImage: "image", RetryReason: "failure",
			Failures: []manifests.ProviderLaunchFailure{{Reason: "synthetic"}}, ECRProbe: manifests.ProviderLaunchECRProbe{
				At: origin.Format(time.RFC3339), Identity: "image", RequestID: "probe", Status: "not_found"}})
	historicalPut(t, s, i.RunID, providerPath, p)
	task := taskARN(63)
	putFailedNormalization(t, s, i.RunID, launch.arn(), task)
	// A probed report would be read and rejected.
	put(t, s, taskproof.ReportKey(task), []byte("{"))
	report := runLoad(t, url, s, false)
	hasIssue(t, report, runKey(i.RunID, launchRel), "invalid_record")
	hasIssue(t, report, runKey(i.RunID, manifests.NormalizationPath("codex", historicalNormID, manifests.NormalizationLaunchEvidenceName)), "invalid_record")
	if len(report.Open) != 0 || slices.ContainsFunc(report.Issues, func(i reviewindex.Issue) bool { return i.Key == taskproof.ReportKey(task) }) {
		t.Fatalf("launch for another execution was probed: %+v", report)
	}
	get(t, c, join.arn(), `SELECT execution_arn FROM mar_index.executions WHERE run_id=$1`, i.RunID)
	get(t, c, 0, `SELECT count(*) FROM mar_index.steps WHERE run_id=$1`, i.RunID)
}

func putJoinInstances(t *testing.T, s fixtureStore, run, name, arn string, instances ...wire) string {
	t.Helper()
	rel := "status/join/" + syntheticID(name) + ".json"
	historicalPut(t, s, run, rel, wire{"version": "review-join.v2", "execution_arn": arn, "run_id": run, "bucket": testBucket,
		"time": origin, "decision": "passed", "expected_count": len(instances), "received_count": len(instances), "instances": instances})
	return runKey(run, rel)
}

func joinInstance(reviewer, provider, attempt string) wire {
	return wire{"reviewer_id": reviewer, "provider": provider, "attempt_id": attempt, "reconciliation": "recorded",
		"extraction": "recorded", "manifest": "manifest", "extraction_manifest": "extraction"}
}

// putProviderLaunch stores a failed Codex attempt whose verified launch
// evidence records the given launch attempt.
func putProviderLaunch(t *testing.T, s fixtureStore, run string, root manifests.ObjectIdentity, execution string, attempt int) string {
	t.Helper()
	p := historicalAttemptFacts(manifests.ProviderAttemptSchema, run)
	p["provider"], p["provider_attempt_id"] = "codex", historicalProviderID
	p["outcome"], p["classification"], p["recorded_by"] = "failed", "launch_failed", "orchestration"
	p["input"] = manifests.InputIdentity{RunManifestPath: root.Path, RunManifestSizeBytes: root.SizeBytes, RunManifestSHA256: root.SHA256}
	providerPath := manifests.ProviderAttemptPath("codex", historicalProviderID)
	launchRel := strings.TrimSuffix(providerPath, "manifest.json") + fmt.Sprintf("evidence/launch/%d.json", attempt)
	p["launch_evidence"] = historicalPut(t, s, run, launchRel,
		manifests.ProviderLaunchEvidence{SchemaVersion: manifests.LaunchEvidenceSchema, RunID: run, Provider: "codex",
			ProviderAttemptID: historicalProviderID, LaunchAttempt: attempt, RecordedAt: origin.Format(time.RFC3339), ExecutionARN: execution,
			Error: "ECS.AmazonECSException", OriginalRequestID: "request", ExpectedCluster: clusterARN,
			ExpectedTaskDefinition: "task-definition", ExpectedExecutionRole: "role", ExpectedImage: "image", RetryReason: "failure",
			Failures: []manifests.ProviderLaunchFailure{{Reason: "synthetic"}}, ECRProbe: manifests.ProviderLaunchECRProbe{
				At: origin.Format(time.RFC3339), Identity: "image", RequestID: "probe", Status: "not_found"}})
	historicalPut(t, s, run, providerPath, p)
	return runKey(run, launchRel)
}

// A join supplies the execution ARN only for the attempts the generation
// selected: from its stored input, or the verified v1 manifest roster.
func TestPreRecorderJoinRoster(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	codex := joinInstance("codex", "codex", historicalProviderID)
	claude := joinInstance("claude", "claude", syntheticID("claude-attempt"))
	cases := []struct {
		name string
		// roster is the v1 manifest's selected providers; nil uses the
		// stored input instead.
		roster    []string
		instances []wire
		agrees    bool
	}{
		{"input-agrees", nil, []wire{codex}, true},
		{"input-other-attempt", nil, []wire{joinInstance("codex", "codex", syntheticID("other-attempt"))}, false},
		{"input-other-reviewer", nil, []wire{joinInstance("muse", "muse", historicalProviderID)}, false},
		{"v1-roster-agrees", []string{"codex"}, []wire{codex}, true},
		{"v1-outside-roster", []string{"codex"}, []wire{joinInstance("muse", "muse", historicalProviderID)}, false},
		{"v1-outside-roster-no-provider", []string{"codex"}, []wire{joinInstance("muse", "", historicalProviderID)}, false},
		{"v1-two-reviewers-agree", []string{"codex", "claude"}, []wire{codex, claude}, true},
		{"v1-repeated-attempt", []string{"codex", "claude"}, []wire{codex, joinInstance("claude", "claude", historicalProviderID)}, false},
	}
	joins := map[string]string{}
	for _, tc := range cases {
		i := historicalInput(tc.name)
		if tc.roster != nil {
			m, _ := historicalRun(t, s, i, 1, "", false)
			m["selected_providers"] = tc.roster
			historicalPut(t, s, i.RunID, "run-manifest.json", m)
		} else {
			historicalPut(t, s, i.RunID, cloudstage.StoredInputPath, i)
		}
		w := workflow{machine: "ReviewMachine", run: i.RunID}
		joins[tc.name] = putJoinInstances(t, s, i.RunID, "join", w.arn(), tc.instances...)
	}
	report := runLoad(t, url, s, false)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := syntheticID(tc.name)
			w := workflow{machine: "ReviewMachine", run: run}
			if tc.agrees {
				if tc.roster != nil && slices.ContainsFunc(report.Issues, func(i reviewindex.Issue) bool { return i.Key == runKey(run, "run-manifest.json") }) {
					t.Fatalf("run manifest was rejected: %+v", report.Issues)
				}
				get(t, c, w.arn(), `SELECT execution_arn FROM mar_index.executions WHERE run_id=$1`, run)
				return
			}
			hasIssue(t, report, joins[tc.name], "invalid_record")
			get(t, c, true, `SELECT execution_arn IS NULL AND unavailable->>'execution_arn'='not_recorded_in_layout'
				FROM mar_index.executions WHERE run_id=$1`, run)
		})
	}
}

// Conflicting joins leave no execution for launch evidence to bind to.
func TestPreRecorderConflictingJoinsBindNoLaunch(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := historicalInput("conflicting-joins-launch")
	historicalPut(t, s, i.RunID, cloudstage.StoredInputPath, i)
	launch := workflow{machine: "ReviewMachine", run: i.RunID}
	other := workflow{machine: "DifferentMachine", run: i.RunID}
	first := putLegacyJoin(t, s, i.RunID, "first", "v2", launch.arn(), testBucket)
	second := putLegacyJoin(t, s, i.RunID, "second", "v2", other.arn(), testBucket)
	task := taskARN(64)
	putFailedNormalization(t, s, i.RunID, launch.arn(), task)
	// A probed report would be read and rejected.
	put(t, s, taskproof.ReportKey(task), []byte("{"))
	report := runLoad(t, url, s, false)
	if !slices.ContainsFunc(report.Issues, func(i reviewindex.Issue) bool {
		return (i.Key == first || i.Key == second) && i.Reason == "ambiguous_attempt"
	}) {
		t.Fatalf("join conflict was not reported: %+v", report.Issues)
	}
	hasIssue(t, report, runKey(i.RunID, manifests.NormalizationPath("codex", historicalNormID, manifests.NormalizationLaunchEvidenceName)), "invalid_record")
	if slices.ContainsFunc(report.Issues, func(i reviewindex.Issue) bool { return i.Key == taskproof.ReportKey(task) }) {
		t.Fatalf("a launch bound despite conflicting joins: %+v", report.Issues)
	}
	get(t, c, true, `SELECT execution_arn IS NULL FROM mar_index.executions WHERE run_id=$1`, i.RunID)
	get(t, c, 0, `SELECT count(*) FROM mar_index.steps WHERE run_id=$1`, i.RunID)
}

// A stored join that does not verify leaves no execution for launch evidence
// to bind to, like a join conflict.
func TestPreRecorderUnverifiedJoinBindsNoLaunch(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	for n, name := range []string{"rejected-join", "unroutable-join"} {
		t.Run(name, func(t *testing.T) {
			i := historicalInput(name)
			historicalPut(t, s, i.RunID, cloudstage.StoredInputPath, i)
			launch := workflow{machine: "ReviewMachine", run: i.RunID}
			named := launch
			instance := joinInstance("codex", "codex", historicalProviderID)
			if name == "rejected-join" {
				instance = joinInstance("codex", "codex", syntheticID("other-attempt"))
			} else {
				named.run = syntheticID("another-execution")
			}
			join := putJoinInstances(t, s, i.RunID, "join", named.arn(), instance)
			task := taskARN(65 + n)
			putFailedNormalization(t, s, i.RunID, launch.arn(), task)
			// A probed report would be read and rejected.
			put(t, s, taskproof.ReportKey(task), []byte("{"))
			report := runLoad(t, url, s, false)
			hasIssue(t, report, join, "invalid_record")
			hasIssue(t, report, runKey(i.RunID, manifests.NormalizationPath("codex", historicalNormID, manifests.NormalizationLaunchEvidenceName)), "invalid_record")
			if slices.ContainsFunc(report.Issues, func(i reviewindex.Issue) bool { return i.Key == taskproof.ReportKey(task) }) {
				t.Fatalf("a launch bound despite an unverified join: %+v", report.Issues)
			}
			get(t, c, true, `SELECT execution_arn IS NULL FROM mar_index.executions WHERE run_id=$1`, i.RunID)
			get(t, c, 0, `SELECT count(*) FROM mar_index.steps WHERE run_id=$1`, i.RunID)
		})
	}
}

// A stored attempt keeps the ordinal its verified launch evidence recorded.
func TestPreRecorderStoredAttemptKeepsLaunchOrdinal(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := historicalInput("v1-recorded-launch-ordinal")
	m, _ := historicalRun(t, s, i, 1, "", false)
	root := historicalPut(t, s, i.RunID, "run-manifest.json", m)
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	putLegacyJoin(t, s, i.RunID, "join", "v2", w.arn(), testBucket)
	putProviderLaunch(t, s, i.RunID, root, w.arn(), 2)
	runLoad(t, url, s, false)
	get(t, c, true, `SELECT launch_ordinal=2 AND schedule_event_id IS NULL
		AND unavailable->>'schedule_event_id'='not_recorded_in_layout' AND workflow_error='ECS.AmazonECSException'
		FROM mar_index.steps WHERE run_id=$1 AND kind='review'`, i.RunID)
}

// A generation that reuses a native review gets no step for it, even when an
// inconsistent launch names that generation.
func TestPreRecorderReusedNativeGetsNoStoredStep(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := historicalInput("reused-native-launch")
	m, _ := historicalRun(t, s, i, 2, "", true)
	root := historicalPut(t, s, i.RunID, "run-manifest.json", m)
	historicalPut(t, s, i.RunID, cloudstage.StoredInputPath, i)
	resume := recoveryInput(t, i)
	resume.Providers[0].ReuseNative = true
	historicalPut(t, s, i.RunID, resume.StoredInputPath, resume)
	w := workflow{machine: "ReviewMachine", run: i.RunID, generation: 1}
	putJoinInstances(t, s, i.RunID, "resume-join", w.arn(), joinInstance("codex", "codex", historicalProviderID))
	putProviderLaunch(t, s, i.RunID, root, w.arn(), 0)
	runLoad(t, url, s, false)
	get(t, c, w.arn(), `SELECT execution_arn FROM mar_index.executions WHERE run_id=$1 AND generation=1`, i.RunID)
	get(t, c, 0, `SELECT count(*) FROM mar_index.steps WHERE run_id=$1 AND kind='review'`, i.RunID)
}

// The v1 missing-input exception is for legacy evidence only; a generation
// with an end record keeps the recorder treatment.
func TestV1RunWithEndRecordExpectsInput(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := historicalInput("v1-with-end-record")
	m, _ := historicalRun(t, s, i, 1, "", false)
	historicalPut(t, s, i.RunID, "run-manifest.json", m)
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	w.end(t, s, i, types.ExecutionStatusSucceeded, w.event(types.HistoryEventTypeExecutionStarted, 0).Id)
	report := runLoad(t, url, s, false)
	hasIssue(t, report, runKey(i.RunID, cloudstage.StoredInputPath), "missing_object")
	get(t, c, "missing_object", `SELECT unavailable->>'deployment_sha256' FROM mar_index.executions WHERE run_id=$1`, i.RunID)
}

func TestLegacyJoinV1ProjectsReconciliationWithoutExtraction(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := historicalInput("v1-join")
	historicalPut(t, s, i.RunID, cloudstage.StoredInputPath, i)
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	key := putLegacyJoin(t, s, i.RunID, "v1-outcome", "v1", w.arn(), testBucket)
	join := stored[wire](t, s, key)
	join["decision"] = "blocked"
	join["instances"].([]any)[0].(map[string]any)["outcome"] = "unreconciled"
	replaceStored(t, s, key, join)
	runLoad(t, url, s, false)
	get(t, c, true, `SELECT gate_join->>'decision'='blocked'
		AND gate_join->>'expected_count'='1' AND gate_join->>'received_count'='1'
		AND gate_join#>>'{instances,0,reconciliation}'='unreconciled'
		AND NOT ((gate_join#>'{instances,0}') ? 'extraction')
		FROM mar_index.executions WHERE run_id=$1`, i.RunID)
}

func TestInvalidLegacyJoinKeepsExecutionBinding(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	for _, tc := range []struct {
		name, version, outcome string
		received               int
		validAlternative       bool
	}{
		{name: "v2-negative-count", version: "v2", received: -1},
		{name: "v1-negative-count", version: "v1", received: -1},
		{name: "v1-inconsistent-outcome", version: "v1", received: 1, outcome: "missing"},
		{name: "v2-with-earlier-valid-join", version: "v2", received: -1, validAlternative: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := historicalInput(tc.name)
			historicalPut(t, s, i.RunID, cloudstage.StoredInputPath, i)
			w := workflow{machine: "ReviewMachine", run: i.RunID}
			key := putLegacyJoin(t, s, i.RunID, "invalid-join", tc.version, w.arn(), testBucket)
			join := stored[wire](t, s, key)
			join["received_count"], join["time"] = tc.received, origin.Add(time.Second)
			if tc.outcome != "" {
				join["instances"].([]any)[0].(map[string]any)["outcome"] = tc.outcome
			}
			replaceStored(t, s, key, join)
			if tc.validAlternative {
				putLegacyJoin(t, s, i.RunID, "valid-join", tc.version, w.arn(), testBucket)
			}

			report := runLoad(t, url, s, false)
			get(t, c, w.arn(), `SELECT execution_arn FROM mar_index.executions WHERE run_id=$1`, i.RunID)
			if tc.validAlternative {
				get(t, c, true, `SELECT gate_join->>'received_count'='1' AND NOT (unavailable ? 'gate_join')
					FROM mar_index.executions WHERE run_id=$1`, i.RunID)
			} else {
				get(t, c, "invalid_record", `SELECT unavailable->>'gate_join' FROM mar_index.executions
					WHERE run_id=$1 AND gate_join IS NULL`, i.RunID)
			}
			hasIssue(t, report, key, "invalid_record")
		})
	}
}
