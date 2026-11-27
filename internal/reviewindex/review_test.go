package reviewindex_test

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/recorder"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewindex"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/taskproof"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

func storedBytes(t *testing.T, s fixtureStore, key string) []byte {
	t.Helper()
	raw, err := os.ReadFile(s.path(key))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func stored[T any](t *testing.T, s fixtureStore, key string) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(storedBytes(t, s, key), &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func replaceStored(t *testing.T, s fixtureStore, key string, value any) []byte {
	t.Helper()
	raw := encode(t, value)
	if err := os.WriteFile(s.path(key), raw, 0600); err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestAdmissionRejectionDoesNotExpectPreparation(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Grok)
	w := workflow{machine: "ReviewMachine", run: i.RunID, admissionResult: "duplicate_head"}
	first := w.event(types.HistoryEventTypeExecutionStarted, 0).Id
	_, done := w.task("Admission", first, "", "", "", "")
	w.end(t, s, i, types.ExecutionStatusSucceeded, done)
	r := runLoad(t, url, s, false)
	if r.HasGaps() || len(r.NameOnly) != 0 {
		t.Fatalf("admission-only coverage: issues=%v name-only=%v open=%v", r.Issues, r.NameOnly, r.Open)
	}
	get(t, c, true, `SELECT repository_name='test-owner/sample' AND pull_number=42
		AND repository_id IS NULL AND title IS NULL AND prepared_at IS NULL
		AND unavailable = jsonb_build_object(
			'repository_id','not_recorded_in_layout','base_commit','not_recorded_in_layout',
			'head_commit','not_recorded_in_layout','merge_base_commit','not_recorded_in_layout',
			'prepared_at','not_recorded_in_layout','selected_reviewers','not_recorded_in_layout',
			'title','not_recorded_in_layout','author_id','not_recorded_in_layout',
			'author_login','not_recorded_in_layout','head_ref','not_recorded_in_layout',
			'base_ref','not_recorded_in_layout','pr_metadata_source','not_recorded_in_layout',
			'pr_metadata_observed_at','not_recorded_in_layout') FROM mar_index.reviews`)
	get(t, c, "duplicate_head", `SELECT admission_outcome FROM mar_index.executions`)
}

func TestUnfinishedAttemptWaitsForEndRecord(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Grok)
	m := prepareRun(t, s, i)
	p := i.Providers[0]
	provider(t, s, i, p, m, false)
	normalizeFixture(t, s, i, p)
	r := runLoad(t, url, s, false)
	if len(r.Issues) != 1 || r.Issues[0].Key != recorder.ExecutionEndKey(i.RunID, 0, 0) || r.Issues[0].Reason != "missing_object" {
		t.Fatalf("expected only pending end evidence: %v", r.Issues)
	}
	get(t, c, 0, `SELECT count(*) FROM mar_index.steps`)
}

func replaceCallback(t *testing.T, s fixtureStore, run, task, sum string) {
	t.Helper()
	key := recorder.ExecutionEndKey(run, 0, 0)
	e := stored[recorder.ExecutionEnd](t, s, key)
	for index, event := range *e.History {
		if event.TaskARN == task && event.ResultSHA256 != "" {
			(*e.History)[index].ResultSHA256 = sum
			raw := replaceStored(t, s, key, e)
			if _, err := recorder.DecodeExecutionEnd(raw, run, 0, 0); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("missing callback for %s", task)
}

func TestCallbackWithWrongDigestWithholdsAttemptFactsAndChildren(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := completeRun(t, s)
	for _, task := range []string{taskARN(20), taskARN(21), taskARN(30)} {
		replaceCallback(t, s, i.RunID, task, strings.Repeat("f", 64))
	}
	r := runLoad(t, url, s, false)
	for _, p := range i.Providers {
		hasIssue(t, r, runKey(i.RunID, manifests.NormalizeResultPath(p.ReviewerKey(), i.ConsolidationAttemptID)), "hash_mismatch")
	}
	hasIssue(t, r, runKey(i.RunID, manifests.ConsolidateResultPath(i.ConsolidationAttemptID)), "hash_mismatch")
	get(t, c, 3, `SELECT count(*) FROM mar_index.steps WHERE kind IN ('normalize','consolidate')
		AND task_arn IS NOT NULL AND outcome IS NULL AND unavailable->>'outcome'='hash_mismatch'`)
	get(t, c, 0, `SELECT count(*) FROM mar_index.findings`)
	get(t, c, 0, `SELECT count(*) FROM mar_index.warnings`)
}

func TestConflictingEndsAndStopFacts(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Grok)
	m := prepareRun(t, s, i)
	p := i.Providers[0]
	provider(t, s, i, p, m, false)
	aKey := runKey(i.RunID, manifests.ReviewResultPath(p.Provider, p.ReviewerKey(), p.ProviderAttemptID))
	a, err := manifests.DecodeReviewResult(storedBytes(t, s, aKey))
	if err != nil {
		t.Fatal(err)
	}
	a.Manifest.ContainerExitCode = aws.Int(17)
	raw, err := manifests.EncodeReviewResult(a)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path(aKey), raw, 0600); err != nil {
		t.Fatal(err)
	}
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	call := cloudstage.ReviewRequest{RunID: i.RunID, Bucket: testBucket, Provider: p.Provider, ReviewerID: p.ReviewerKey(), ProviderAttemptID: p.ProviderAttemptID}
	first := w.event(types.HistoryEventTypeExecutionStarted, 0).Id
	task := taskARN(62)
	_, done := w.task("GrokReview1", w.iteration(first, 0), task, callDigest(t, s, "review", call), "review", "")
	firstEnd := w.end(t, s, i, types.ExecutionStatusFailed, done)
	// The redrive is individually valid but rewrites the previous event
	// of the first segment's terminal event.
	w.events[len(w.events)-1].PreviousEventId = first
	retry := w.event(types.HistoryEventTypeExecutionRedriven, int64(len(w.events))).Id
	_, done = w.task("GrokReview2", w.iteration(retry, 0), "", "", "", "ECS.AmazonECSException")
	secondEnd := w.end(t, s, i, types.ExecutionStatusSucceeded, done)
	fullStop(t, s, task, w.arn())
	fullKey := taskproof.ReportKey(task)
	full := stored[taskproof.StopReport](t, s, fullKey)
	full.PullStartedAt = aws.Time(full.PullStoppedAt.Add(time.Second))
	raw = replaceStored(t, s, fullKey, full)
	if _, err := taskproof.DecodeStopReport(raw, clusterARN, task, w.arn()); err != nil {
		t.Fatal(err)
	}

	r := runLoad(t, url, s, false)
	hasIssue(t, r, secondEnd, "invalid_record")
	hasIssue(t, r, fullKey, "invalid_record")
	for _, issue := range r.Issues {
		if issue.Key == firstEnd {
			t.Fatalf("healthy end blamed for bad stop span: %+v", issue)
		}
	}
	get(t, c, "FAILED", `SELECT status FROM mar_index.executions`)
	get(t, c, false, `SELECT record_complete FROM mar_index.executions`)
	get(t, c, 1, `SELECT count(*) FROM mar_index.steps WHERE outcome='success' AND container_exit_code IS NULL AND unavailable->>'container_exit_code'='invalid_record'`)
	get(t, c, 0, `SELECT count(*) FROM mar_index.timing WHERE kind='pull'`)
	get(t, c, 1, `SELECT count(*) FROM mar_index.timing WHERE kind='task'`)

}

func TestRecordedCaptureGapsAreCoverageIssues(t *testing.T) {
	url, _ := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Codex)
	m := prepareRun(t, s, i)
	p := i.Providers[0]
	providerWith(t, s, i, p, m, true, true, func(c *reviewer.EvidenceIndex) {
		c.Complete = false
		c.Gap = "capture incomplete"
		c.Gaps = []reviewer.EvidenceGap{{Reason: "stream limit reached", Stream: "stdout", Offset: 12}}
	})
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	call := cloudstage.ReviewRequest{RunID: i.RunID, Bucket: testBucket, Provider: p.Provider, ReviewerID: p.ReviewerKey(), ProviderAttemptID: p.ProviderAttemptID}
	task := taskARN(63)
	_, done := w.task("CodexReview1", w.iteration(w.event(types.HistoryEventTypeExecutionStarted, 0).Id, 0), task, callDigest(t, s, "review", call), "review", "")
	w.end(t, s, i, types.ExecutionStatusSucceeded, done)
	fullStop(t, s, task, w.arn())
	r := runLoad(t, url, s, false)
	index := runKey(i.RunID, manifests.ReviewResultPath(p.Provider, p.ReviewerKey(), p.ProviderAttemptID))
	hasIssue(t, r, index, "stream limit reached")
	hasIssue(t, r, index, "capture incomplete")
	var markdown bytes.Buffer
	if err := r.WriteMarkdown(&markdown); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(markdown.String(), strconv.Quote(index)+` "stream limit reached"`) {
		t.Fatalf("gap reason is not quoted like its key:\n%s", markdown.String())
	}
}

