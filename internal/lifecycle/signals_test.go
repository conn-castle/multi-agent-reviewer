package lifecycle

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sfnt "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
)

// fakeSignalTable is the lifecycle table's waiter item with DynamoDB's
// semantics for the expressions an update can send: conditional SET, ADD,
// ADD with REMOVE, and ReturnValues. Anything else fails the test loudly.
type fakeSignalTable struct {
	mu      sync.Mutex
	seq     *int64
	token   *string
	parkErr error // a park fails with it
	lookErr error // a step's look fails with it
	wakeErr error // an event's wake fails with it
}

func (f *fakeSignalTable) item() map[string]dtypes.AttributeValue {
	item := map[string]dtypes.AttributeValue{}
	if f.seq != nil {
		item["seq"] = &dtypes.AttributeValueMemberN{Value: strconv.FormatInt(*f.seq, 10)}
	}
	if f.token != nil {
		item["token"] = &dtypes.AttributeValueMemberS{Value: *f.token}
	}
	return item
}

func (f *fakeSignalTable) UpdateItem(_ context.Context, in *dynamodb.UpdateItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	values := in.ExpressionAttributeValues
	n := func(key string) int64 {
		v, _ := values[key].(*dtypes.AttributeValueMemberN)
		if v == nil {
			return -1
		}
		x, _ := strconv.ParseInt(v.Value, 10, 64)
		return x
	}
	if c := aws.ToString(in.ConditionExpression); c != "" {
		met := false
		for _, part := range strings.Split(c, " OR ") {
			switch part {
			case "seq = :seq":
				met = met || (f.seq != nil && *f.seq == n(":seq"))
			default:
				return nil, errors.New("unsupported condition " + part)
			}
		}
		if !met {
			return nil, &dtypes.ConditionalCheckFailedException{Message: aws.String("The conditional request failed")}
		}
	}
	old := f.item()
	switch aws.ToString(in.UpdateExpression) {
	case "SET #token = :token":
		if f.parkErr != nil {
			return nil, f.parkErr
		}
		if in.ExpressionAttributeNames["#token"] != "token" {
			return nil, errors.New("wrong token attribute")
		}
		v := values[":token"].(*dtypes.AttributeValueMemberS).Value
		f.token = &v
	case "ADD seq :one":
		if f.lookErr != nil {
			return nil, f.lookErr
		}
		if n(":one") != 1 || in.ReturnValues != dtypes.ReturnValueUpdatedNew {
			return nil, errors.New("wrong look expression")
		}
		next := int64(1)
		if f.seq != nil {
			next = *f.seq + 1
		}
		f.seq = &next
		return &dynamodb.UpdateItemOutput{Attributes: map[string]dtypes.AttributeValue{"seq": &dtypes.AttributeValueMemberN{Value: strconv.FormatInt(next, 10)}}}, nil
	case "ADD seq :one REMOVE #token":
		if f.wakeErr != nil {
			return nil, f.wakeErr
		}
		if in.ExpressionAttributeNames["#token"] != "token" || n(":one") != 1 {
			return nil, errors.New("wrong wake expression")
		}
		next := int64(1)
		if f.seq != nil {
			next = *f.seq + 1
		}
		f.seq, f.token = &next, nil
	default:
		return nil, errors.New("unsupported update " + aws.ToString(in.UpdateExpression))
	}
	if in.ReturnValues == dtypes.ReturnValueAllOld {
		return &dynamodb.UpdateItemOutput{Attributes: old}, nil
	}
	return &dynamodb.UpdateItemOutput{}, nil
}

// fakeTasks is Step Functions' task-token API. Tokens in closed are no
// longer waiting.
type fakeTasks struct {
	attempts []*sfn.SendTaskSuccessInput
	sent     []string
	closed   map[string]bool
	err      error // SendTaskSuccess fails with it
}

func (f *fakeTasks) SendTaskSuccess(_ context.Context, in *sfn.SendTaskSuccessInput, _ ...func(*sfn.Options)) (*sfn.SendTaskSuccessOutput, error) {
	f.attempts = append(f.attempts, in)
	token := aws.ToString(in.TaskToken)
	if f.err != nil {
		return nil, f.err
	}
	if f.closed[token] {
		return nil, &sfnt.TaskTimedOut{Message: aws.String("Task Timed Out")}
	}
	f.sent = append(f.sent, token)
	if f.closed == nil {
		f.closed = map[string]bool{}
	}
	f.closed[token] = true
	return &sfn.SendTaskSuccessOutput{}, nil
}

