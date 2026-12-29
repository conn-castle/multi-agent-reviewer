package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	bt "github.com/aws/aws-sdk-go-v2/service/backup/types"
	ct "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	rdsdatatypes "github.com/aws/aws-sdk-go-v2/service/rdsdata/types"
	sfnt "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go"
)

// CloudFormation plans while reviews pause and the backups run. A refused plan
// surfaces during Back up, before any stack changes, and the failure step
// waits for planning to end so it can delete every change set.
func TestPlansAreCheckedWhileTheBackupsRun(t *testing.T) {
	h := newHarness(t)
	h.cloud.slow = true
	h.cloud.planned["MultiAgentReviewer"] = []ct.Change{{ResourceChange: &ct.ResourceChange{Action: ct.ChangeActionRemove, ResourceType: aws.String("AWS::DynamoDB::Table"), LogicalResourceId: aws.String("Settings")}}}
	h.start(t)
	h.through(t, "prepare")
	// Planning does not hold up Pause.
	if out, e := h.updater.Worker(context.Background(), h.input("pause")); e != nil || !out.Done {
		t.Fatalf("pause waited for planning: %+v %v", out, e)
	}
	out, e := h.updater.Worker(context.Background(), h.input("backup"))
	if e != nil || out.Done || len(h.cloud.backupCalls) != 2 {
		t.Fatalf("backups did not start while planning: %+v %v", out, e)
	}
	// CloudFormation sends no event when a plan is ready, so the wait
	// re-checks sooner while one is still being planned.
	if out.Wait != int64(planRecheck/time.Second) {
		t.Fatalf("planning re-check: %+v", out)
	}
	h.cloud.settlePlans()
	_, cause := h.updater.Worker(context.Background(), h.input("backup"))
	if cause == nil || !strings.HasPrefix(cause.Error(), "Update failed: update refused: it would remove data store Settings") {
		t.Fatalf("refusal did not surface during Back up: %v", cause)
	}
	if len(h.cloud.executed()) != 0 || len(h.cloud.changeSets) != 0 {
		t.Fatalf("refused plans were executed or left: %v", h.cloud.calls)
	}
	if out, e := h.fail(cause); e != nil || !out.Done {
		t.Fatal(out, e)
	}
	st := h.state()
	if !st.AdmissionOpen || !strings.HasPrefix(st.Operation.Failure, "Update failed: update refused") || !strings.Contains(st.Operation.Failure, "expire on their own after 7 days") {
		t.Fatalf("refusal during Back up: open=%v %q", st.AdmissionOpen, st.Operation.Failure)
	}
}

func TestFailureBeforeUpdateWaitsForPlanningThenDeletesEveryChangeSet(t *testing.T) {
	h := newHarness(t)
	h.cloud.slow = true
	h.start(t)
	h.through(t, "prepare")
	h.drained = false
	h.clock = h.clock.Add(16 * time.Minute)
	_, cause := h.updater.Worker(context.Background(), h.input("pause"))
	if cause == nil || len(h.cloud.changeSets) != 3 {
		t.Fatalf("expected a failure while CloudFormation still plans: %v %d", cause, len(h.cloud.changeSets))
	}
	out, e := h.fail(cause)
	if e != nil || out.Done || out.Wait != int64(planRecheck/time.Second) {
		t.Fatalf("failure handling did not wait for planning: %+v %v", out, e)
	}
	if st := h.state(); st.Operation.Phase != "running" {
		t.Fatalf("failure recorded before its change sets could be deleted: %+v", st.Operation)
	}
	h.cloud.settlePlans()
	if out, e = h.fail(cause); e != nil || !out.Done || len(h.cloud.changeSets) != 0 {
		t.Fatalf("change sets left after planning ended: %+v %v %d", out, e, len(h.cloud.changeSets))
	}
	if st := h.state(); !st.AdmissionOpen || st.Operation.Phase != "failed" {
		t.Fatalf("failure before Update: %+v", st.Operation)
	}
}

// staleOnce lets another save win the race once, before the save that
// matches when, as when Prepare and Pause save at the same time.
type staleOnce struct {
	*memStore
	when   func(after State) bool
	other  func(*State)
	raced  bool
	stales int
}

func (s *staleOnce) Save(ctx context.Context, before, after State) error {
	if !s.raced && s.when(after) {
		s.raced = true
		st, _ := s.memStore.Read(ctx)
		won := st
		s.other(&won)
		if e := s.memStore.Save(ctx, st, won); e != nil {
			return e
		}
	}
	e := s.memStore.Save(ctx, before, after)
	if e == ErrStale {
		s.stales++
	}
	return e
}

// Prepare runs beside Pause and Back up. When their saves collide, the step
// that lost runs again from the saved state, and neither step's progress is
// lost or repeated.
func TestPrepareBesidePauseKeepsBothStepsProgress(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	race := &staleOnce{memStore: h.store, when: func(after State) bool {
		return after.Operation != nil && len(after.Operation.Changes) == 3
	}, other: func(st *State) { // Pause closes admission meanwhile
		o := st.Operation.clone()
		o.Step = "pause"
		st.Operation, st.AdmissionOpen = &o, false
		st.AdmissionEpoch++
	}}
	h.updater.Store = race
	if out, e := h.updater.Worker(context.Background(), h.input("prepare")); e != nil || !out.Done {
		t.Fatalf("prepare did not survive a concurrent save: %+v %v", out, e)
	}
	st := h.state()
	if race.stales != 1 || st.AdmissionOpen || st.Operation.Step != "pause" || len(st.Operation.Changes) != 3 {
		t.Fatalf("concurrent progress lost: stales=%d %+v", race.stales, st)
	}
	// PR #170 review, round 3: the retry uses the change sets it created.
	if plans := strings.Count(strings.Join(h.cloud.calls, ","), "plan "); plans != 3 {
		t.Fatalf("the retried plan created change sets again: %v", h.cloud.calls)
	}
	h.updater.Store = h.store
	h.through(t, "pause", "backup")
	if _, e := h.updater.Worker(context.Background(), h.input("prepared")); e != nil {
		t.Fatal(e)
	}
	h.through(t, "apply", "check", "resume")
	if st = h.state(); st.Operation.Phase != "complete" || !st.Operation.Prepared {
		t.Fatalf("update with Prepare beside Pause: %+v", st.Operation)
	}
}