// A rejected gap entry leaves the recorded gap list unknown rather than
// shorter or empty, and the capture's completeness unknown even when both
// producer flags say complete.
func TestRejectedCaptureGapLeavesGapsUnknown(t *testing.T) {
	url, c := database(t)
	for n, complete := range []bool{false, true} {
		s := fixtureStore{t.TempDir()}
		i := start(t, s, "real", reviewer.Codex)
		m := prepareRun(t, s, i)
		p := i.Providers[0]
		providerWith(t, s, i, p, m, true, true, func(c *reviewer.EvidenceIndex) {
			c.Complete = complete
			if !complete {
				c.Gap = "capture incomplete"
			}
			c.Gaps = []reviewer.EvidenceGap{{Reason: "stream limit reached", Stream: "stdout", Offset: -1}}
		})
		w := workflow{machine: "ReviewMachine", run: i.RunID}
		call := cloudstage.ReviewRequest{RunID: i.RunID, Bucket: testBucket, Provider: p.Provider, ReviewerID: p.ReviewerKey(), ProviderAttemptID: p.ProviderAttemptID}
		task := taskARN(72 + n)
		_, done := w.task("CodexReview1", w.iteration(w.event(types.HistoryEventTypeExecutionStarted, 0).Id, 0), task, callDigest(t, s, "review", call), "review", "")
		w.end(t, s, i, types.ExecutionStatusSucceeded, done)
		fullStop(t, s, task, w.arn())
		r := runLoad(t, url, s, false)
		hasIssue(t, r, runKey(i.RunID, manifests.ReviewResultPath(p.Provider, p.ReviewerKey(), p.ProviderAttemptID)), "invalid_record")
		get(t, c, true, `SELECT capture_gaps IS NULL AND unavailable->>'capture_gaps'='invalid_record'
			AND capture_complete IS NULL AND unavailable->>'capture_complete'='invalid_record'
			FROM mar_index.steps WHERE kind='review' AND run_id=$1`, i.RunID)
	}
}

