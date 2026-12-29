package reviewindex_test

import (
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/recorder"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

func TestNormalizeECSRetryAttribution(t *testing.T) {
	for _, tc := range []struct {
		name            string
		failure         string
		firstTask       string
		resultTask      string
		callback        string
		launchFailure   bool
		exhausted       bool
		redrive         bool
		truncated       bool
		reuseReviewTask bool
		conflictingARN  string
		submissionPath  string
		wantBinding     bool
		wantFailedSpan  bool
	}{
		{name: "pre-start retry succeeds", resultTask: taskARN(21), wantBinding: true, wantFailedSpan: true},
		{name: "two submitted tasks stay ambiguous", firstTask: taskARN(20)},
		{name: "result task ARN conflicts with the retry", resultTask: taskARN(22)},
		{name: "exhausted retries stay ambiguous", launchFailure: true, exhausted: true},
		{name: "task-bearing launch evidence keeps the slot ambiguous", launchFailure: true},
		{name: "pre-start failure in a different redrive stays eligible", redrive: true},
		{name: "Catch result stays ambiguous after a submitted failure", failure: "AmazonECS.Unknown", firstTask: taskARN(20), launchFailure: true, exhausted: true},
		{name: "truncated retry submission cannot match the Review task", truncated: true, resultTask: taskARN(10)},
		{name: "invalid callback cannot bind an earlier result without a task ARN", failure: "AmazonECS.Unknown", callback: "other run"},
		{name: "invalid callback cannot bind with matching task ARNs", callback: "other run", resultTask: taskARN(21)},
		{name: "callback cannot supply the Review task ARN after a truncated submission", truncated: true, resultTask: taskARN(10), callback: "review task"},
		{name: "task ARN reported by two schedules across redrives", reuseReviewTask: true, resultTask: taskARN(21)},
		{name: "result without a task ARN stays ambiguous"},
		{name: "conflicting submission ARN first", resultTask: taskARN(21), conflictingARN: "first"},
		{name: "conflicting submission ARN last", resultTask: taskARN(21), conflictingARN: "last"},
		{name: "success descends from the earlier of two submissions", resultTask: taskARN(21), submissionPath: "earlier"},
		{name: "success descends from the later of two submissions", resultTask: taskARN(21), submissionPath: "later"},
		{name: "success bypasses its only submission", resultTask: taskARN(21), submissionPath: "bypassed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url, c := database(t)
			s := fixtureStore{t.TempDir()}
			i := start(t, s, "deployed", reviewer.Codex)
			m := prepareRun(t, s, i)
			work := i.Providers[0]
			provider(t, s, i, work, m, true)
			folder := manifests.NormalizePrefix(work.ReviewerKey(), i.ConsolidationAttemptID)
			key := runKey(i.RunID, manifests.NormalizeResultPath(work.ReviewerKey(), i.ConsolidationAttemptID))
			failure := tc.failure
			if failure == "" {
				failure = "ECS.ServerException"
			}

			w := workflow{machine: "ReviewMachine", run: i.RunID}
			branch := w.iteration(w.event(types.HistoryEventTypeExecutionStarted, 0).Id, 0)
			reviewTask := taskARN(10)
			if tc.reuseReviewTask {
				reviewTask = taskARN(21)
			}
			_, reviewed := w.task("CodexReview1", branch, reviewTask, "", "review", "")
			if tc.reuseReviewTask {
				w.end(t, s, i, types.ExecutionStatusAborted, reviewed)
				redrive := w.event(types.HistoryEventTypeExecutionRedriven, int64(len(w.events))).Id
				reviewed = w.iteration(redrive, 0)
			}
			entry := w.entered(types.HistoryEventTypeTaskStateEntered, "Extract", reviewed)
			first, previous := w.scheduleECSRetry(entry, tc.firstTask)
			failed := w.event(types.HistoryEventTypeTaskFailed, previous)
			failed.TaskFailedEventDetails = &types.TaskFailedEventDetails{ResourceType: aws.String("ecs"), Error: aws.String(failure)}

			previous = failed.Id
			if tc.redrive {
				w.end(t, s, i, types.ExecutionStatusAborted, previous)
				redrive := w.event(types.HistoryEventTypeExecutionRedriven, int64(len(w.events))).Id
				previous = w.entered(types.HistoryEventTypeTaskStateEntered, "Extract", w.iteration(redrive, 0))
			}
			task := taskARN(21)
			if tc.exhausted {
				task = ""
			}
			submittedTask := task
			if tc.submissionPath == "earlier" || tc.submissionPath == "later" {
				submittedTask = taskARN(22)
			}
			second, previous := w.scheduleECSRetry(previous, submittedTask)
			switch tc.submissionPath {
			case "earlier", "later":
				sibling := w.event(types.HistoryEventTypeTaskSubmitted, w.events[previous-1].PreviousEventId)
				sibling.TaskSubmittedEventDetails = &types.TaskSubmittedEventDetails{
					ResourceType: aws.String("ecs"), Output: aws.String(fmt.Sprintf(`{"TaskArn":%q}`, task)),
				}
				if tc.submissionPath == "later" {
					previous = sibling.Id
				}
				fullStop(t, s, submittedTask, w.arn())
			case "bypassed":
				previous = w.events[previous-1].PreviousEventId
			}
			if tc.truncated {
				w.events[previous-1].TaskSubmittedEventDetails.OutputDetails = &types.HistoryEventExecutionDataDetails{Truncated: true}
			}
			if tc.launchFailure {
				terminal := w.event(types.HistoryEventTypeTaskFailed, previous)
				terminal.TaskFailedEventDetails = &types.TaskFailedEventDetails{ResourceType: aws.String("ecs"), Error: aws.String(failure)}
				w.end(t, s, i, types.ExecutionStatusFailed, terminal.Id)
				out, err := stage.RecordNormalizationLaunchFailure(t.Context(), s, func() time.Time { return origin }, stage.NormalizationLaunchFailure{
					Bucket: testBucket, ExecutionARN: w.arn(), Error: failure, TaskARN: task,
					Identity: stage.NormalizationIdentity{RunID: i.RunID, Provider: work.Provider, ReviewerID: work.ReviewerID,
						ProviderAttemptID: work.ProviderAttemptID, ConsolidationAttemptID: i.ConsolidationAttemptID},
				})
				if err != nil || !stage.NormalizationCommitted(out) {
					t.Fatalf("record launch failure: %+v, %v", out, err)
				}
			} else {
				terminal := w.event(types.HistoryEventTypeTaskSucceeded, previous)
				request := normalizeFixture(t, s, i, work)
				if tc.resultTask != "" {
					result, err := testevidence.ReadGzip[manifests.NormalizeResult](storedBytes(t, s, key))
					if err != nil {
						t.Fatal(err)
					}
					result.Measurements.Task = &telemetry.TaskTiming{Version: "task-timing.v1", TaskARN: tc.resultTask}
					result.Measurements.TaskUnavailable = ""
					body, err := result.EncodeCommit(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(s.path(key), body, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if tc.callback != "" {
					run, arn := w.run, task
					switch tc.callback {
					case "other run":
						run = "abcdefghijklmnop"
					case "review task":
						arn = reviewTask
					}
					digest := callDigest(t, s, "extract", request)
					terminal.TaskSucceededEventDetails = &types.TaskSucceededEventDetails{ResourceType: aws.String("ecs"),
						Output: aws.String(fmt.Sprintf(`{"task_arn":%q,"run_id":%q,"stage":"extract","committed_result_sha256":%q}`, arn, run, digest))}
				}
				endKey := w.end(t, s, i, types.ExecutionStatusSucceeded, terminal.Id)
				if tc.conflictingARN != "" {
					end := stored[recorder.ExecutionEnd](t, s, endKey)
					submission := slices.IndexFunc(*end.Tasks, func(task recorder.ExecutionTask) bool {
						return task.SubmittedEventID == previous
					})
					if submission < 0 {
						t.Fatal("missing retry task observation")
					}
					conflicting := (*end.Tasks)[submission]
					conflicting.TaskARN = aws.String(taskARN(22))
					if tc.conflictingARN == "last" {
						submission++
					}
					*end.Tasks = slices.Insert(*end.Tasks, submission, conflicting)
					raw := replaceStored(t, s, endKey, end)
					if _, err := recorder.DecodeExecutionEnd(raw, i.RunID, 0, 0); err != nil {
						t.Fatal(err)
					}
					fullStop(t, s, *conflicting.TaskARN, w.arn())
				}
			}
			fullStop(t, s, reviewTask, w.arn())
			if tc.firstTask != "" {
				fullStop(t, s, tc.firstTask, w.arn())
			}
			if task != "" && task != reviewTask {
				fullStop(t, s, task, w.arn())
			}
			report := runLoad(t, url, s, false)
			if tc.wantBinding {
				get(t, c, true, `SELECT schedule_event_id=$1 AND task_arn=$2 AND outcome='success' AND workflow_error IS NULL
					AND sources @> jsonb_build_array(jsonb_build_object('key', $3::text))
					FROM mar_index.steps WHERE step_folder=$4`, second, task, key, folder)
			} else {
				hasIssue(t, report, runKey(i.RunID, folder), "ambiguous_attempt")
				get(t, c, true, `SELECT schedule_event_id IS NULL AND outcome IS NULL
					AND unavailable->>'outcome'='ambiguous_attempt'
					AND NOT sources @> jsonb_build_array(jsonb_build_object('key', $1::text))
					FROM mar_index.steps WHERE step_folder=$2`, key, folder)
			}
			get(t, c, tc.wantFailedSpan, `SELECT EXISTS (SELECT 1 FROM mar_index.timing
				WHERE step_folder=$1 AND timing_key=$2 AND kind=$3 AND elapsed_ms=2000)`, folder, fmt.Sprintf("workflow/%d", first), failure)
		})
	}
}

func TestNormalizeRetryConflictsWithAnotherSchedulesLaunchEvidence(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := start(t, s, "deployed", reviewer.Codex, reviewer.Muse)
	m := prepareRun(t, s, i)
	codex, muse := i.Providers[0], i.Providers[1]
	provider(t, s, i, codex, m, true)
	provider(t, s, i, muse, m, true)
	normalizeFixture(t, s, i, muse)

	task := taskARN(21)
	museKey := runKey(i.RunID, manifests.NormalizeResultPath(muse.ReviewerKey(), i.ConsolidationAttemptID))
	result, err := testevidence.ReadGzip[manifests.NormalizeResult](storedBytes(t, s, museKey))
	if err != nil {
		t.Fatal(err)
	}
	result.Measurements.Task = &telemetry.TaskTiming{Version: "task-timing.v1", TaskARN: task}
	result.Measurements.TaskUnavailable = ""
	body, err := result.EncodeCommit(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path(museKey), body, 0o600); err != nil {
		t.Fatal(err)
	}

	w := workflow{machine: "ReviewMachine", run: i.RunID}
	start := w.event(types.HistoryEventTypeExecutionStarted, 0).Id
	_, reviewed := w.task("CodexReview1", w.iteration(start, 0), taskARN(10), "", "review", "")
	codexSchedule, _ := w.task("Extract", reviewed, "", "", "", "States.TaskFailed")
	out, err := stage.RecordNormalizationLaunchFailure(t.Context(), s, func() time.Time { return origin }, stage.NormalizationLaunchFailure{
		Bucket: testBucket, ExecutionARN: w.arn(), Error: "States.TaskFailed", TaskARN: task,
		Identity: stage.NormalizationIdentity{RunID: i.RunID, Provider: codex.Provider, ReviewerID: codex.ReviewerID,
			ProviderAttemptID: codex.ProviderAttemptID, ConsolidationAttemptID: i.ConsolidationAttemptID},
	})
	if err != nil || !stage.NormalizationCommitted(out) {
		t.Fatalf("record launch failure: %+v, %v", out, err)
	}

	_, reviewed = w.task("MuseReview1", w.iteration(start, 1), taskARN(11), "", "review", "")
	entry := w.entered(types.HistoryEventTypeTaskStateEntered, "Extract", reviewed)
	first, previous := w.scheduleECSRetry(entry, "")
	failed := w.event(types.HistoryEventTypeTaskFailed, previous)
	failed.TaskFailedEventDetails = &types.TaskFailedEventDetails{ResourceType: aws.String("ecs"), Error: aws.String("ECS.ServerException")}
	_, previous = w.scheduleECSRetry(failed.Id, task)
	w.end(t, s, i, types.ExecutionStatusSucceeded, w.event(types.HistoryEventTypeTaskSucceeded, previous).Id)
	for _, arn := range []string{taskARN(10), taskARN(11), task} {
		fullStop(t, s, arn, w.arn())
	}

	report := runLoad(t, url, s, false)
	get(t, c, true, `SELECT schedule_event_id=$1 AND task_arn=$2 AND classification='launch_failed'
		AND sources @> jsonb_build_array(jsonb_build_object('key', $3::text))
		FROM mar_index.steps WHERE kind='normalize' AND reviewer_id=$4`,
		codexSchedule, task, runKey(i.RunID, out.ManifestPath), codex.ReviewerKey())
	hasIssue(t, report, runKey(i.RunID, manifests.NormalizePrefix(muse.ReviewerKey(), i.ConsolidationAttemptID)), "ambiguous_attempt")
	get(t, c, true, `SELECT schedule_event_id IS NULL AND unavailable->>'outcome'='ambiguous_attempt'
		AND NOT sources @> jsonb_build_array(jsonb_build_object('key', $1::text))
		FROM mar_index.steps WHERE kind='normalize' AND reviewer_id=$2`, museKey, muse.ReviewerKey())
	get(t, c, 0, `SELECT count(*) FROM mar_index.timing WHERE timing_key=$1`, fmt.Sprintf("workflow/%d", first))
}

func TestConsolidateECSRetryMatchesTaskTiming(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	i := completeRun(t, s)
	task := taskARN(30)
	key := runKey(i.RunID, manifests.ConsolidateResultPath(i.ConsolidationAttemptID))
	result, err := testevidence.ReadGzip[manifests.ConsolidateResult](storedBytes(t, s, key))
	if err != nil {
		t.Fatal(err)
	}
	result.Measurements.Task = &telemetry.TaskTiming{Version: "task-timing.v1", TaskARN: task}
	result.Measurements.TaskUnavailable = ""
	body, err := result.EncodeCommit(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path(key), body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.path(recorder.ExecutionEndKey(i.RunID, 0, 0))); err != nil {
		t.Fatal(err)
	}

	w := workflow{machine: "ReviewMachine", run: i.RunID}
	start := w.event(types.HistoryEventTypeExecutionStarted, 0).Id
	_, reviewed := w.task("CodexReview1", w.iteration(start, 0), taskARN(10), "", "review", "")
	w.task("Extract", reviewed, taskARN(20), "", "extract", "")
	_, reviewed = w.task("MuseReview1", w.iteration(start, 1), taskARN(11), "", "review", "")
	_, normalized := w.task("Extract", reviewed, taskARN(21), "", "extract", "")
	entry := w.entered(types.HistoryEventTypeTaskStateEntered, "Normalize", normalized)
	first, previous := w.scheduleECSRetry(entry, "")
	failed := w.event(types.HistoryEventTypeTaskFailed, previous)
	failed.TaskFailedEventDetails = &types.TaskFailedEventDetails{ResourceType: aws.String("ecs"), Error: aws.String("ECS.ServerException")}
	second, previous := w.scheduleECSRetry(failed.Id, task)
	w.end(t, s, i, types.ExecutionStatusSucceeded, w.event(types.HistoryEventTypeTaskSucceeded, previous).Id)

	runLoad(t, url, s, false)
	get(t, c, true, `SELECT schedule_event_id=$1 AND task_arn=$2 AND outcome='success'
		AND sources @> jsonb_build_array(jsonb_build_object('key', $3::text))
		FROM mar_index.steps WHERE kind='consolidate'`, second, task, key)
	get(t, c, "ECS.ServerException", `SELECT kind FROM mar_index.timing WHERE timing_key=$1`, fmt.Sprintf("workflow/%d", first))
}

// Step Functions retries within the same state entry after a terminal error.
func (w *workflow) scheduleECSRetry(previous int64, task string) (int64, int64) {
	schedule := w.event(types.HistoryEventTypeTaskScheduled, previous).Id
	started := w.event(types.HistoryEventTypeTaskStarted, schedule).Id
	if task == "" {
		return schedule, started
	}
	submitted := w.event(types.HistoryEventTypeTaskSubmitted, started)
	submitted.TaskSubmittedEventDetails = &types.TaskSubmittedEventDetails{
		ResourceType: aws.String("ecs"), Output: aws.String(fmt.Sprintf(`{"TaskArn":%q}`, task)),
	}
	return schedule, submitted.Id
}