// The image job fails while Pause and Back up run beside it: the failure is
// Prepare's, and the message says the backups already started.
func TestImageJobFailureWhileBackingUpNamesPrepareAndTheBackups(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.through(t, "prepare", "pause")
	if _, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil {
		t.Fatal(e)
	}
	st := h.state()
	timedOut := `{"Build":{"BuildStatus":"TIMED_OUT","Phases":[{"PhaseType":"BUILD","PhaseStatus":"TIMED_OUT"}]}}`
	if out, e := h.updater.Worker(context.Background(), StepInput{Operation: st.Operation.ID, Execution: st.Operation.Execution, Step: "fail", Error: &StepError{Error: "States.TaskFailed", Cause: timedOut}}); e != nil || !out.Done {
		t.Fatal(out, e)
	}
	st = h.state()
	if !strings.HasPrefix(st.Operation.Failure, "Prepare failed: the CodeBuild job") || !strings.Contains(st.Operation.Failure, "expire on their own after 7 days") || strings.Contains(st.Operation.Failure, "Nothing was changed") || !st.AdmissionOpen || len(h.cloud.changeSets) != 0 {
		t.Fatalf("image job failure during Back up: open=%v %q", st.AdmissionOpen, st.Operation.Failure)
	}
}

// A database still resuming does not hold up Pause; the count is recorded
// during Back up, and Back up does not finish without it.
func TestReviewCountWaitsForTheDatabaseDuringBackUpNotPause(t *testing.T) {
	h := newHarness(t)
	asleep := true
	count := h.updater.Reviews
	h.updater.Reviews = func(ctx context.Context) (int64, error) {
		if asleep {
			return 0, fmt.Errorf("count: %w", &rdsdatatypes.DatabaseResumingException{Message: aws.String("resuming")})
		}
		return count(ctx)
	}
	h.start(t)
	h.through(t, "prepare")
	if out, e := h.updater.Worker(context.Background(), h.input("pause")); e != nil || !out.Done {
		t.Fatalf("pause waited for the database: %+v %v", out, e)
	}
	if st := h.state(); st.Operation.Reviews != nil || st.AdmissionOpen || st.WritersOpen {
		t.Fatalf("pause: %+v", st)
	}
	if _, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil {
		t.Fatal(e)
	}
	h.cloud.complete()
	if out, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil || out.Done {
		t.Fatalf("backup finished without a review count: %+v %v", out, e)
	}
	if _, e := h.updater.Worker(context.Background(), h.input("apply")); e == nil {
		t.Fatal("apply started without a review count")
	}
	asleep = false
	h.through(t, "backup")
	if st := h.state(); st.Operation.Reviews == nil || *st.Operation.Reviews != 41 {
		t.Fatalf("count not recorded: %+v", st.Operation)
	}
}

// Update requires change sets recorded by Prepare before it changes any stack.
func TestUpdateWithoutPlannedStacksFailsWithoutChangingAnything(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.through(t, "prepare", "pause", "backup")
	st := h.state()
	next := st
	next.Revision++
	o := st.Operation.clone()
	o.Changes = nil
	next.Operation = &o
	if e := h.store.Save(context.Background(), st, next); e != nil {
		t.Fatal(e)
	}
	_, e := h.step("apply")
	if e == nil || !strings.Contains(e.Error(), "Update failed: the stack updates were not planned.") {
		t.Fatalf("update without change sets: %v", e)
	}
	if len(h.cloud.executed()) != 0 || len(h.state().Operation.Changes) != 0 {
		t.Fatalf("update without change sets changed something: %v", h.cloud.calls)
	}
}

// Pause fails the update while Prepare is still creating change sets that it
// has not yet recorded, so the failure step finds none to delete. Prepare then
// waits for CloudFormation to finish creating them and deletes all three.
func TestChangeSetsCreatedAfterTheFailureStepAreDeleted(t *testing.T) {
	settleDelay = time.Millisecond
	t.Cleanup(func() { settleDelay = 5 * time.Second })
	h := newHarness(t)
	h.start(t)
	h.cloud.slow = true
	race := &staleOnce{memStore: h.store, when: func(after State) bool {
		return after.Operation != nil && len(after.Operation.Changes) == 3
	}, other: func(st *State) { // the failure step finished meanwhile
		o := st.Operation.clone()
		o.Phase, o.Step, o.Failure = "failed", "pause", "Pause reviews failed: simulated. Nothing was changed. Reviews were reopened."
		st.Operation = &o
	}}
	h.updater.Store = race
	h.cloud.settleIn = 4 // still being created when Prepare first looks
	_, e := h.updater.Worker(context.Background(), h.input("prepare"))
	if e == nil || !strings.Contains(e.Error(), "the update is failed") {
		t.Fatalf("prepare after the failure: %v", e)
	}
	if len(h.cloud.changeSets) != 0 {
		t.Fatalf("change sets left after the failed update: %d %v", len(h.cloud.changeSets), h.cloud.calls)
	}
}