// A malformed newest end record is a missing segment: the execution is not
// complete, and its status comes from the last valid end.
func TestMalformedNewestEndLeavesRecordIncomplete(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Grok)
	prepareRun(t, s, i)
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	_, done := w.task("Prepare", w.event(types.HistoryEventTypeExecutionStarted, 0).Id, "", "", "", "")
	w.end(t, s, i, types.ExecutionStatusSucceeded, done)
	newest := recorder.ExecutionEndKey(i.RunID, 0, 1)
	put(t, s, newest, []byte("{"))
	r := runLoad(t, url, s, false)
	hasIssue(t, r, newest, "invalid_record")
	get(t, c, true, `SELECT status='SUCCEEDED' AND record_complete=false FROM mar_index.executions`)
}

func TestMissingDescriptionNamesNewestEnd(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Grok)
	prepareRun(t, s, i)
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	_, failed := w.task("GrokReview1", w.iteration(w.event(types.HistoryEventTypeExecutionStarted, 0).Id, 0), "", "", "", "ECS.AmazonECSException")
	oldest := w.end(t, s, i, types.ExecutionStatusFailed, failed)
	retry := w.event(types.HistoryEventTypeExecutionRedriven, int64(len(w.events))).Id
	_, done := w.task("GrokReview2", w.iteration(retry, 0), "", "", "", "ECS.AmazonECSException")
	newest := w.end(t, s, i, types.ExecutionStatusFailed, done)
	if newest != recorder.ExecutionEndKey(i.RunID, 0, 1) {
		t.Fatalf("redrive end key=%s", newest)
	}
	// Both ends survive and neither carries a review description.
	for redrive, key := range []string{oldest, newest} {
		e := stored[recorder.ExecutionEnd](t, s, key)
		e.Description = nil
		if _, err := recorder.DecodeExecutionEnd(replaceStored(t, s, key, e), i.RunID, 0, int32(redrive)); err != nil {
			t.Fatal(err)
		}
	}
	r := runLoad(t, url, s, false)
	hasIssue(t, r, newest, "missing_object")
	if slices.ContainsFunc(r.Issues, func(i reviewindex.Issue) bool { return i.Key == oldest }) {
		t.Fatalf("missing description named the superseded end: %+v", r.Issues)
	}
	get(t, c, true, `SELECT title IS NULL AND unavailable->>'title'='missing_object' FROM mar_index.reviews`)
}

func recoveryInput(t *testing.T, base hosted.ExecutionInput) hosted.ExecutionInput {
	t.Helper()
	next := base
	next.Providers = slices.Clone(base.Providers)
	next.ConsolidationAttemptID = "newnormalization"
	next.StoredInputPath = cloudstage.RecoveryInputPath(1)
	size, sum := artifacts.HashBytes(encode(t, base))
	next.Recovery = &cloudstage.RecoveryReference{RequestedBy: 21, Generation: 1,
		OriginalInput: manifests.FixedObjectIdentity{SizeBytes: size, SHA256: sum},
		PreviousInput: manifests.ObjectIdentity{Path: cloudstage.StoredInputPath, SizeBytes: size, SHA256: sum}}
	return next
}

func TestRecoveryInputIsExpectedForEndedGeneration(t *testing.T) {
	url, _ := database(t)
	s := fixtureStore{t.TempDir()}
	base := start(t, s, "real", reviewer.Grok)
	prepareRun(t, s, base)
	resume := workflow{machine: "ReviewMachine", run: base.RunID, generation: 1}
	resume.end(t, s, recoveryInput(t, base), types.ExecutionStatusSucceeded, resume.event(types.HistoryEventTypeExecutionStarted, 0).Id)
	r := runLoad(t, url, s, false)
	hasIssue(t, r, runKey(base.RunID, cloudstage.RecoveryInputPath(1)), "missing_object")
}

func TestCorruptStopReportExplainsMissingStopFacts(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Grok)
	prepareRun(t, s, i)
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	task := taskARN(64)
	_, done := w.task("GrokReview1", w.iteration(w.event(types.HistoryEventTypeExecutionStarted, 0).Id, 0), task, "", "", "States.TaskFailed")
	w.end(t, s, i, types.ExecutionStatusFailed, done)
	put(t, s, taskproof.ReportKey(task), []byte(`{"schema_version":"ecs-stop-report.v1"}`))
	r := runLoad(t, url, s, false)
	hasIssue(t, r, taskproof.ReportKey(task), "invalid_record")
	get(t, c, 1, `SELECT count(*) FROM mar_index.steps WHERE task_arn=$1 AND stop_code IS NULL
		AND unavailable->>'stop_code'='invalid_record' AND unavailable->>'task_definition_arn'='invalid_record'`, task)
}