// waitAfter runs the workflow's wait state after a step's output.
func (h *harness) waitAfter(t *testing.T, out StepOutput, token string) {
	t.Helper()
	in := h.input("wait")
	in.Token, in.Seq = token, out.Seq
	if _, e := h.updater.Worker(context.Background(), in); e != nil {
		t.Fatal(e)
	}
}

// An event between the step's look at AWS and the wait that follows ends that
// wait at once; an event after the wait parked ends it once.
func TestEventsEndTheWorkflowWaitEvenWhenTheyArriveBeforeItParks(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	h.start(t)
	h.through(t, "prepare", "pause")
	out, e := h.updater.Worker(ctx, h.input("backup"))
	if e != nil || out.Done {
		t.Fatalf("backup finished before AWS Backup did: %+v %v", out, e)
	}
	// The backup completes and its event arrives before the wait parks.
	h.cloud.complete()
	if released, e := h.updater.WakeWithConfirmation(ctx); released || e != nil {
		t.Fatalf("event before park reported a release: %t, %v", released, e)
	}
	if len(h.tasks.attempts) != 0 || *h.signals.seq != out.Seq+1 {
		t.Fatalf("event before park made %d callback attempts and advanced the sequence to %d, want %d", len(h.tasks.attempts), *h.signals.seq, out.Seq+1)
	}
	h.waitAfter(t, out, "token-1")
	if len(h.tasks.sent) != 1 || h.tasks.sent[0] != "token-1" {
		t.Fatalf("a wait parked after its event was missed: %v", h.tasks.sent)
	}
	// Without an event, the wait stays parked; the next event ends it once.
	seq := h.look(t)
	h.waitAfter(t, StepOutput{Seq: seq}, "token-2")
	if len(h.tasks.sent) != 1 {
		t.Fatalf("a wait ended without an event: %v", h.tasks.sent)
	}
	for _, want := range []bool{true, false} {
		if released, e := h.updater.WakeWithConfirmation(ctx); released != want || e != nil {
			t.Fatalf("wake reported release %t, error %v, want release %t", released, e, want)
		}
	}
	if len(h.tasks.sent) != 2 || h.tasks.sent[1] != "token-2" {
		t.Fatalf("parked wait not ended exactly once by events: %v", h.tasks.sent)
	}
	if len(h.tasks.attempts) != 2 || aws.ToString(h.tasks.attempts[1].TaskToken) != "token-2" ||
		aws.ToString(h.tasks.attempts[1].Output) != `{"woken":true}` {
		t.Fatalf("unexpected callbacks: %+v", h.tasks.attempts)
	}
	if *h.signals.seq != seq+2 || h.signals.token != nil {
		t.Fatalf("wake and retry should advance the sequence twice and clear the token: got seq %d, token %v", *h.signals.seq, h.signals.token)
	}
	// A wait that already ended by its safety re-check is not an error.
	h.waitAfter(t, StepOutput{Seq: h.look(t)}, "token-3")
	h.tasks.closed["token-3"] = true
	if released, e := h.updater.WakeWithConfirmation(ctx); released || e != nil {
		t.Fatalf("wake with a stale token reported release %t, error %v", released, e)
	}
}

func TestWakeDoesNotConfirmAnAlreadyClosedWaitOrAWaiterError(t *testing.T) {
	waiterErr := errors.New("waiter record unavailable")
	for _, c := range []struct {
		name     string
		callback error
		waiter   error
	}{
		{"TaskTimedOut", &sfnt.TaskTimedOut{}, nil},
		{"TaskDoesNotExist", &sfnt.TaskDoesNotExist{}, nil},
		{"InvalidToken", &sfnt.InvalidToken{}, nil},
		{"DynamoDB failure", nil, waiterErr},
	} {
		t.Run(c.name, func(t *testing.T) {
			token := "parked-token"
			seq := int64(7)
			table := &fakeSignalTable{seq: &seq, token: &token, wakeErr: c.waiter}
			tasks := &fakeTasks{err: c.callback}
			u := Updater{Signals: Signals{API: table}, Tasks: tasks}
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(logctx.New(&logs, "lifecycle"))
			t.Cleanup(func() { slog.SetDefault(previous) })

			released, e := u.WakeWithConfirmation(context.Background())
			if released || e != c.waiter {
				t.Fatalf("wake reported release %t, error %v, want false and %v", released, e, c.waiter)
			}
			if logs.Len() != 0 {
				t.Fatalf("unexpected wake diagnostic: %s", &logs)
			}
			if c.waiter != nil {
				if len(tasks.attempts) != 0 || *table.seq != seq || table.token != &token {
					t.Fatalf("a failed waiter update altered the wait: attempts %d, seq %d, token %v", len(tasks.attempts), *table.seq, table.token)
				}
				return
			}
			if len(tasks.attempts) != 1 || aws.ToString(tasks.attempts[0].TaskToken) != token ||
				*table.seq != seq+1 || table.token != nil {
				t.Fatalf("an already-closed wait was not cleared after one callback: attempts %d, seq %d, token %v", len(tasks.attempts), *table.seq, table.token)
			}
		})
	}
}