// PR #170 review, round 3: the wait counts the time CloudFormation takes to
// answer, so status checks that hang still end within settleLimit.
func TestAStalePrepareStopsWaitingAtTheLimit(t *testing.T) {
	settleDelay, settleLimit = time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { settleDelay, settleLimit = 5*time.Second, 5*time.Minute })
	h := newHarness(t)
	h.start(t)
	h.cloud.slow = true
	h.updater.Store = &staleOnce{memStore: h.store, when: func(after State) bool {
		return after.Operation != nil && len(after.Operation.Changes) == 3
	}, other: func(st *State) {
		o := st.Operation.clone()
		o.Phase, o.Step, o.Failure = "failed", "pause", "Pause reviews failed: simulated. Nothing was changed. Reviews were reopened."
		st.Operation = &o
		h.cloud.stall = true
	}}
	done := make(chan error, 1)
	go func() { _, e := h.updater.Worker(context.Background(), h.input("prepare")); done <- e }()
	select {
	case e := <-done:
		if e == nil || !strings.Contains(e.Error(), "the update is failed") {
			t.Fatalf("prepare after the failure: %v", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Prepare kept waiting for change sets past the limit")
	}
}

// Finding 1a: Prepare creates the three change sets but cannot save them.
// The failure step finds them by name, waits while CloudFormation still
// creates them, then deletes all three.
func TestUnsavedChangeSetsAreFoundByNameAndDeletedOnceCreated(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.cloud.slow = true
	h.updater.Store = &failWhen{memStore: h.store, when: func(_, after State) bool {
		return after.Operation != nil && len(after.Operation.Changes) == 3
	}}
	_, cause := h.updater.Worker(context.Background(), h.input("prepare"))
	if cause == nil || len(h.state().Operation.Changes) != 0 || len(h.cloud.changeSets) != 3 {
		t.Fatalf("prepare: %v, %d recorded, %d created", cause, len(h.state().Operation.Changes), len(h.cloud.changeSets))
	}
	h.updater.Store = h.store
	out, e := h.fail(cause)
	if e != nil || out.Done || out.Wait != int64(planRecheck/time.Second) {
		t.Fatalf("failure step did not wait for change sets being created: %+v %v", out, e)
	}
	h.cloud.settlePlans()
	if out, e = h.fail(cause); e != nil || !out.Done {
		t.Fatalf("failure step: %+v %v", out, e)
	}
	if st := h.state(); len(h.cloud.changeSets) != 0 || st.Operation.Phase != "failed" || !st.AdmissionOpen {
		t.Fatalf("change sets left or update not failed: %d %+v", len(h.cloud.changeSets), st.Operation)
	}
}

// Finding 1b: the execution is stopped from outside while CloudFormation still
// creates the recorded change sets, so no workflow is left to wait. The
// Failure function, run by the execution's end event, keeps checking until
// creation finishes, then deletes all three and finishes the update. It does
// the same when the update page found the stopped execution first.
func TestAStoppedExecutionsChangeSetsAreDeletedOnceCreated(t *testing.T) {
	settleDelay = time.Millisecond
	t.Cleanup(func() { settleDelay = 5 * time.Second })
	for _, pageFirst := range []bool{false, true} {
		h := newHarness(t)
		h.start(t)
		h.cloud.slow = true
		if _, e := h.updater.Worker(context.Background(), h.input("prepare")); e != nil {
			t.Fatal(e)
		}
		st := h.state()
		if len(st.Operation.Changes) != 3 || len(h.cloud.changeSets) != 3 {
			t.Fatalf("planning not recorded: %+v", st.Operation.Changes)
		}
		if pageFirst {
			// The update page loads after the execution ended.
			h.sfn.status = sfnt.ExecutionStatusAborted
			h.clock = h.clock.Add(2 * time.Minute)
			if changed, e := h.controller().Launched(context.Background(), st); e != nil || !changed {
				t.Fatalf("page did not record the stopped execution: %v %v", changed, e)
			}
		}
		h.cloud.settleIn = 4 // CloudFormation finishes creating them meanwhile
		if e := h.updater.Interrupted(context.Background(), st.Operation.Execution, "ABORTED"); e != nil {
			t.Fatal(e)
		}
		if st = h.state(); len(h.cloud.changeSets) != 0 || st.Operation.Phase != "failed" || !st.AdmissionOpen {
			t.Fatalf("page first %v: change sets left or update not failed: %d %+v", pageFirst, len(h.cloud.changeSets), st.Operation)
		}
	}
}

// Round 4, finding 1: the update was already finished, by failure handling
// that found no change set, before Prepare's last change sets were created
// and with no Prepare left to delete them. The Failure function waits for
// them, asking Lambda to run it again meanwhile, then deletes them.
func TestTheFailureFunctionDeletesChangeSetsCreatedAfterTheUpdateFinished(t *testing.T) {
	settleDelay = time.Millisecond
	old := interruptedWait
	interruptedWait = 20 * time.Millisecond
	t.Cleanup(func() { settleDelay, interruptedWait = 5*time.Second, old })
	h := newHarness(t)
	h.start(t)
	h.cloud.slow = true
	if _, e := h.updater.Worker(context.Background(), h.input("prepare")); e != nil {
		t.Fatal(e)
	}
	st := h.state()
	next := st
	next.Revision++
	o := st.Operation.clone()
	o.Phase, o.Failure, o.Changes = "failed", "Pause reviews failed: simulated. Nothing was changed. Reviews were reopened.", nil
	next.Operation = &o
	if e := h.store.Save(context.Background(), st, next); e != nil {
		t.Fatal(e)
	}
	if e := h.updater.Interrupted(context.Background(), o.Execution, "FAILED"); !errors.Is(e, errSettling) || len(h.cloud.changeSets) != 3 {
		t.Fatalf("Failure function did not wait: %v, %d change sets", e, len(h.cloud.changeSets))
	}
	h.cloud.settlePlans()
	if e := h.updater.Interrupted(context.Background(), o.Execution, "FAILED"); e != nil || len(h.cloud.changeSets) != 0 {
		t.Fatalf("change sets left: %v, %d", e, len(h.cloud.changeSets))
	}
}

// Round 4, finding 1: the update page finds the execution stopped while
// CloudFormation still creates this attempt's change sets. It records that
// failure handling waits, keeps reviews paused and says why; a later load
// after creation finishes deletes them and finishes the update by the usual
// reopen rule.
func TestThePageDoesNotFinishAStoppedUpdateWhileChangeSetsAreBeingCreated(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.cloud.slow = true
	if _, e := h.updater.Worker(context.Background(), h.input("prepare")); e != nil {
		t.Fatal(e)
	}
	if _, e := h.step("pause"); e != nil {
		t.Fatal(e)
	}
	h.sfn.status = sfnt.ExecutionStatusAborted
	for range 2 {
		h.clock = h.clock.Add(2 * time.Minute)
		if changed, e := h.controller().Launched(context.Background(), h.state()); e != nil || !changed {
			t.Fatalf("page: %v %v", changed, e)
		}
		st := h.state()
		if st.Operation.Phase != "running" || st.AdmissionOpen || st.Operation.Cleanup.IsZero() || len(h.cloud.changeSets) != 3 {
			t.Fatalf("finished while change sets were being created: %d %+v", len(h.cloud.changeSets), st.Operation)
		}
	}
	if body := h.get(t, h.page(nil), "/"); !strings.Contains(body, "waiting for CloudFormation to finish creating") {
		t.Fatal("page does not say the update waits for CloudFormation")
	}
	h.cloud.settlePlans()
	h.clock = h.clock.Add(2 * time.Minute)
	if changed, e := h.controller().Launched(context.Background(), h.state()); e != nil || !changed {
		t.Fatalf("page: %v %v", changed, e)
	}
	// Pause had stopped before comparing the review count, so by the reopen
	// rule reviews stay paused.
	if st := h.state(); st.Operation.Phase != "checks_failed" || st.AdmissionOpen || len(h.cloud.changeSets) != 0 {
		t.Fatalf("not finished once created: %d %+v", len(h.cloud.changeSets), st.Operation)
	}
}

// Round 4, finding 1: a change set whose status cannot be read is not taken
// as created, by the workflow's failure step or by the Failure function, which
// returns an error so that Lambda runs it again.
func TestAnUnreadableChangeSetKeepsFailureHandlingWaiting(t *testing.T) {
	settleDelay = time.Millisecond
	t.Cleanup(func() { settleDelay = 5 * time.Second })
	for _, workflow := range []bool{true, false} {
		h := newHarness(t)
		h.start(t)
		h.through(t, "prepare", "pause")
		unreadable := &smithy.GenericAPIError{Code: "Throttling", Message: "Rate exceeded"}
		h.cloud.describeErr = unreadable
		execution := h.state().Operation.Execution
		if workflow {
			out, e := h.fail(errors.New("Pause reviews failed: simulated"))
			if e != nil || out.Done || out.Wait != int64(planRecheck/time.Second) {
				t.Fatalf("failure step did not wait: %+v %v", out, e)
			}
		} else {
			old := interruptedWait
			interruptedWait = 20 * time.Millisecond
			t.Cleanup(func() { interruptedWait = old })
			e := h.updater.Interrupted(context.Background(), execution, "ABORTED")
			if !errors.Is(e, errSettling) || !strings.Contains(e.Error(), "could not be read: AWS Throttling") {
				t.Fatalf("Failure function did not ask to run again: %v", e)
			}
		}
		if st := h.state(); st.Operation.Phase != "running" || st.AdmissionOpen || len(h.cloud.changeSets) != 3 {
			t.Fatalf("workflow %v: finished with unreadable change sets: %+v", workflow, st.Operation)
		}
		h.cloud.describeErr = nil
		if workflow {
			if out, e := h.fail(errors.New("Pause reviews failed: simulated")); e != nil || !out.Done {
				t.Fatalf("failure step: %+v %v", out, e)
			}
		} else if e := h.updater.Interrupted(context.Background(), execution, "ABORTED"); e != nil {
			t.Fatal(e)
		}
		// The usual rules then apply: a stopped execution's Pause had not
		// compared the review count, so reviews stay paused.
		want := map[bool]string{true: "failed", false: "checks_failed"}[workflow]
		if st := h.state(); st.Operation.Phase != want || st.AdmissionOpen != workflow || len(h.cloud.changeSets) != 0 {
			t.Fatalf("workflow %v: not finished once readable: %d %+v", workflow, len(h.cloud.changeSets), st.Operation)
		}
	}
}

// Round 4, finding 1: CloudFormation never finishes creating a change set.
// Failure handling waits 5 minutes from when it first found one, then
// finishes the update, reopens reviews and names what may remain.
func TestChangeSetsStillBeingCreatedAfterFiveMinutesEndTheWait(t *testing.T) {
	old := interruptedWait
	interruptedWait = 20 * time.Millisecond
	t.Cleanup(func() { interruptedWait = old })
	h := newHarness(t)
	h.start(t)
	h.cloud.slow = true
	if _, e := h.updater.Worker(context.Background(), h.input("prepare")); e != nil {
		t.Fatal(e)
	}
	if _, e := h.step("pause"); e != nil {
		t.Fatal(e)
	}
	cause := errors.New("Pause reviews failed: simulated")
	for _, after := range []time.Duration{0, 4*time.Minute + 59*time.Second} {
		h.clock = h.clock.Add(after)
		if out, e := h.fail(cause); e != nil || out.Done {
			t.Fatalf("after %v: %+v %v", after, out, e)
		}
	}
	h.clock = h.clock.Add(time.Second)
	if out, e := h.fail(cause); e != nil || !out.Done {
		t.Fatalf("at the limit: %+v %v", out, e)
	}
	st := h.state()
	name := changeSetName(st.Operation)
	if st.Operation.Phase != "failed" || !st.AdmissionOpen || !strings.Contains(st.Operation.Failure, "could not confirm within 5 minutes") || !strings.Contains(st.Operation.Failure, "delete change set "+name) {
		t.Fatalf("limit not reported: %+v", st.Operation)
	}
	// The Failure function, run when the execution ends, does not retry.
	if e := h.updater.Interrupted(context.Background(), st.Operation.Execution, "FAILED"); e != nil {
		t.Fatal(e)
	}
}

// Round 5, Part A: the execution is stopped while CloudFormation never
// finishes creating a change set. One run of the Failure function waits out
// the 5-minute bound and finishes the update by the usual rule, naming the
// change set to delete by hand.
func TestOneFailureFunctionRunCoversTheChangeSetBound(t *testing.T) {
	settleDelay = time.Millisecond
	t.Cleanup(func() { settleDelay = 5 * time.Second })
	h := newHarness(t)
	h.start(t)
	h.cloud.slow = true
	if _, e := h.updater.Worker(context.Background(), h.input("prepare")); e != nil {
		t.Fatal(e)
	}
	execution := h.state().Operation.Execution
	h.updater.Now = func() time.Time { // each look at the clock is 10 seconds later
		h.clock = h.clock.Add(10 * time.Second)
		return h.clock
	}
	started := h.clock
	if e := h.updater.Interrupted(context.Background(), execution, "ABORTED"); e != nil {
		t.Fatalf("one run did not cover the bound: %v", e)
	}
	st := h.state()
	if st.Operation.Phase != "failed" || !strings.Contains(st.Operation.Failure, "could not confirm within 5 minutes") || h.clock.Sub(started) > 7*time.Minute {
		t.Fatalf("after %v: %+v", h.clock.Sub(started), st.Operation)
	}
}

// Finding 2: Pause and Back up finish while the image job still runs. The
// Back up branch then waits for the images, ended by the prepared step's
// wake, and fails at the 15-minute limit; failing it stops the job.
func TestImagesStillPreparingAfterBackUpEndTheUpdateAtTheLimit(t *testing.T) {
	h := newHarness(t)
	started := h.clock
	h.start(t)
	if _, e := h.step("prepare"); e != nil { // its image job keeps running
		t.Fatal(e)
	}
	h.through(t, "pause", "backup")
	out, e := h.updater.Worker(context.Background(), h.input("images"))
	if e != nil || out.Done || out.Wait != int64(recheck/time.Second) {
		t.Fatalf("waiting for the image job: %+v %v", out, e)
	}
	h.waitAfter(t, out, "images-token")
	if _, e := h.updater.Worker(context.Background(), h.input("prepared")); e != nil {
		t.Fatal(e)
	}
	if !slices.Equal(h.tasks.sent, []string{"images-token"}) {
		t.Fatalf("the image job's success did not end the wait: %v", h.tasks.sent)
	}
	if out, e = h.updater.Worker(context.Background(), h.input("images")); e != nil || !out.Done {
		t.Fatalf("images after prepared: %+v %v", out, e)
	}

	h = newHarness(t)
	started = h.clock
	h.start(t)
	if _, e := h.step("prepare"); e != nil {
		t.Fatal(e)
	}
	h.through(t, "pause", "backup")
	h.clock = started.Add(14 * time.Minute)
	if out, _ = h.updater.Worker(context.Background(), h.input("images")); out.Wait != 61 {
		t.Fatalf("re-check passes the 15-minute limit: %+v", out)
	}
	h.clock = started.Add(15*time.Minute + time.Second)
	_, cause := h.updater.Worker(context.Background(), h.input("images"))
	if cause == nil || !strings.HasPrefix(cause.Error(), "Prepare failed: The new version's images were still being prepared 15 minutes after the update started.") {
		t.Fatalf("images past the limit: %v", cause)
	}
	if _, e := h.fail(cause); e != nil {
		t.Fatal(e)
	}
	if st := h.state(); st.Operation.Phase != "failed" || !st.AdmissionOpen || len(h.cloud.changeSets) != 0 || !strings.HasPrefix(st.Operation.Failure, "Prepare failed: ") {
		t.Fatalf("update not failed as Prepare with reviews reopened and change sets deleted: %+v %d", st.Operation, len(h.cloud.changeSets))
	}
}

// Finding 3: Back up does not finish while a plan is still being created, so a
// data-store refusal comes during Back up, not in Update.
func TestBackUpFinishesOnlyOnceEveryPlanIsChecked(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.cloud.slow = true
	h.through(t, "prepare", "pause")
	if _, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil {
		t.Fatal(e)
	}
	h.cloud.complete()
	out, e := h.updater.Worker(context.Background(), h.input("backup"))
	if e != nil || out.Done || out.Wait != int64(planRecheck/time.Second) {
		t.Fatalf("backup finished while a plan was being created: %+v %v", out, e)
	}
	h.cloud.settlePlans()
	if out, e = h.updater.Worker(context.Background(), h.input("backup")); e != nil || !out.Done {
		t.Fatalf("backup after planning: %+v %v", out, e)
	}

	h = newHarness(t)
	h.start(t)
	h.cloud.slow = true
	h.cloud.planned[LifecycleStack] = []ct.Change{{ResourceChange: &ct.ResourceChange{Action: ct.ChangeActionRemove, ResourceType: aws.String("AWS::DynamoDB::Table"), LogicalResourceId: aws.String("Control")}}}
	h.through(t, "prepare", "pause")
	if _, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil {
		t.Fatal(e)
	}
	h.cloud.complete()
	if out, e = h.updater.Worker(context.Background(), h.input("backup")); e != nil || out.Done {
		t.Fatalf("backup: %+v %v", out, e)
	}
	h.cloud.settlePlans()
	if _, e = h.updater.Worker(context.Background(), h.input("backup")); e == nil || !strings.HasPrefix(e.Error(), "Update failed: update refused") {
		t.Fatalf("refusal did not come during Back up: %v", e)
	}
}

// PR #170 review: both backups complete before Prepare, which runs beside
// Back up, has recorded any plan. Back up keeps waiting, and a plan that would
// remove a data store is refused during Back up, not in Update.
func TestBackUpWaitsForPrepareToRecordThePlans(t *testing.T) {
	for _, refused := range []bool{false, true} {
		h := newHarness(t)
		h.start(t)
		if refused {
			h.cloud.planned[LifecycleStack] = []ct.Change{{ResourceChange: &ct.ResourceChange{Action: ct.ChangeActionRemove, ResourceType: aws.String("AWS::DynamoDB::Table"), LogicalResourceId: aws.String("Control")}}}
		}
		h.through(t, "pause")
		if _, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil {
			t.Fatal(e)
		}
		h.cloud.complete()
		out, e := h.updater.Worker(context.Background(), h.input("backup"))
		if e != nil || out.Done || out.Wait != int64(planRecheck/time.Second) {
			t.Fatalf("backup finished before any plan was recorded: %+v %v", out, e)
		}
		h.clock = h.clock.Add(15*time.Minute + time.Second)
		if _, e = h.updater.Worker(context.Background(), h.input("backup")); e == nil || !strings.Contains(e.Error(), "Prepare had not yet planned the stack updates 15 minutes after") {
			t.Fatalf("the limit did not name the missing plans: %v", e)
		}
		h.clock = h.clock.Add(-15*time.Minute - time.Second)
		if _, e = h.updater.Worker(context.Background(), h.input("prepare")); e != nil {
			t.Fatal(e)
		}
		out, e = h.updater.Worker(context.Background(), h.input("backup"))
		if refused {
			if e == nil || !strings.HasPrefix(e.Error(), "Update failed: update refused") {
				t.Fatalf("refusal did not come during Back up: %v", e)
			}
		} else if e != nil || !out.Done {
			t.Fatalf("backup after planning: %+v %v", out, e)
		}
	}
}

// PR #170 review: Prepare's failure ends the update while Back up starts the
// first backup. Back up starts no further backup for the failed attempt.
func TestNoBackupStartsAfterTheUpdateFailed(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.through(t, "prepare", "pause")
	h.cloud.onBackup = func() {
		h.cloud.onBackup = nil
		if out, e := h.fail(errors.New("Prepare failed: simulated")); e != nil || !out.Done {
			t.Fatalf("failure step: %+v %v", out, e)
		}
	}
	_, e := h.updater.Worker(context.Background(), h.input("backup"))
	if e == nil || !strings.Contains(e.Error(), "was not started: the update is no longer running") || len(h.cloud.backupCalls) != 1 {
		t.Fatalf("backup after the failure: %v, %d backups started", e, len(h.cloud.backupCalls))
	}
}

// PR #170 review: once Update has finished, the Failure function does not
// wait for change sets. A stack already at the new version keeps the change
// set CloudFormation created without changes and never ran; when the update
// succeeds, or fails in Check, the Failure function deletes it at once, even
// while change set statuses cannot be read.
func TestAFinishedUpdatesNoOpChangeSetIsDeletedWithoutWaiting(t *testing.T) {
	old := interruptedWait
	interruptedWait = 20 * time.Millisecond
	t.Cleanup(func() { interruptedWait = old })
	for _, checkFails := range []bool{false, true} {
		h := newHarness(t)
		assets := h.cloud.find("MarAssets")
		assets.Parameters[0].ParameterValue = aws.String(h.target.BundleID) // nothing to change
		h.start(t)
		h.through(t, "prepare", "pause")
		for _, cs := range h.cloud.changeSets {
			if cs.stack == "MarAssets" {
				t.Fatalf("noop MarAssets change set was not deleted during inspect: %+v", h.cloud.changeSets)
			}
		}
		if len(h.cloud.changeSets) != 2 {
			t.Fatalf("expected 2 non-noop change sets remaining after pause, got %d", len(h.cloud.changeSets))
		}
		h.through(t, "backup", "apply")
		if checkFails {
			h.reviews = 40
			_, cause := h.step("check")
			if out, e := h.fail(cause); e != nil || !out.Done {
				t.Fatalf("failure step: %+v %v", out, e)
			}
		} else {
			h.through(t, "check", "resume")
		}
		st := h.state()
		if want := map[bool]string{false: "complete", true: "checks_failed"}[checkFails]; st.Operation.Phase != want || changeState(st, "MarAssets") != "noop" {
			t.Fatalf("update: %+v", st.Operation)
		}
		h.cloud.describeErr = errors.New("DescribeChangeSet is not needed")
		status := map[bool]string{false: "SUCCEEDED", true: "FAILED"}[checkFails]
		if e := h.updater.Interrupted(context.Background(), st.Operation.Execution, status); e != nil || len(h.cloud.changeSets) != 0 {
			t.Fatalf("check fails %v: %v, change sets left %d", checkFails, e, len(h.cloud.changeSets))
		}
	}
}

// PR #170 review, round 3: while the update is still at Prepare, an error
// that is not the image job's own is not reported as the job failing.
func TestAPrepareStepServiceErrorIsNotBlamedOnTheImageJob(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	in := h.input("fail")
	in.Error = &StepError{Error: "Lambda.ServiceException", Cause: "Lambda is unavailable"}
	if out, e := h.updater.Worker(context.Background(), in); e != nil || !out.Done {
		t.Fatalf("failure step: %+v %v", out, e)
	}
	if failure := h.state().Operation.Failure; strings.Contains(failure, "CodeBuild") || !strings.HasPrefix(failure, "The update failed: Lambda.ServiceException.") {
		t.Fatalf("failure: %q", failure)
	}
}

// PR #170 review: Prepare, Pause and Back up fail inside the Parallel state's
// branches. AWS does not document whether its Catch receives the branch's own
// Error and Cause or States.BranchFailed with them in Cause, so the failure
// step shows the authored text for either shape, and for the image job's
// failure says what the attempt left behind.
func TestTheParallelStatesErrorShowsTheAuthoredReason(t *testing.T) {
	lambda := `{"errorMessage":"Back up failed: the review history (Aurora) backup ended FAILED (AWS Backup job job-0). The installation was not changed; the backups AWS Backup already started expire on their own after 7 days.","errorType":"errorString"}`
	job := `{"Build":{"BuildStatus":"FAILED","Phases":[{"PhaseType":"BUILD","PhaseStatus":"FAILED"}]}}`
	wrap := func(name, cause string) string {
		raw, _ := json.Marshal(map[string]string{"Error": name, "Cause": cause})
		return string(raw)
	}
	encoded := func(s string) string { raw, _ := json.Marshal(s); return string(raw) }
	cases := []struct {
		name string
		in   StepError
		want []string
	}{
		{"branch's own error", StepError{Error: "errorString", Cause: lambda}, []string{"Back up failed: the review history (Aurora) backup ended FAILED (AWS Backup job job-0)."}},
		{"BranchFailed with the error in Cause", StepError{Error: "States.BranchFailed", Cause: wrap("errorString", lambda)}, []string{"Back up failed: the review history (Aurora) backup ended FAILED (AWS Backup job job-0)."}},
		{"BranchFailed with an encoded Cause", StepError{Error: "States.BranchFailed", Cause: encoded(wrap("errorString", lambda))}, []string{"Back up failed: the review history (Aurora) backup ended FAILED (AWS Backup job job-0)."}},
		{"image job's own error", StepError{Error: "States.TaskFailed", Cause: job}, []string{"Prepare failed: the CodeBuild job that prepares the new version's images did not succeed (States.TaskFailed).", "backups AWS Backup already started expire on their own after 7 days"}},
		{"BranchFailed around the image job", StepError{Error: "States.BranchFailed", Cause: wrap("States.TaskFailed", job)}, []string{"Prepare failed: the CodeBuild job that prepares the new version's images did not succeed (States.TaskFailed).", "backups AWS Backup already started expire on their own after 7 days"}},
		// PR #170 review, round 3: a Lambda service error does not say which
		// branch it came from, so it is not blamed on CodeBuild or a step.
		{"a branch's Lambda service error", StepError{Error: "States.BranchFailed", Cause: wrap("Lambda.ServiceException", "Lambda is unavailable")}, []string{"The update failed: Lambda.ServiceException. Open this update's execution in Step Functions for details."}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			h.start(t)
			h.through(t, "prepare", "pause")
			if _, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil {
				t.Fatal(e)
			}
			in := h.input("fail")
			in.Error = &c.in
			if out, e := h.updater.Worker(context.Background(), in); e != nil || !out.Done {
				t.Fatalf("failure step: %+v %v", out, e)
			}
			failure := h.state().Operation.Failure
			for _, w := range c.want {
				if !strings.Contains(failure, w) {
					t.Fatalf("failure %q lacks %q", failure, w)
				}
			}
			if strings.Contains(failure, "States.BranchFailed") {
				t.Fatalf("failure shows the wrapper: %q", failure)
			}
		})
	}
}