func TestLaterEndFillsEarlierEventFacts(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Grok)
	prepareRun(t, s, i)
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	scheduled, failed := w.task("GrokReview1", w.iteration(w.event(types.HistoryEventTypeExecutionStarted, 0).Id, 0), "", "", "", "ECS.AmazonECSException")
	firstEnd := w.end(t, s, i, types.ExecutionStatusFailed, failed)
	// The first record did not observe the failure time. The redrive's
	// cumulative record does.
	e := stored[recorder.ExecutionEnd](t, s, firstEnd)
	for index, event := range *e.History {
		if event.ID == failed {
			(*e.History)[index].Time = nil
			(*e.History)[index].Unavailable = map[string]string{"time": "not_reported"}
		}
	}
	if _, err := recorder.DecodeExecutionEnd(replaceStored(t, s, firstEnd, e), i.RunID, 0, 0); err != nil {
		t.Fatal(err)
	}
	retry := w.event(types.HistoryEventTypeExecutionRedriven, int64(len(w.events))).Id
	_, done := w.task("GrokReview2", w.iteration(retry, 0), "", "", "", "ECS.AmazonECSException")
	w.end(t, s, i, types.ExecutionStatusFailed, done)
	r := runLoad(t, url, s, false)
	if len(r.Open) != 0 {
		t.Fatalf("both segment ends are present: %+v", r.Open)
	}
	get(t, c, true, `SELECT ended_at IS NOT NULL AND elapsed_ms IS NOT NULL FROM mar_index.timing WHERE timing_key=$1`, fmt.Sprintf("workflow/%d", scheduled))
}

func TestNewestRedriveIsOrderedNumerically(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Grok)
	prepareRun(t, s, i)
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	previous := w.event(types.HistoryEventTypeExecutionStarted, 0).Id
	var ends []string
	for redrive := range 11 {
		if redrive > 0 {
			previous = w.event(types.HistoryEventTypeExecutionRedriven, int64(len(w.events))).Id
		}
		fail, status := "ECS.AmazonECSException", types.ExecutionStatusFailed
		if redrive == 10 {
			fail, status = "", types.ExecutionStatusSucceeded
		}
		_, done := w.task(fmt.Sprintf("GrokReview%d", redrive+1), w.iteration(previous, 0), "", "", "", fail)
		ends = append(ends, w.end(t, s, i, status, done))
	}
	// Retain redrives 0, 2 and 10: as text, 0-10.json sorts before 0-2.json.
	for redrive, key := range ends {
		if redrive != 0 && redrive != 2 && redrive != 10 {
			if err := os.Remove(s.path(key)); err != nil {
				t.Fatal(err)
			}
		}
	}
	runLoad(t, url, s, false)
	get(t, c, true, `SELECT redrive_count=10 AND status='SUCCEEDED' FROM mar_index.executions`)
}

func TestSkippedNormalizationAfterProviderFailureIsNotMissing(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Grok)
	m := prepareRun(t, s, i)
	p := i.Providers[0]
	providerWith(t, s, i, p, m, false, false, nil)
	x := cloudstage.NormalizeRequest{RunID: i.RunID, Bucket: testBucket, ReviewerID: p.ReviewerKey(), Provider: p.Provider,
		ProviderAttemptID: p.ProviderAttemptID, ConsolidationAttemptID: i.ConsolidationAttemptID, Fixture: true}
	if out, err := cloudstage.Normalize(t.Context(), encode(t, x), host(t, s)); err != nil || out.Status != cloudstage.StatusNoop {
		t.Fatalf("provider failure should skip Normalize: %+v %v", out, err)
	}
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	call := cloudstage.ReviewRequest{RunID: i.RunID, Bucket: testBucket, Provider: p.Provider, ReviewerID: p.ReviewerKey(), ProviderAttemptID: p.ProviderAttemptID}
	reviewTask, normalizeTask := taskARN(65), taskARN(66)
	_, reviewed := w.task("GrokReview1", w.iteration(w.event(types.HistoryEventTypeExecutionStarted, 0).Id, 0), reviewTask, callDigest(t, s, "review", call), "review", "")
	_, done := w.task("Extract", reviewed, normalizeTask, callDigest(t, s, "extract", x), "extract", "")
	w.end(t, s, i, types.ExecutionStatusSucceeded, done)
	fullStop(t, s, reviewTask, w.arn())
	fullStop(t, s, normalizeTask, w.arn())
	r := runLoad(t, url, s, false)
	normalizeKey := runKey(i.RunID, manifests.NormalizeResultPath(p.ReviewerKey(), i.ConsolidationAttemptID))
	for _, issue := range r.Issues {
		if issue.Key == normalizeKey {
			t.Fatalf("expected Normalize skip reported: %+v", issue)
		}
	}
	get(t, c, 1, `SELECT count(*) FROM mar_index.steps WHERE kind='normalize' AND task_arn=$1 AND outcome IS NULL
		AND unavailable->>'outcome'='not_recorded_in_layout'`, normalizeTask)
	get(t, c, 1, `SELECT count(*) FROM mar_index.steps WHERE kind='review' AND outcome='failed'`)
}

func TestInvalidDeploymentReferenceRejectsExecutionInput(t *testing.T) {
	url, _ := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "deployed", reviewer.Grok)
	key := runKey(i.RunID, cloudstage.StoredInputPath)
	raw := stored[map[string]json.RawMessage](t, s, key)
	raw["deployment"] = encode(t, manifests.FixedObjectIdentity{SizeBytes: 0, SHA256: "not-a-digest"})
	replaceStored(t, s, key, raw)
	r := runLoad(t, url, s, false)
	hasIssue(t, r, key, "invalid_record")
	for _, issue := range r.Issues {
		if issue.Key == "" || issue.Key == "deployments/" {
			t.Fatalf("deployment reference reported without a key: %+v", r.Issues)
		}
	}
}

