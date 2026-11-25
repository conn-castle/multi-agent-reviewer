package reviewindex_test

import (
	"bytes"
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
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/recorder"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewindex"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/taskproof"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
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

func writeReceipt(t *testing.T, s fixtureStore, task, execution, code string) {
	t.Helper()
	receipt := taskproof.Stopped{Version: "ecs-stopped.v1", Cluster: clusterARN, Task: task, Group: execution,
		Definition: testAWS + "ecs" + testRegion + "task-definition/model:1", StopCode: code, StoppedAt: origin.Add(3 * time.Second)}
	body, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	put(t, s, taskproof.Key(task), body)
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
	m := prepareRun(t, s, i, true)
	p := i.Providers[0]
	provider(t, s, i, p, m, false)
	normalizeFixture(t, s, i, p)
	r := runLoad(t, url, s, false)
	if len(r.Issues) != 1 || r.Issues[0].Key != recorder.ExecutionEndKey(i.RunID, 0, 0) || r.Issues[0].Reason != "missing_object" {
		t.Fatalf("expected only pending end evidence: %v", r.Issues)
	}
	get(t, c, 0, `SELECT count(*) FROM mar_index.steps`)
}

func TestOmittedFactsStayUnknownOrUseMeasuredBounds(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Grok)
	m := prepareRun(t, s, i, true)
	p := i.Providers[0]
	provider(t, s, i, p, m, false)
	input := runKey(i.RunID, cloudstage.StoredInputPath)
	iRaw := stored[map[string]json.RawMessage](t, s, input)
	delete(iRaw, "automatic")
	replaceStored(t, s, input, iRaw)
	rel := manifests.ProviderAttemptPath(p.Provider, p.ProviderAttemptID)
	key := runKey(i.RunID, rel)
	a := stored[map[string]json.RawMessage](t, s, key)
	delete(a, "elapsed_ms")
	a["completed_at"] = encode(t, origin.Add(1501*time.Millisecond))
	a["execution_evidence"] = encode(t, map[string]string{"path": strings.TrimSuffix(rel, "manifest.json") + "evidence/native/index.json", "gap": "capture did not finish"})
	replaceStored(t, s, key, a)
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	call := cloudstage.ReviewRequest{RunID: i.RunID, Bucket: testBucket, Provider: p.Provider, ReviewerID: p.ReviewerKey(), ProviderAttemptID: p.ProviderAttemptID}
	_, done := w.task("GrokReview1", w.iteration(w.event(types.HistoryEventTypeExecutionStarted, 0).Id, 0), taskARN(61), callDigest(t, s, "review", call), "review", "")
	w.end(t, s, i, types.ExecutionStatusSucceeded, done)
	fullStop(t, s, taskARN(61), w.arn())

	j := completeRun(t, s)
	historicalFindings(t, s, j)
	warnings := runKey(j.RunID, manifests.ConsolidationWarningsPath(j.ConsolidationAttemptID))
	doc := stored[map[string]json.RawMessage](t, s, warnings)
	var leaves []map[string]json.RawMessage
	if err := json.Unmarshal(doc["warnings"], &leaves); err != nil {
		t.Fatal(err)
	}
	delete(leaves[0], "selected")
	doc["warnings"] = encode(t, leaves)
	size, sum := artifacts.HashBytes(replaceStored(t, s, warnings, doc))
	normKey := runKey(j.RunID, manifests.ConsolidationAttemptPath(j.ConsolidationAttemptID))
	n := stored[manifests.ConsolidationAttempt](t, s, normKey)
	n.Warnings.SizeBytes, n.Warnings.SHA256 = size, sum
	raw, err := stage.EncodeConsolidation(n)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(s.path(normKey), raw, 0600); err != nil {
		t.Fatal(err)
	}
	request := cloudstage.ConsolidateRequest{RunID: j.RunID, Bucket: testBucket, Repository: j.Repository, PullNumber: j.PullNumber,
		ConsolidationAttemptID: j.ConsolidationAttemptID, Providers: j.Providers}
	replaceCallback(t, s, j.RunID, taskARN(30), callDigest(t, s, "normalize", request))

	r := runLoad(t, url, s, false)
	hasIssue(t, r, key, "capture did not finish")
	get(t, c, true, `SELECT automatic IS NULL AND unavailable->>'automatic'='not_recorded_in_layout' FROM mar_index.reviews WHERE run_id=$1`, i.RunID)
	get(t, c, true, `SELECT capture_complete IS NULL AND unavailable->>'capture_complete'='not_recorded_in_layout' FROM mar_index.steps WHERE run_id=$1`, i.RunID)
	get(t, c, 1501, `SELECT elapsed_ms FROM mar_index.timing WHERE run_id=$1 AND kind='manifest'`, i.RunID)
	get(t, c, true, `SELECT selected IS NULL AND unavailable->>'selected'='not_recorded_in_layout' FROM mar_index.warnings WHERE run_id=$1`, j.RunID)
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
	m := prepareRun(t, s, i, true)
	p := i.Providers[0]
	provider(t, s, i, p, m, false)
	aKey := runKey(i.RunID, manifests.ProviderAttemptPath(p.Provider, p.ProviderAttemptID))
	a := stored[map[string]json.RawMessage](t, s, aKey)
	a["container_exit_code"] = encode(t, 17)
	replaceStored(t, s, aKey, a)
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
	raw := replaceStored(t, s, fullKey, full)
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

	writeReceipt(t, s, task, w.arn(), "TaskFailedToStart")
	r = runLoad(t, url, s, false)
	hasIssue(t, r, fullKey, "invalid_record")
	hasIssue(t, r, taskproof.Key(task), "invalid_record")
	get(t, c, 1, `SELECT count(*) FROM mar_index.steps WHERE stop_code IS NULL AND unavailable->>'stop_code'='invalid_record'`)
}