// PR #170 review: Pause fails the update before Prepare, slowed by reading
// the release, has planned, so failure handling finds no change set. The owner
// starts the update again before Prepare saves its plans. That Prepare no
// longer owns the update; it deletes its own attempt's change sets once
// CloudFormation has created them, and leaves the new attempt's alone.
func TestAReplacedAttemptsPrepareDeletesItsChangeSets(t *testing.T) {
	settleDelay = time.Millisecond
	t.Cleanup(func() { settleDelay = 5 * time.Second })
	h := newHarness(t)
	h.start(t)
	h.cloud.slow = true
	old := h.state().Operation
	race := &staleOnce{memStore: h.store, when: func(after State) bool {
		return after.Operation != nil && len(after.Operation.Changes) == 3
	}, other: func(st *State) { // failed, and the next attempt started
		o := st.Operation.clone()
		o.Attempt++
		o.Execution = strings.TrimSuffix(o.Execution, "-1") + "-2"
		o.Changes, o.Step = nil, "prepare"
		st.Operation = &o
	}}
	h.updater.Store = race
	h.cloud.settleIn = 4 // still being created when Prepare first looks
	_, e := h.updater.Worker(context.Background(), StepInput{Operation: old.ID, Execution: old.Execution, Step: "prepare"})
	if e == nil || !strings.Contains(e.Error(), "does not own the current update") {
		t.Fatalf("prepare after it was replaced: %v", e)
	}
	if len(h.cloud.changeSets) != 0 {
		t.Fatalf("the replaced attempt's change sets remain: %d %v", len(h.cloud.changeSets), h.cloud.calls)
	}
	// The new attempt plans under its own names, untouched.
	h.updater.Store = h.store
	if _, e := h.updater.Worker(context.Background(), h.input("prepare")); e != nil || len(h.cloud.changeSets) != 3 {
		t.Fatalf("new attempt: %v, %d change sets", e, len(h.cloud.changeSets))
	}
	if _, e := h.updater.Worker(context.Background(), StepInput{Operation: old.ID, Execution: old.Execution, Step: "prepare"}); e == nil || len(h.cloud.changeSets) != 3 {
		t.Fatalf("a stale Prepare deleted the new attempt's change sets: %v, %d", e, len(h.cloud.changeSets))
	}
	// Nor does one from another execution named like the current attempt.
	current := h.state().Operation
	other := strings.Replace(current.Execution, ":MultiAgentReviewerLifecycle:", ":Other:", 1)
	if other == current.Execution {
		t.Fatalf("execution %q not renamed", current.Execution)
	}
	if _, e := h.updater.Worker(context.Background(), StepInput{Operation: current.ID, Execution: other, Step: "prepare"}); e == nil || len(h.cloud.changeSets) != 3 {
		t.Fatalf("another execution deleted the current attempt's change sets: %v, %d", e, len(h.cloud.changeSets))
	}
}