// An attempt whose reviewer and provider the verified run manifest does not
// select is invalid_record even without an input pin, and yields no step
// facts. A consistent early failure with only schedule evidence still loads.
func TestEarlyAttemptMustMatchRunRoster(t *testing.T) {
	url, c := database(t)
	for _, conflict := range []bool{false, true} {
		s := fixtureStore{t.TempDir()}
		i := start(t, s, "real", reviewer.Grok)
		prepared := i
		if conflict {
			prepared.Providers = start(t, fixtureStore{t.TempDir()}, "real", reviewer.Codex).Providers
		}
		prepareRun(t, s, prepared)
		p := i.Providers[0]
		providerWith(t, s, i, p, stage.LoadedRun{}, false, false, nil)
		w := workflow{machine: "ReviewMachine", run: i.RunID}
		task := taskARN(71)
		_, done := w.task("GrokReview1", w.iteration(w.event(types.HistoryEventTypeExecutionStarted, 0).Id, 0), task, "", "", "States.TaskFailed")
		w.end(t, s, i, types.ExecutionStatusFailed, done)
		fullStop(t, s, task, w.arn())
		r := runLoad(t, url, s, false)
		key := runKey(i.RunID, manifests.ReviewResultPath(p.Provider, p.ReviewerKey(), p.ProviderAttemptID))
		if !conflict {
			get(t, c, true, `SELECT outcome='failed' AND agent=$2 FROM mar_index.steps WHERE run_id=$1 AND kind='review'`, i.RunID, p.Provider)
			continue
		}
		hasIssue(t, r, key, "invalid_record")
		get(t, c, true, `SELECT outcome IS NULL AND agent IS NULL AND unavailable->>'outcome'='invalid_record'
			FROM mar_index.steps WHERE run_id=$1 AND kind='review'`, i.RunID)
	}
}

// Every operating system error other than a missing entry, here permission
// denied, stops the sweep naming the operation and key, and records nothing
// about the run. Enumeration precedes replacing the index; a rebuild that
// stops later leaves a partial index that the next load completes.
func TestPermissionDeniedStopsSweep(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permissions do not restrict root")
	}
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	runs := []string{start(t, s, "real", reviewer.Grok).RunID, start(t, s, "real", reviewer.Grok).RunID}
	slices.Sort(runs)
	runLoad(t, url, s, false)
	for _, denied := range []struct{ key, want, indexed string }{
		{runKey(runs[1], ""), `enumerate mirror runs: open "` + runKey(runs[1], "") + `": permission denied`, runs[0] + "," + runs[1]},
		// The file failure stops the rebuild after the first run.
		{runKey(runs[1], cloudstage.StoredInputPath), `read mirror run ` + runs[1] + `: open "` + runKey(runs[1], cloudstage.StoredInputPath) + `": permission denied`, runs[0]},
	} {
		path := s.path(denied.key)
		info, err := os.Stat(path)
		if err == nil {
			err = os.Chmod(path, 0)
		}
		if err != nil {
			t.Fatal(err)
		}
		restore := func() {
			if err := os.Chmod(path, info.Mode().Perm()); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(func() { _ = os.Chmod(path, info.Mode().Perm()) })
		if _, err = reviewindex.Load(t.Context(), url, s.dir, true); err == nil || !strings.Contains(err.Error(), denied.want) {
			restore()
			t.Fatalf("want %s, got %v", denied.want, err)
		}
		restore()
		get(t, c, denied.indexed, "SELECT string_agg(run_id, ',' ORDER BY run_id) FROM mar_index.reviews")
	}
	if r := runLoad(t, url, s, false); r.Runs["all"].Loaded != 1 || r.Runs["all"].Unchanged != 1 {
		t.Fatalf("the next load must complete the index: %+v", r.Runs["all"])
	}
	get(t, c, 2, "SELECT count(*) FROM mar_index.reviews")
}

// A save error that is not a PostgreSQL error, with the connection still
// usable, belongs to its run: it is load_failed and later runs still load.
func TestClientSideSaveErrorCostsOnlyItsRun(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	runs := []string{start(t, s, "real", reviewer.Grok).RunID, start(t, s, "real", reviewer.Grok).RunID}
	slices.Sort(runs)
	runLoad(t, url, s, false)
	// A NULL digest cannot be decoded into the loader's state.
	execSQL(t, c, "ALTER TABLE mar_index.load_state ALTER source_set_sha256 DROP NOT NULL")
	execSQL(t, c, "UPDATE mar_index.load_state SET source_set_sha256=NULL WHERE run_id=$1", runs[0])
	execSQL(t, c, "DELETE FROM mar_index.load_state WHERE run_id=$1", runs[1])
	r, err := reviewindex.Load(t.Context(), url, s.dir, false)
	if err != nil {
		t.Fatalf("one run's client-side error stopped the sweep: %v", err)
	}
	hasIssue(t, r, runKey(runs[0], ""), "load_failed")
	if all := r.Runs["all"]; all.Failed != 1 || all.Loaded != 1 {
		t.Fatalf("later run must still load: %+v", all)
	}
	get(t, c, true, "SELECT count(*)=1 FROM mar_index.load_state WHERE run_id=$1", runs[1])
}

// A stored projection version other than the loader's reloads an unchanged
// run, so a merged change to the projection reaches every indexed run.
func TestOtherProjectionVersionReloadsUnchangedRun(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	start(t, s, "real", reviewer.Grok)
	runLoad(t, url, s, false)
	var current int64
	if err := c.QueryRow(t.Context(), "SELECT projection_version FROM mar_index.load_state").Scan(&current); err != nil {
		t.Fatal(err)
	}
	execSQL(t, c, "UPDATE mar_index.load_state SET projection_version=$1", current-1)
	if r := runLoad(t, url, s, false); r.Runs["all"].Loaded != 1 || r.Runs["all"].Unchanged != 0 {
		t.Fatalf("other projection version must reload: %+v", r.Runs["all"])
	}
	get(t, c, current, "SELECT projection_version FROM mar_index.load_state")
	if r := runLoad(t, url, s, false); r.Runs["all"].Unchanged != 1 {
		t.Fatalf("same version and sources must stay unchanged: %+v", r.Runs["all"])
	}
}