// Round 4, finding 2: Step Functions or DynamoDB fails while a wait parks or
// ends. Neither the wait nor the event fails the update; the wait ends at its
// safety re-check, which runs the step again, and the step continues.
func TestAWaitThatCannotParkOrBeEndedEndsAtItsReCheck(t *testing.T) {
	throttled := &smithy.OperationError{ServiceID: "SFN", OperationName: "SendTaskSuccess", Err: &smithy.GenericAPIError{Code: "ThrottlingException", Message: "PRIVATE_SFN_RESPONSE"}}
	for _, c := range []string{"event before the park", "park fails", "event after the park"} {
		t.Run(c, func(t *testing.T) {
			h := newHarness(t)
			h.start(t)
			h.through(t, "prepare", "pause")
			out, e := h.updater.Worker(context.Background(), h.input("backup"))
			if e != nil || out.Done {
				t.Fatalf("backup: %+v %v", out, e)
			}
			h.cloud.complete()
			in := h.input("wait")
			in.Token, in.Seq = "token-1", out.Seq
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(logctx.New(&logs, "lifecycle"))
			t.Cleanup(func() { slog.SetDefault(previous) })
			switch c {
			case "event before the park":
				if released, e := h.updater.WakeWithConfirmation(context.Background()); released || e != nil {
					t.Fatalf("event before park reported release %t, error %v", released, e)
				}
				h.tasks.err = throttled
			case "park fails":
				h.signals.parkErr = errors.New("ProvisionedThroughputExceededException")
			}
			if _, e := h.updater.Worker(context.Background(), in); e != nil {
				t.Fatalf("the wait failed the update: %v", e)
			}
			if c == "event after the park" {
				h.tasks.err = throttled
				if released, e := h.updater.WakeWithConfirmation(context.Background()); released || e != nil {
					t.Fatalf("failed callback reported release %t, error %v", released, e)
				}
			}
			if len(h.tasks.sent) != 0 {
				t.Fatalf("wait ended: %v", h.tasks.sent)
			}
			if c != "park fails" {
				want := "lifecycle_wait_unreleased"
				if c == "event after the park" {
					want = "lifecycle_wake_failed"
				}
				found := false
				for _, line := range logctxtest.Lines(t, logs.Bytes()) {
					if line["msg"] != want {
						continue
					}
					found = true
					if line["level"] != "ERROR" || line["aws_service"] != "SFN" || line["aws_operation"] != "SendTaskSuccess" ||
						line["error_code"] != "ThrottlingException" || line["detail"] != "could not continue the update workflow" ||
						line["reason"] != "could not continue the update workflow: AWS ThrottlingException" {
						t.Fatalf("wait release failure lost its cause: %v", line)
					}
				}
				if !found || strings.Contains(logs.String(), "PRIVATE_SFN_RESPONSE") {
					t.Fatalf("missing diagnosis or leaked dependency text: %s", &logs)
				}
			}
			// The safety re-check runs Back up again, which finishes.
			h.tasks.err, h.signals.parkErr = nil, nil
			if out, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil || !out.Done {
				t.Fatalf("backup after the re-check: %+v %v", out, e)
			}
		})
	}
}