// Whether an attempt's recorded model matches the run's settings is the
// Publish task's publish gate, not a condition for indexing.
func TestRecordedModelOutsideSettingsIsIndexed(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := completeRunMode(t, s, "configured", reviewer.Codex, reviewer.Grok)
	historicalFindings(t, s, i)
	if i.Settings == nil {
		t.Fatal("configured run must store settings")
	}
	normRel := manifests.ConsolidationAttemptPath(i.ConsolidationAttemptID)
	normKey := runKey(i.RunID, normRel)
	n := stored[manifests.ConsolidationAttempt](t, s, normKey)
	n.Model = "unselected-model"
	// Simulate a task that consistently recorded the selection it used,
	// including its retained capture.
	callKey := runKey(i.RunID, manifests.ConsolidationCallLogPath(i.ConsolidationAttemptID))
	calls := stored[[]findings.CallRecord](t, s, callKey)
	ref := calls[0].ExecutionEvidence
	evidenceKey := runKey(i.RunID, ref.Path)
	metadata := stored[reviewer.EvidenceIndex](t, s, evidenceKey)
	metadata.Model = n.Model
	ref.SizeBytes, ref.SHA256 = artifacts.HashBytes(replaceStored(t, s, evidenceKey, metadata))
	n.CallLog.SizeBytes, n.CallLog.SHA256 = artifacts.HashBytes(replaceStored(t, s, callKey, calls))
	raw, err := stage.EncodeConsolidation(n)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(s.path(normKey), raw, 0600); err != nil {
		t.Fatal(err)
	}
	// The callback commits the changed bytes.
	identity := func(rel string) manifests.ObjectIdentity {
		n, h := artifacts.HashBytes(storedBytes(t, s, runKey(i.RunID, rel)))
		return manifests.ObjectIdentity{Path: rel, SizeBytes: n, SHA256: h}
	}
	refs := []manifests.ObjectIdentity{identity("run-manifest.json")}
	for _, p := range i.Providers {
		refs = append(refs, identity(manifests.ProviderAttemptPath(p.Provider, p.ProviderAttemptID)))
	}
	digest, err := cloudstage.CompletionResultDigest(append(refs, identity(normRel)))
	if err != nil {
		t.Fatal(err)
	}
	replaceCallback(t, s, i.RunID, taskARN(30), digest)
	r := runLoad(t, url, s, false)
	if len(r.Issues) != 0 {
		t.Fatalf("recorded model was treated as an issue: %+v", r.Issues)
	}
	get(t, c, 1, `SELECT count(*) FROM mar_index.steps WHERE kind='consolidate' AND requested_model='unselected-model' AND agent=$1`, n.Agent)
	get(t, c, true, `SELECT count(*) > 0 FROM mar_index.warnings`)
}