// Only data and integrity errors and a cancelled statement belong to one
// run. A server-wide condition stops the sweep.
func TestServerWideDatabaseErrorStopsSweep(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	start(t, s, "real", reviewer.Grok)
	start(t, s, "real", reviewer.Grok)
	runLoad(t, url, s, false)
	execSQL(t, c, `TRUNCATE mar_index.load_state;
		CREATE FUNCTION mar_index.full_disk() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'synthetic disk full' USING ERRCODE='53100'; END $$;
		CREATE TRIGGER full_disk BEFORE INSERT ON mar_index.load_state FOR EACH ROW EXECUTE FUNCTION mar_index.full_disk()`)
	if _, err := reviewindex.Load(t.Context(), url, s.dir, false); err == nil ||
		!strings.Contains(err.Error(), "sweep stopped, PostgreSQL SQLSTATE 53100 is not a run failure: write load state (PostgreSQL SQLSTATE 53100") {
		t.Fatalf("disk full must stop the sweep, got %v", err)
	}
}

// A field one end record withheld and another recorded is known, and its
// stale reason does not make two launches of one slot disagree.
func TestMergedEventDropsReasonForFilledField(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Grok)
	prepareRun(t, s, i)
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	_, failed := w.task("GrokReview1", w.iteration(w.event(types.HistoryEventTypeExecutionStarted, 0).Id, 0), "", "", "", "ECS.AmazonECSException")
	w.end(t, s, i, types.ExecutionStatusFailed, failed)
	retry := w.event(types.HistoryEventTypeExecutionRedriven, int64(len(w.events))).Id
	_, done := w.task("GrokReview1", w.iteration(retry, 0), "", "", "", "ECS.AmazonECSException")
	secondEnd := w.end(t, s, i, types.ExecutionStatusFailed, done)
	// The redrive's record withheld the first failure's error name.
	e := stored[recorder.ExecutionEnd](t, s, secondEnd)
	for index, event := range *e.History {
		if event.ID == failed {
			(*e.History)[index].Error = ""
			(*e.History)[index].Unavailable = map[string]string{"error": "withheld"}
		}
	}
	if _, err := recorder.DecodeExecutionEnd(replaceStored(t, s, secondEnd, e), i.RunID, 0, 1); err != nil {
		t.Fatal(err)
	}
	r := runLoad(t, url, s, false)
	hasIssue(t, r, runKey(i.RunID, manifests.ReviewPrefix(i.Providers[0].Provider, i.Providers[0].ReviewerKey(), i.Providers[0].ProviderAttemptID)), "ambiguous_attempt")
	get(t, c, true, `SELECT workflow_error='ECS.AmazonECSException' AND NOT unavailable ? 'workflow_error'
		FROM mar_index.steps WHERE kind='review'`)
}