// PR #170 review, round 2: Prepare fails while CloudFormation still creates a
// change set, so failure handling waits with the phase still running. A Back up
// invocation from the stopped branch, whether it starts now or is already
// past its first look, starts no backup.
func TestNoStepContinuesWhileFailureHandlingWaits(t *testing.T) {
	for _, inFlight := range []bool{false, true} {
		h := newHarness(t)
		h.start(t)
		h.cloud.slow = true
		if _, e := h.updater.Worker(context.Background(), h.input("prepare")); e != nil {
			t.Fatal(e)
		}
		h.through(t, "pause")
		failure := func() {
			if out, e := h.fail(errors.New("Prepare failed: simulated")); e != nil || out.Done {
				t.Fatalf("failure step did not wait for the change sets: %+v %v", out, e)
			}
		}
		if inFlight {
			history := h.updater.History
			h.updater.History = func(ctx context.Context) (string, error) {
				failure() // between Back up's first look and its launches
				return history(ctx)
			}
		} else {
			failure()
		}
		_, e := h.updater.Worker(context.Background(), h.input("backup"))
		if e == nil || len(h.cloud.backupCalls) != 0 {
			t.Fatalf("in flight %v: a backup started while failure handling waited: %v, %d", inFlight, e, len(h.cloud.backupCalls))
		}
	}
}