func TestRecordedCaptureGapsAreCoverageIssues(t *testing.T) {
	url, _ := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Codex)
	m := prepareRun(t, s, i, true)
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
	index := runKey(i.RunID, strings.TrimSuffix(manifests.ProviderAttemptPath(p.Provider, p.ProviderAttemptID), "manifest.json")+"evidence/native/index.json")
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
		m := prepareRun(t, s, i, true)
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
		hasIssue(t, r, runKey(i.RunID, strings.TrimSuffix(manifests.ProviderAttemptPath(p.Provider, p.ProviderAttemptID), "manifest.json")+"evidence/native/index.json"), "invalid_record")
		get(t, c, true, `SELECT capture_gaps IS NULL AND unavailable->>'capture_gaps'='invalid_record'
			AND capture_complete IS NULL AND unavailable->>'capture_complete'='invalid_record'
			FROM mar_index.steps WHERE kind='review' AND run_id=$1`, i.RunID)
	}
}

// A directory where an attempt's evidence index belongs is invalid_record
// for that key; enumeration does not descend into it.
func TestDirectoryAtEvidenceIndexKeyIsInvalid(t *testing.T) {
	url, _ := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Codex)
	m := prepareRun(t, s, i, true)
	p := i.Providers[0]
	providerWith(t, s, i, p, m, true, true, nil)
	index := runKey(i.RunID, strings.TrimSuffix(manifests.ProviderAttemptPath(p.Provider, p.ProviderAttemptID), "manifest.json")+"evidence/native/index.json")
	if err := os.Remove(s.path(index)); err != nil {
		t.Fatal(err)
	}
	// Unreadable, so descending into it would stop the sweep.
	if err := os.Mkdir(s.path(index), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(s.path(index), 0700) })
	hasIssue(t, runLoad(t, url, s, false), index, "invalid_record")
}

// A malformed newest end record is a missing segment: the execution is not
// complete, and its status comes from the last valid end.
func TestMalformedNewestEndLeavesRecordIncomplete(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Grok)
	prepareRun(t, s, i, true)
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	_, done := w.task("Prepare", w.event(types.HistoryEventTypeExecutionStarted, 0).Id, "", "", "", "")
	w.end(t, s, i, types.ExecutionStatusSucceeded, done)
	newest := recorder.ExecutionEndKey(i.RunID, 0, 1)
	put(t, s, newest, []byte("{"))
	r := runLoad(t, url, s, false)
	hasIssue(t, r, newest, "invalid_record")
	get(t, c, true, `SELECT status='SUCCEEDED' AND record_complete=false FROM mar_index.executions`)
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
	prepareRun(t, s, base, true)
	resume := workflow{machine: "ReviewMachine", run: base.RunID, generation: 1}
	resume.end(t, s, recoveryInput(t, base), types.ExecutionStatusSucceeded, resume.event(types.HistoryEventTypeExecutionStarted, 0).Id)
	r := runLoad(t, url, s, false)
	hasIssue(t, r, runKey(base.RunID, cloudstage.RecoveryInputPath(1)), "missing_object")
}