// PR #170 review: DynamoDB fails the event counter's update. Steps still run,
// including the failure step, which deletes the change sets and reopens
// reviews; a step that must wait reports seq 0, and its wait neither parks
// nor ends at once, so it ends at its safety re-check.
func TestAnEventCounterFailureLeavesStepsAndFailureHandlingWorking(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.through(t, "prepare", "pause")
	h.signals.lookErr = errors.New("ProvisionedThroughputExceededException")
	out, e := h.updater.Worker(context.Background(), h.input("backup"))
	if e != nil || out.Done || out.Seq != 0 || out.Wait <= 0 {
		t.Fatalf("backup: %+v %v", out, e)
	}
	in := h.input("wait")
	in.Token, in.Seq = "token-1", out.Seq
	if _, e := h.updater.Worker(context.Background(), in); e != nil || len(h.tasks.sent) != 0 || h.signals.token != nil {
		t.Fatalf("wait without a count: %v, sent %v, parked %v", e, h.tasks.sent, h.signals.token)
	}
	if out, e := h.fail(errors.New("Back up failed: simulated")); e != nil || !out.Done {
		t.Fatalf("failure step: %+v %v", out, e)
	}
	if st := h.state(); st.Operation.Phase != "failed" || !st.AdmissionOpen || len(h.cloud.changeSets) != 0 {
		t.Fatalf("failure not handled: %d %+v", len(h.cloud.changeSets), st.Operation)
	}
}

// PR #170 review: Prepare's image job succeeded and Prepared is saved, but
// the wake for Back up's branch fails. Prepare still succeeds; Back up's
// images wait finds Prepared at its re-check.
func TestAWakeFailureDoesNotFailACompletedPrepare(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	if _, e := h.step("prepare"); e != nil {
		t.Fatal(e)
	}
	h.signals.wakeErr = errors.New("ProvisionedThroughputExceededException")
	out, e := h.updater.Worker(context.Background(), h.input("prepared"))
	if e != nil || !out.Done || !h.state().Operation.Prepared {
		t.Fatalf("prepared: %+v %v", out, e)
	}
	h.signals.wakeErr = nil
	h.through(t, "pause", "backup")
	if out, e := h.updater.Worker(context.Background(), h.input("images")); e != nil || !out.Done {
		t.Fatalf("images re-check: %+v %v", out, e)
	}
}

// PR #170 review: an Updater without its waiter record cannot run a wait;
// it reports that instead of panicking.
func TestAWaitWithoutTheWaiterRecordIsAnError(t *testing.T) {
	u := Updater{}
	if _, e := u.Worker(context.Background(), StepInput{Step: "wait", Token: "token-1", Seq: 1}); e == nil || !strings.Contains(e.Error(), "not configured") {
		t.Fatalf("wait without Signals: %v", e)
	}
}

// look is a step's count before it looks at AWS.
// A wait whose step was overtaken by a later step (one still in flight from
// a Parallel branch that Step Functions stopped, or from an earlier execution)
// ends at once instead of displacing the later wait's token, so the next
// event still ends the later wait.
func TestAnOvertakenWaitCannotDisplaceTheCurrentWait(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.through(t, "prepare")
	h.drained = false
	stopped, e := h.updater.Worker(context.Background(), h.input("pause"))
	if e != nil || stopped.Done {
		t.Fatalf("pause: %+v %v", stopped, e)
	}
	// The failure step looks at AWS and parks its wait first.
	h.waitAfter(t, StepOutput{Seq: h.look(t)}, "fail-token")
	// The stopped branch's wait arrives late.
	h.waitAfter(t, stopped, "stopped-token")
	if !slices.Equal(h.tasks.sent, []string{"stopped-token"}) {
		t.Fatalf("the overtaken wait parked: %v", h.tasks.sent)
	}
	if e := h.updater.Wake(context.Background()); e != nil {
		t.Fatal(e)
	}
	if !slices.Equal(h.tasks.sent, []string{"stopped-token", "fail-token"}) {
		t.Fatalf("the event did not end the current wait: %v", h.tasks.sent)
	}
}