// PR #170 review, round 2: an Update failure waited for its change sets
// (Cleanup) and ended in checks_failed. Running the checks again is a new
// attempt with no change set to wait for: its steps run and the page shows
// the current step, not the earlier wait.
func TestRunningChecksAgainClearsTheEarlierChangeSetWait(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.through(t, "prepare", "pause", "backup", "apply")
	st := h.state()
	next := st
	next.Revision++
	o := st.Operation.clone()
	o.Phase, o.Step, o.Failure, o.Cleanup = "checks_failed", "check", "Check failed: simulated. Reviews stay paused.", h.clock
	next.Operation = &o
	if e := h.store.Save(context.Background(), st, next); e != nil {
		t.Fatal(e)
	}
	if e := h.controller().RetryChecks(context.Background(), 1, h.state().Revision); e != nil {
		t.Fatal(e)
	}
	if body := h.get(t, h.page(nil), "/"); strings.Contains(body, "waiting for CloudFormation to finish creating") {
		t.Fatal("the retried checks show the earlier change-set wait")
	}
	h.through(t, "check", "resume")
	if st := h.state(); st.Operation.Phase != "complete" || !st.AdmissionOpen {
		t.Fatalf("checks run again did not finish: %+v", st.Operation)
	}
}

// Finding 4: no change set runs unless the image job is recorded as done.
func TestNoStackUpdatesWithoutPreparedImages(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	if _, e := h.step("prepare"); e != nil {
		t.Fatal(e)
	}
	h.through(t, "pause", "backup")
	_, e := h.updater.Worker(context.Background(), h.input("apply"))
	if e == nil || !strings.HasPrefix(e.Error(), "Update failed: the new version's images were not recorded as prepared, so no stack was updated.") {
		t.Fatalf("update without prepared images: %v", e)
	}
	if len(h.cloud.executed()) != 0 || started(h.state().Operation) {
		t.Fatalf("a stack update started: %v", h.cloud.calls)
	}
}