func TestCorruptReceiptExplainsMissingStopFacts(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Grok)
	prepareRun(t, s, i, true)
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	task := taskARN(64)
	_, done := w.task("GrokReview1", w.iteration(w.event(types.HistoryEventTypeExecutionStarted, 0).Id, 0), task, "", "", "States.TaskFailed")
	w.end(t, s, i, types.ExecutionStatusFailed, done)
	put(t, s, taskproof.Key(task), []byte(`{"version":"ecs-stopped.v1"}`))
	r := runLoad(t, url, s, false)
	hasIssue(t, r, taskproof.Key(task), "invalid_record")
	hasIssue(t, r, taskproof.ReportKey(task), "missing_object")
	get(t, c, 1, `SELECT count(*) FROM mar_index.steps WHERE task_arn=$1 AND stop_code IS NULL
		AND unavailable->>'stop_code'='invalid_record' AND unavailable->>'task_definition_arn'='invalid_record'`, task)
}

func TestNormalizationOutputUsesPublishStageLimit(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := completeRun(t, s)
	historicalFindings(t, s, i)
	p := i.Providers[0]
	normalizeRel := manifests.NormalizationAttemptPath(p.ReviewerKey(), i.ConsolidationAttemptID)
	normalizeKey := runKey(i.RunID, normalizeRel)
	outKey := runKey(i.RunID, strings.TrimSuffix(normalizeRel, "manifest.json")+manifests.NormalizationOutputName)
	// Trailing whitespace keeps the document valid while exceeding the limit.
	body := append(storedBytes(t, s, outKey), bytes.Repeat([]byte(" "), findings.OutputLimitBytes)...)
	if err := os.WriteFile(s.path(outKey), body, 0600); err != nil {
		t.Fatal(err)
	}
	size, sum := artifacts.HashBytes(body)
	e := stored[map[string]json.RawMessage](t, s, normalizeKey)
	e["extraction_output"] = encode(t, manifests.RetainedObject{Path: manifests.NormalizationOutputName, SizeBytes: size, SHA256: sum})
	if _, err := manifests.DecodeNormalizationAttempt(replaceStored(t, s, normalizeKey, e)); err != nil {
		t.Fatal(err)
	}
	identity := func(rel string) manifests.ObjectIdentity {
		n, h := artifacts.HashBytes(storedBytes(t, s, runKey(i.RunID, rel)))
		return manifests.ObjectIdentity{Path: rel, SizeBytes: n, SHA256: h}
	}
	digest, err := cloudstage.CompletionResultDigest([]manifests.ObjectIdentity{identity("run-manifest.json"),
		identity(manifests.ProviderAttemptPath(p.Provider, p.ProviderAttemptID)), identity(normalizeRel)})
	if err != nil {
		t.Fatal(err)
	}
	replaceCallback(t, s, i.RunID, taskARN(20), digest)
	r := runLoad(t, url, s, false)
	folder := manifests.NormalizePrefix(p.ReviewerKey(), i.ConsolidationAttemptID)
	issueKey := runKey(i.RunID, folder+"/"+manifests.NormalizationOutputName)
	if !slices.ContainsFunc(r.Issues, func(issue reviewindex.Issue) bool {
		return issue.Key == issueKey && issue.SourceKey == outKey && issue.Reason == "invalid_record"
	}) {
		t.Fatalf("missing Normalize issue for %s (source %s): %+v", issueKey, outKey, r.Issues)
	}
	get(t, c, 0, `SELECT count(*) FROM mar_index.findings WHERE step_folder=$1`, folder)
	get(t, c, 2, `SELECT count(*) FROM mar_index.findings`)
}

func TestLaterEndFillsEarlierEventFacts(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Grok)
	prepareRun(t, s, i, true)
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