func (h *harness) look(t *testing.T) int64 {
	t.Helper()
	n, e := h.updater.Signals.Look(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	return n
}

// Each wait has a safety re-check that is rare, except where AWS sends no
// event, and that never passes the 15-minute limit before Update changes a
// stack.
func TestWaitsReCheckRarelyAndNeverPastTheLimit(t *testing.T) {
	h := newHarness(t)
	started := h.clock
	h.start(t)
	h.through(t, "prepare")
	h.drained = false
	out, e := h.updater.Worker(context.Background(), h.input("pause"))
	if e != nil || out.Done || out.Wait != int64(recheck/time.Second) {
		t.Fatalf("waiting for a review task or workflow: %+v %v", out, e)
	}
	h.untracked = true
	if out, _ = h.updater.Worker(context.Background(), h.input("pause")); out.Wait != int64(writerRecheck/time.Second) {
		t.Fatalf("waiting for a Lambda writer, which sends no event: %+v", out)
	}
	h.untracked = false
	// A Lambda writer that registered before the writer gate closed.
	h.drained, h.writers = true, 1
	if out, _ = h.updater.Worker(context.Background(), h.input("pause")); out.Done || out.Wait != int64(writerRecheck/time.Second) {
		t.Fatalf("waiting for a Lambda writer after the writer gate closed: %+v", out)
	}
	h.drained, h.writers = false, 0
	h.clock = started.Add(14*time.Minute + 30*time.Second)
	if out, _ = h.updater.Worker(context.Background(), h.input("pause")); out.Wait != 31 {
		t.Fatalf("re-check passes the 15-minute limit: %+v", out)
	}
	h.clock = started.Add(time.Minute)
	h.drained = true
	h.through(t, "pause")
	if out, _ = h.updater.Worker(context.Background(), h.input("backup")); out.Done || out.Wait != int64(recheck/time.Second) {
		t.Fatalf("waiting for AWS Backup: %+v", out)
	}
	h.cloud.complete()
	h.through(t, "backup")
	// Once a stack update has started, only events and the safety re-check
	// end the wait; the limit no longer applies.
	h.cloud.hold = "MultiAgentReviewer"
	for range 2 {
		out, e = h.updater.Worker(context.Background(), h.input("apply"))
		if e != nil || out.Done || out.Wait != int64(recheck/time.Second) {
			t.Fatalf("waiting for a stack update: %+v %v", out, e)
		}
		h.clock = started.Add(time.Hour)
	}
	h.cloud.finish("MultiAgentReviewer")
	h.through(t, "apply")
	if !slices.Equal(h.cloud.executed(), []string{"MarAssets", "MultiAgentReviewer", LifecycleStack}) {
		t.Fatalf("stacks not updated once each, in order: %v", h.cloud.calls)
	}
}

// The waiter's expressions against DynamoDB itself, which the fake table only
// mirrors: an event before the park, the latest step's park, an overtaken
// park, and an event releasing the parked token.
func TestWaiterRecordInDynamoDB(t *testing.T) {
	store, api := localStore(t)
	ctx := context.Background()
	w := Signals{API: api, Table: store.Table}
	first, e := w.Look(ctx)
	if e != nil || first != 1 {
		t.Fatalf("first look on a new table: %d %v", first, e)
	}
	if token, e := w.Wake(ctx); e != nil || token != "" {
		t.Fatalf("event with no parked wait: %q %v", token, e)
	}
	if parked, e := w.Park(ctx, "missed", first); e != nil || parked {
		t.Fatalf("a wait parked after an event it missed: %v %v", parked, e)
	}
	old, _ := w.Look(ctx)
	current, _ := w.Look(ctx)
	if parked, e := w.Park(ctx, "current", current); e != nil || !parked {
		t.Fatalf("the latest step's wait did not park: %v %v", parked, e)
	}
	if parked, e := w.Park(ctx, "overtaken", old); e != nil || parked {
		t.Fatalf("an overtaken wait parked: %v %v", parked, e)
	}
	if token, e := w.Wake(ctx); e != nil || token != "current" {
		t.Fatalf("event released %q, %v", token, e)
	}
	if token, e := w.Wake(ctx); e != nil || token != "" {
		t.Fatalf("a token was released twice: %q %v", token, e)
	}
}

// PR #180 review: a wait's park and release failures are explained by the
// screened AWS code or the dependency's type, never by dependency text.
func TestAWaitFailureReasonNeverCopiesDependencyText(t *testing.T) {
	throttled := &smithy.OperationError{ServiceID: "DynamoDB", OperationName: "UpdateItem", Err: &smithy.GenericAPIError{Code: "ThrottlingException", Message: "PRIVATE_RESPONSE"}}
	for _, c := range []struct {
		name, event   string
		park, release error
		reason        string
	}{
		{"park code", "lifecycle_wait_unparked", throttled, nil, "could not wait for AWS: AWS ThrottlingException"},
		{"park text", "lifecycle_wait_unparked", errors.New("PRIVATE_RESPONSE"), nil, "could not wait for AWS: dependency failure (*errors.errorString)"},
		{"park unscreened code", "lifecycle_wait_unparked", &smithy.GenericAPIError{Code: "PRIVATE RESPONSE"}, nil, "could not wait for AWS: dependency failure (*smithy.GenericAPIError)"},
		{"release text", "lifecycle_wait_unreleased", nil, errors.New("PRIVATE_RESPONSE"), "could not continue the update workflow: dependency failure (*errors.errorString)"},
		{"release unscreened code", "lifecycle_wait_unreleased", nil, &smithy.GenericAPIError{Code: "PRIVATE RESPONSE"}, "could not continue the update workflow: dependency failure (*smithy.GenericAPIError)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			h.start(t)
			h.through(t, "prepare", "pause")
			out, e := h.updater.Worker(context.Background(), h.input("backup"))
			if e != nil || out.Done {
				t.Fatalf("backup: %+v %v", out, e)
			}
			h.cloud.complete()
			in := h.input("wait")
			in.Token, in.Seq = "token-1", out.Seq
			if c.release != nil {
				// An event after the step's look makes the wait end at once.
				if e := h.updater.Wake(context.Background()); e != nil {
					t.Fatal(e)
				}
			}
			h.signals.parkErr, h.tasks.err = c.park, c.release
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(logctx.New(&logs, "lifecycle"))
			t.Cleanup(func() { slog.SetDefault(previous) })
			if _, e := h.updater.Worker(context.Background(), in); e != nil {
				t.Fatalf("the wait failed the update: %v", e)
			}
			found := false
			for _, line := range logctxtest.Lines(t, logs.Bytes()) {
				if line["msg"] == c.event {
					found = line["reason"] == c.reason
				}
			}
			if !found || strings.Contains(logs.String(), "PRIVATE") {
				t.Fatalf("want %s reason %q without dependency text: %s", c.event, c.reason, &logs)
			}
		})
	}
}