// Finding 5: AWS Backup runs one backup of a resource at a time. A job that
// meets an earlier attempt's still-running backup fails with AWS Backup's
// documented reason, or waits to start; either way the page says what
// happened and when to start again.
func TestBackupBehindAnEarlierAttemptsBackupSaysWhenToRetry(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.through(t, "prepare", "pause")
	if _, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil {
		t.Fatal(e)
	}
	for id := range h.cloud.jobs {
		h.cloud.jobs[id] = bt.BackupJobStateFailed
	}
	h.cloud.jobMessage = "Backup job failed because there was a running job for the same resource."
	_, e := h.updater.Worker(context.Background(), h.input("backup"))
	if e == nil || !strings.Contains(e.Error(), "AWS Backup runs one backup of a resource at a time") || !strings.Contains(e.Error(), "Start the update again once that backup finishes") {
		t.Fatalf("conflicting backup: %v", e)
	}

	h = newHarness(t)
	started := h.clock
	h.start(t)
	h.through(t, "prepare", "pause")
	if _, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil {
		t.Fatal(e)
	}
	h.clock = started.Add(30*time.Minute + time.Second) // the jobs never started
	_, e = h.updater.Worker(context.Background(), h.input("backup"))
	if e == nil || !strings.Contains(e.Error(), "The backups were still waiting to start") || !strings.Contains(e.Error(), "30 minutes after backups started") || !strings.Contains(e.Error(), "Start the update again once the earlier backups finish") {
		t.Fatalf("queued backup: %v", e)
	}
}