func TestReviewResultProjectsSealedCaptureFacts(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Codex)
	input := prepareRun(t, s, i)
	work := i.Providers[0]
	providerWith(t, s, i, work, input, true, true, nil)
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	task := taskARN(63)
	call := cloudstage.ReviewRequest{RunID: i.RunID, Bucket: testBucket, Provider: work.Provider, ReviewerID: work.ReviewerKey(), ProviderAttemptID: work.ProviderAttemptID}
	_, done := w.task("CodexReview1", w.iteration(w.event(types.HistoryEventTypeExecutionStarted, 0).Id, 0), task, callDigest(t, s, "review", call), "review", "")
	w.end(t, s, i, types.ExecutionStatusSucceeded, done)
	fullStop(t, s, task, w.arn())
	runLoad(t, url, s, false)
	facts := func() [3]string {
		var data [3]string
		queries := []string{
			"SELECT COALESCE(jsonb_agg(to_jsonb(s)-'sources')::text,'[]') FROM mar_index.steps s WHERE kind='review'",
			"SELECT COALESCE(jsonb_agg(to_jsonb(s)-'sources' ORDER BY model_key)::text,'[]') FROM mar_index.token_use s",
			"SELECT COALESCE(jsonb_agg(to_jsonb(s)-'sources'-'source_key' ORDER BY kind)::text,'[]') FROM mar_index.timing s WHERE kind IN ('native','manifest')",
		}
		for n, q := range queries {
			if err := c.QueryRow(t.Context(), q).Scan(&data[n]); err != nil {
				t.Fatal(err)
			}
			if data[n] == "[]" {
				t.Fatalf("fixture projected no facts for %q", q)
			}
		}
		return data
	}
	before := facts()
	resultKey := runKey(i.RunID, manifests.ReviewResultPath(work.Provider, work.ReviewerKey(), work.ProviderAttemptID))
	result, err := manifests.DecodeReviewResult(storedBytes(t, s, resultKey))
	if err != nil {
		t.Fatal(err)
	}
	identity := agentoutput.Invocation{ECS: task}
	var sealed agentoutput.SealedPart
	spool := agentoutput.NewSpool(identity, false, func(p agentoutput.SealedPart) { sealed = p })
	noise := bytes.Repeat([]byte("a"), agentoutput.SealBytes)
	spool.Add(agentoutput.ScreenedRecord{Stream: "stdout", Invocation: 1, Data: noise})
	partBody, partInfo, err := agentoutput.EncodeSealedPart(sealed)
	if err != nil {
		t.Fatal(err)
	}
	final, kept, lost := spool.Finish()
	finalBody, _, err := agentoutput.EncodeSealedPart(final)
	if err != nil {
		t.Fatal(err)
	}
	partKey := runKey(i.RunID, manifests.ReviewPrefix(work.Provider, work.ReviewerKey(), work.ProviderAttemptID)+"/output/000001.gz")
	put(t, s, partKey, partBody)
	if err := os.Remove(s.path(resultKey)); err != nil {
		t.Fatal(err)
	}
	r := runLoad(t, url, s, true)
	hasIssue(t, r, partKey, "sealed_capture_without_result")
	result.Capture.Identity = identity
	result.Capture.Parts = []agentoutput.PartInfo{partInfo}
	result.Capture.FinalPart = finalBody
	result.Capture.RetainedBytes, result.Capture.DiscardedBytes = kept, lost
	body, err := manifests.EncodeReviewResult(result)
	if err != nil {
		t.Fatal(err)
	}
	put(t, s, resultKey, body)

	replaceCallback(t, s, i.RunID, task, callDigest(t, s, "review", call))
	r = runLoad(t, url, s, true)
	for _, issue := range r.Issues {
		if strings.HasPrefix(issue.Key, resultKey+"/") {
			t.Errorf("inline result was probed as a directory: %+v", issue)
		}
	}
	if got := facts(); got != before {
		t.Fatalf("new facts=%s\noriginal facts=%s", got, before)
	}
	extra := sealed
	extra.Sequence = 2
	extraBody, _, err := agentoutput.EncodeSealedPart(extra)
	if err != nil {
		t.Fatal(err)
	}
	extraKey := runKey(i.RunID, manifests.ReviewPrefix(work.Provider, work.ReviewerKey(), work.ProviderAttemptID)+"/output/000002.gz")
	put(t, s, extraKey, extraBody)
	r = runLoad(t, url, s, true)
	hasIssue(t, r, extraKey, "sealed_capture_without_verified_inventory")
	if err := os.WriteFile(s.path(resultKey), []byte("corrupt gzip"), 0o600); err != nil {
		t.Fatal(err)
	}
	r = runLoad(t, url, s, true)
	hasIssue(t, r, partKey, "sealed_capture_without_verified_inventory")
	hasIssue(t, r, extraKey, "sealed_capture_without_verified_inventory")
}

func TestV2AdmissionChecksInputAndPreparedRun(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	type fixture struct{ name, run, key, outcome string }
	var fixtures []fixture
	for _, name := range []string{"accepted", "duplicate_head", "other run", "automatic", "repository", "head", "base"} {
		i := start(t, s, "configured", reviewer.Grok)
		prepareRun(t, s, i)
		prepared, err := stage.LoadPreparedRun(t.Context(), s, testBucket, i.RunID)
		if err != nil {
			t.Fatal(err)
		}
		m := prepared.Manifest
		m.Repository.ID = i.Settings.RepositoryID
		m.BaseCommit = strings.Repeat("b", 40)
		prepareKey := runKey(i.RunID, artifacts.PrepareResultPath)
		reader, err := gzip.NewReader(bytes.NewReader(storedBytes(t, s, prepareKey)))
		if err != nil {
			t.Fatal(err)
		}
		var envelope struct{ Diff []byte }
		if err := json.NewDecoder(reader).Decode(&envelope); err != nil {
			t.Fatal(err)
		}
		if err := reader.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(s.path(prepareKey), testevidence.Preparation(t, encode(t, m), envelope.Diff), 0600); err != nil {
			t.Fatal(err)
		}
		path := runKey(i.RunID, cloudstage.AdmissionPath)
		_, sum := artifacts.HashBytes(storedBytes(t, s, runKey(i.RunID, cloudstage.StoredInputPath)))
		h := cloudstage.AdmissionHandoff{
			Schema: cloudstage.AdmissionSchema, RepositoryID: m.Repository.ID, InputSHA256: sum,
			Admission: reviewprogress.Admission{RunID: i.RunID, Automatic: i.Automatic, Ordinal: 1, Head: m.HeadCommit, Base: m.BaseCommit},
		}
		outcome := ""
		switch name {
		case "accepted":
			outcome = name
		case "duplicate_head":
			h.Admission.Ordinal, h.Admission.Rejection, outcome = 0, name, name
		case "other run":
			h.Admission.RunID = "differentrun0001"
		case "automatic":
			h.Admission.Automatic = !i.Automatic
		case "repository":
			h.RepositoryID++
		case "head":
			h.Admission.Head = strings.Repeat("c", 40)
		case "base":
			h.Admission.Base = strings.Repeat("d", 40)
		}
		put(t, s, path, encode(t, h))
		fixtures = append(fixtures, fixture{name, i.RunID, path, outcome})
	}
	report := runLoad(t, url, s, false)
	for _, tc := range fixtures {
		t.Run(tc.name, func(t *testing.T) {
			if tc.outcome != "" {
				get(t, c, tc.outcome, `SELECT admission_outcome FROM mar_index.executions WHERE run_id=$1 AND generation=0`, tc.run)
				return
			}
			hasIssue(t, report, tc.key, "invalid_record")
			get(t, c, true, `SELECT admission_outcome IS NULL AND unavailable->>'admission_outcome'='invalid_record'
				FROM mar_index.executions WHERE run_id=$1 AND generation=0`, tc.run)
		})
	}
}