func TestSkippedNormalizationAfterProviderFailureIsNotMissing(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Grok)
	m := prepareRun(t, s, i, true)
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
	normalizeKey := runKey(i.RunID, manifests.NormalizationAttemptPath(p.ReviewerKey(), i.ConsolidationAttemptID))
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
		prepareRun(t, s, prepared, false)
		p := i.Providers[0]
		providerWith(t, s, i, p, stage.LoadedRun{}, false, false, nil)
		w := workflow{machine: "ReviewMachine", run: i.RunID}
		task := taskARN(71)
		_, done := w.task("GrokReview1", w.iteration(w.event(types.HistoryEventTypeExecutionStarted, 0).Id, 0), task, "", "", "States.TaskFailed")
		w.end(t, s, i, types.ExecutionStatusFailed, done)
		fullStop(t, s, task, w.arn())
		r := runLoad(t, url, s, false)
		key := runKey(i.RunID, manifests.ProviderAttemptPath(p.Provider, p.ProviderAttemptID))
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
	prepareRun(t, s, i, true)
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
	hasIssue(t, r, runKey(i.RunID, strings.TrimSuffix(manifests.ProviderAttemptPath(i.Providers[0].Provider, i.Providers[0].ProviderAttemptID), "/manifest.json")), "ambiguous_attempt")
	get(t, c, true, `SELECT workflow_error='ECS.AmazonECSException' AND NOT unavailable ? 'workflow_error'
		FROM mar_index.steps WHERE kind='review'`)
}

func TestReviewResultProjectsSameFactsAsHistoricalReview(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "real", reviewer.Codex)
	input := prepareRun(t, s, i, true)
	work := i.Providers[0]
	providerWith(t, s, i, work, input, true, true, nil)
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	task := taskARN(63)
	_, done := w.task("CodexReview1", w.iteration(w.event(types.HistoryEventTypeExecutionStarted, 0).Id, 0), task, "", "review", "")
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
				t.Fatalf("historical fixture projected no facts for %q", q)
			}
		}
		return data
	}
	oldFacts := facts()
	oldPath := manifests.ProviderAttemptPath(work.Provider, work.ProviderAttemptID)
	oldKey := runKey(i.RunID, oldPath)
	m := stored[manifests.ProviderAttempt](t, s, oldKey)
	evidence := stored[reviewer.EvidenceIndex](t, s, runKey(i.RunID, m.ExecutionEvidence.Path))
	native := storedBytes(t, s, runKey(i.RunID, manifests.ProviderOutputPath(work.Provider, work.ProviderAttemptID)))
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
	for _, file := range []string{oldKey, runKey(i.RunID, m.ExecutionEvidence.Path), runKey(i.RunID, manifests.ProviderOutputPath(work.Provider, work.ProviderAttemptID))} {
		if err := os.Remove(s.path(file)); err != nil {
			t.Fatal(err)
		}
	}
	r := runLoad(t, url, s, true)
	hasIssue(t, r, partKey, "sealed_capture_without_result")
	m.NativeOutput.Path = ""
	result := manifests.ReviewResult{
		Manifest: m, NativeOutput: native, Measurements: telemetry.UnstartedMeasurements(),
		Capture: &reviewer.SealedEvidence{Metadata: evidence, Identity: identity, Parts: []agentoutput.PartInfo{partInfo}, FinalPart: finalBody, RetainedBytes: kept, DiscardedBytes: lost},
	}
	body, err := manifests.EncodeReviewResult(result)
	if err != nil {
		t.Fatal(err)
	}
	resultKey := runKey(i.RunID, manifests.ReviewResultPath(work.Provider, work.ReviewerKey(), work.ProviderAttemptID))
	put(t, s, resultKey, body)
	r = runLoad(t, url, s, true)
	for _, issue := range r.Issues {
		if strings.HasPrefix(issue.Key, resultKey+"/") {
			t.Errorf("inline result was probed as a directory: %+v", issue)
		}
	}
	if got := facts(); got != oldFacts {
		t.Fatalf("new facts=%s\nold facts=%s", got, oldFacts)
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