func TestSlowBackupUsesThirtyMinuteBudgetAndFiveMinuteApplyGrace(t *testing.T) {
	h := newHarness(t)
	started := h.clock
	h.start(t)
	// Keep Aurora resuming across pause, backup start, and backup completion so
	// o.Reviews stays nil when backupsComplete(o) becomes true past waitLimit (15m).
	resuming := true
	origReviews := h.updater.Reviews
	h.updater.Reviews = func(ctx context.Context) (int64, error) {
		if resuming {
			return 0, &rdsdatatypes.DatabaseResumingException{Message: aws.String("resuming")}
		}
		return origReviews(ctx)
	}
	h.through(t, "prepare", "pause")
	h.clock = started.Add(2 * time.Minute)
	if out, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil || out.Done {
		t.Fatalf("backup start: %+v %v", out, e)
	}
	for id := range h.cloud.jobs {
		h.cloud.jobs[id] = bt.BackupJobStateRunning
	}
	// Past 15m waitLimit, still within 30m backupWaitLimit from BackupStarted.
	h.clock = started.Add(20 * time.Minute)
	if out, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil || out.Done {
		t.Fatalf("slow backup aborted at 20m: %+v %v", out, e)
	}
	h.cloud.complete()
	// After backupsComplete at T+20m (past waitLimit=15m), waiting on Aurora resume
	// must use applyDeadline (BackupEnded+5m) so Wait stays recheck (120s), not 1s.
	if out, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil || out.Done || out.Wait != int64(recheck/time.Second) {
		t.Fatalf("post-backup wait dropped below recheck: %+v %v (want Wait=%d)", out, e, int64(recheck/time.Second))
	}
	resuming = false
	h.updater.Reviews = origReviews
	if out, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil || !out.Done {
		t.Fatalf("completed slow backup failed: %+v %v", out, e)
	}
	if _, e := h.updater.Worker(context.Background(), h.input("prepared")); e != nil {
		t.Fatal(e)
	}
	// Within 5m applyStartGrace after BackupEnded (T+20m -> T+25m).
	h.clock = started.Add(24 * time.Minute)
	h.through(t, "apply", "check", "resume")
	if st := h.state(); st.Operation.Phase != "complete" || !st.AdmissionOpen {
		t.Fatalf("slow backup did not complete cleanly: %+v", st.Operation)
	}

	// Past 5m applyStartGrace without starting Apply stops before changing stacks.
	h = newHarness(t)
	started = h.clock
	h.start(t)
	h.through(t, "prepare", "pause")
	h.clock = started.Add(2 * time.Minute)
	_, _ = h.updater.Worker(context.Background(), h.input("backup"))
	h.clock = started.Add(20 * time.Minute)
	h.cloud.complete()
	_, _ = h.updater.Worker(context.Background(), h.input("backup"))
	_, _ = h.updater.Worker(context.Background(), h.input("prepared"))
	h.clock = started.Add(25*time.Minute + time.Second)
	if _, e := h.updater.Worker(context.Background(), h.input("apply")); e == nil || !strings.Contains(e.Error(), "5 minutes after backups finished") {
		t.Fatalf("apply past 5m grace did not fail as expected: %v", e)
	}
}

func TestCheckRunsMigrateAndResumeFailKickReplay(t *testing.T) {
	t.Run("migrate-and-kick-replay-on-resume", func(t *testing.T) {
		h := newHarness(t)
		h.start(t)
		h.through(t, "prepare", "pause", "backup", "apply")
		polls := 0
		kicked := 0
		origReviews := h.updater.Reviews
		checkReviews := 0
		h.updater.Reviews = func(ctx context.Context) (int64, error) {
			checkReviews++
			return origReviews(ctx)
		}
		var reviewsAtMigrate []int
		h.updater.Migrate = func(_ context.Context, _ Binding, o *Operation, save func() error) (bool, error) {
			polls++
			reviewsAtMigrate = append(reviewsAtMigrate, checkReviews)
			if polls == 1 {
				o.MigrationToken = "tok-1"
				o.MigrationTask = "task-1"
				return false, save()
			}
			o.Migrated = true
			return true, save()
		}
		h.updater.KickReplay = func(context.Context) error {
			kicked++
			return nil
		}
		if out, e := h.updater.Worker(context.Background(), h.input("check")); e != nil || out.Done {
			t.Fatalf("first migrate poll: %+v %v", out, e)
		}
		if st := h.state(); st.Operation.MigrationTask != "task-1" || st.Operation.Migrated {
			t.Fatalf("unexpected operation after poll 1: %+v", st.Operation)
		}
		if len(reviewsAtMigrate) != 1 || reviewsAtMigrate[0] != 1 {
			t.Fatalf("wakeHistory did not run before initial migration launch: reviewsAtMigrate=%v", reviewsAtMigrate)
		}
		if out, e := h.updater.Worker(context.Background(), h.input("check")); e != nil || !out.Done {
			t.Fatalf("second migrate poll: %+v %v", out, e)
		}
		if len(reviewsAtMigrate) != 2 || reviewsAtMigrate[1] != 1 {
			t.Fatalf("wakeHistory ran redundantly while MigrationTask was already set: reviewsAtMigrate=%v", reviewsAtMigrate)
		}
		if checkReviews != 2 {
			t.Fatalf("check Reviews calls = %d, want 2 (1 wakeHistory + 1 verified)", checkReviews)
		}
		if st := h.state(); !st.Operation.Migrated || !st.Operation.Checked {
			t.Fatalf("check did not finish migration: %+v", st.Operation)
		}
		h.through(t, "resume")
		if kicked != 1 {
			t.Fatalf("KickReplay calls on resume = %d, want 1", kicked)
		}
	})

	t.Run("kick-replay-on-pre-apply-reopen", func(t *testing.T) {
		h := newHarness(t)
		kicked := 0
		h.updater.KickReplay = func(context.Context) error {
			kicked++
			return nil
		}
		h.start(t)
		h.through(t, "prepare", "pause")
		if out, e := h.fail(errors.New("pre-apply failure")); e != nil || !out.Done {
			t.Fatalf("fail: %+v %v", out, e)
		}
		if kicked != 1 || !h.state().AdmissionOpen {
			t.Fatalf("KickReplay not called on pre-apply reopen: kicked=%d open=%v", kicked, h.state().AdmissionOpen)
		}
	})

	t.Run("kick-replay-on-update-page-reopen", func(t *testing.T) {
		h := newHarness(t)
		kicked := 0
		h.updater.KickReplay = func(context.Context) error { kicked++; return nil }
		h.start(t)
		h.through(t, "prepare")
		h.drained = false // stopped while Pause waits for a review
		if _, e := h.updater.Worker(context.Background(), h.input("pause")); e != nil || h.state().AdmissionOpen {
			t.Fatalf("pause: %v open=%v", e, h.state().AdmissionOpen)
		}
		h.sfn.status = sfnt.ExecutionStatusAborted
		h.clock = h.clock.Add(2 * time.Minute)
		if _, e := h.controller().Launched(context.Background(), h.state()); e != nil || kicked != 1 || !h.state().AdmissionOpen {
			t.Fatalf("page: %v kicked=%d open=%v", e, kicked, h.state().AdmissionOpen)
		}
	})
}