func TestDeploymentObjectRequiresSupportedValidContent(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	type fixture struct{ run, key, reason string }
	var fixtures []fixture
	for _, reason := range []string{"", "unknown_version", "invalid_record", "hash_mismatch"} {
		i := start(t, s, "real", reviewer.Grok)
		key, _ := deployment.Key(*i.Deployment)
		snap := stored[deployment.Snapshot](t, s, key)
		snap.ImageRepository += "-fixture-" + reason
		switch reason {
		case "unknown_version":
			snap.SchemaVersion++
		case "invalid_record":
			snap.Images["trusted"] = "invalid"
		}
		raw := encode(t, snap)
		size, hash := artifacts.HashBytes(raw)
		i.Deployment = &manifests.FixedObjectIdentity{SizeBytes: size, SHA256: hash}
		key, _ = deployment.Key(*i.Deployment)
		if reason == "hash_mismatch" {
			raw = bytes.Replace(raw, []byte("example.invalid"), []byte("example.changed"), 1)
		}
		put(t, s, key, raw)
		replaceStored(t, s, runKey(i.RunID, cloudstage.StoredInputPath), i)
		fixtures = append(fixtures, fixture{i.RunID, key, reason})
	}
	report := runLoad(t, url, s, false)
	for _, tc := range fixtures {
		if tc.reason == "" {
			get(t, c, true, `SELECT deployment_sha256 IS NOT NULL FROM mar_index.executions WHERE run_id=$1`, tc.run)
			continue
		}
		hasIssue(t, report, tc.key, tc.reason)
		get(t, c, tc.reason, `SELECT unavailable->>'deployment_sha256' FROM mar_index.executions WHERE run_id=$1`, tc.run)
	}
}

func TestReviewResultLinksVerifiedLaunchEvidence(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	type fixture struct{ run, key, reason string }
	var fixtures []fixture
	for _, reason := range []string{"", "invalid_record", "unknown_version", "hash_mismatch"} {
		i := start(t, s, "real", reviewer.Grok)
		prepared := prepareRun(t, s, i)
		p := i.Providers[0]
		w := workflow{machine: "ReviewMachine", run: i.RunID}
		const code = "ECS.AmazonECSException"
		first := w.event(types.HistoryEventTypeExecutionStarted, 0).Id
		_, done := w.task("GrokReview1", w.iteration(first, 0), "", "", "", code)
		w.end(t, s, i, types.ExecutionStatusFailed, done)
		evidence := manifests.ProviderLaunchEvidence{SchemaVersion: manifests.LaunchEvidenceSchema, RunID: i.RunID,
			Provider: p.Provider, ProviderAttemptID: p.ProviderAttemptID, RecordedAt: origin.Format(time.RFC3339),
			ExecutionARN: w.arn(), Error: code, OriginalRequestID: "request", ExpectedCluster: clusterARN,
			ExpectedTaskDefinition: "task-definition", ExpectedExecutionRole: "role", ExpectedImage: "image", RetryReason: "failure",
			Failures: []manifests.ProviderLaunchFailure{{Reason: "synthetic"}},
			ECRProbe: manifests.ProviderLaunchECRProbe{At: origin.Format(time.RFC3339), Identity: "image", RequestID: "probe", Status: "not_found"}}
		switch reason {
		case "invalid_record":
			evidence.RunID = "differentrun0001"
		case "unknown_version":
			evidence.SchemaVersion = "provider-launch-evidence.unknown"
		}
		folder := manifests.ReviewPrefix(p.Provider, p.ReviewerKey(), p.ProviderAttemptID)
		rel := folder + "/evidence/launch/0.json"
		key := runKey(i.RunID, rel)
		raw := encode(t, evidence)
		size, hash := artifacts.HashBytes(raw)
		if reason == "hash_mismatch" {
			raw = bytes.Replace(raw, []byte("synthetic"), []byte("different"), 1)
		}
		put(t, s, key, raw)
		m := stage.NewProviderManifest(i.RunID, p.Provider, p.ProviderAttemptID, "model", "high", prepared.SHA256, prepared.Size, origin)
		m.ReviewerID, m.Outcome, m.Classification, m.RecordedBy = p.ReviewerID, "failed", "launch_failed", "orchestration"
		m.CompletedAt, m.CheckoutIntegrity = origin.Format(time.RFC3339), "unknown"
		m.LaunchEvidence = &manifests.LinkedObject{Path: rel, SizeBytes: size, SHA256: hash}
		result, err := manifests.EncodeReviewResult(manifests.ReviewResult{Manifest: m, Measurements: telemetry.UnstartedMeasurements()})
		if err != nil {
			t.Fatal(err)
		}
		put(t, s, runKey(i.RunID, folder+"/"+manifests.ReviewResultFile), result)
		fixtures = append(fixtures, fixture{i.RunID, key, reason})
	}
	report := runLoad(t, url, s, false)
	for _, tc := range fixtures {
		if tc.reason == "" {
			get(t, c, true, `SELECT launch_ordinal=0 AND workflow_error='ECS.AmazonECSException' AND outcome='failed'
				AND sources @> jsonb_build_array(jsonb_build_object('key', $2::text))
				FROM mar_index.steps WHERE run_id=$1 AND kind='review'`, tc.run, tc.key)
			continue
		}
		hasIssue(t, report, tc.key, tc.reason)
	}
}