// PR #180 review: without a MAR-authored message, the reason is the
// dependency's diagnosis alone, never a dangling separator or "<nil>".
func TestAWSFailureReasonWithoutAuthoredMessage(t *testing.T) {
	var logs bytes.Buffer
	logger := logctx.New(&logs, "lifecycle")
	logger.Error("event", awsFailure(errors.New("PRIVATE_RESPONSE")))
	logger.Error("event", awsFailure(&smithy.GenericAPIError{Code: "ThrottlingException", Message: "PRIVATE_RESPONSE"}))
	// PR #180 review: an authored failure wrapped again still names the
	// dependency's type, not the outer wrapper's.
	logger.Error("event", awsFailure(fmt.Errorf("PRIVATE wrapper: %w", failure.Wrap("could not wait for AWS", &os.PathError{Op: "open", Path: "/PRIVATE", Err: syscall.EACCES}))))
	lines := logctxtest.Lines(t, logs.Bytes())
	if len(lines) != 3 || lines[0]["reason"] != "dependency failure (*errors.errorString)" || lines[1]["reason"] != "AWS ThrottlingException" ||
		lines[2]["reason"] != "could not wait for AWS: dependency failure (*fs.PathError)" ||
		strings.Contains(logs.String(), "PRIVATE") {
		t.Fatalf("malformed reasons: %s", &logs)
	}
}

// A step invocation names itself before its first AWS call; a wait with no
// event to wait for writes nothing.
func TestWorkerStepRecordsItsStartAndAnIdleWaitIsQuiet(t *testing.T) {
	h := newHarness(t)
	h.start(t)
	h.through(t, "prepare", "pause")
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "lifecycle-worker"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	if _, e := h.updater.Worker(context.Background(), h.input("wait")); e == nil {
		t.Fatal("a wait without a task token was accepted")
	}
	if logs.Len() != 0 {
		t.Fatalf("idle wait logged: %s", &logs)
	}
	in := h.input("backup")
	if _, e := h.updater.Worker(context.Background(), in); e != nil {
		t.Fatal(e)
	}
	lines := logctxtest.Lines(t, logs.Bytes())
	if len(lines) == 0 || lines[0]["msg"] != logctx.PhaseMessage || lines[0]["operation"] != "invocation_start" ||
		lines[0]["step"] != "backup" || lines[0]["update_operation_id"] != in.Operation {
		t.Fatalf("step did not record its start first: %v", lines)
	}
}
