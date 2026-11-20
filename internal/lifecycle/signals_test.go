package lifecycle

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sfnt "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go"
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
	sent   []string
	closed map[string]bool
	err    error // SendTaskSuccess fails with it
}

func (f *fakeTasks) SendTaskSuccess(_ context.Context, in *sfn.SendTaskSuccessInput, _ ...func(*sfn.Options)) (*sfn.SendTaskSuccessOutput, error) {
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
	h := newHarness(t)
	h.start(t)
	h.through(t, "prepare", "pause")
	out, e := h.updater.Worker(context.Background(), h.input("backup"))
	if e != nil || out.Done {
		t.Fatalf("backup finished before AWS Backup did: %+v %v", out, e)
	}
	// The backup completes and its event arrives before the wait parks.
	h.cloud.complete()
	if e := h.updater.Wake(context.Background()); e != nil {
		t.Fatal(e)
	}
	h.waitAfter(t, out, "token-1")
	if len(h.tasks.sent) != 1 || h.tasks.sent[0] != "token-1" {
		t.Fatalf("a wait parked after its event was missed: %v", h.tasks.sent)
	}
	// Without an event, the wait stays parked; the next event ends it once.
	h.waitAfter(t, StepOutput{Seq: h.look(t)}, "token-2")
	if len(h.tasks.sent) != 1 {
		t.Fatalf("a wait ended without an event: %v", h.tasks.sent)
	}
	for range 2 {
		if e := h.updater.Wake(context.Background()); e != nil {
			t.Fatal(e)
		}
	}
	if len(h.tasks.sent) != 2 || h.tasks.sent[1] != "token-2" {
		t.Fatalf("parked wait not ended exactly once by events: %v", h.tasks.sent)
	}
	// A wait that already ended by its safety re-check is not an error.
	h.waitAfter(t, StepOutput{Seq: h.look(t)}, "token-3")
	h.tasks.closed["token-3"] = true
	if e := h.updater.Wake(context.Background()); e != nil {
		t.Fatalf("a closed wait failed the event: %v", e)
	}
}

// Round 4, finding 2: Step Functions or DynamoDB fails while a wait parks or
// ends. Neither the wait nor the event fails the update; the wait ends at its
// safety re-check, which runs the step again, and the step continues.
func TestAWaitThatCannotParkOrBeEndedEndsAtItsReCheck(t *testing.T) {
	throttled := &smithy.GenericAPIError{Code: "ThrottlingException", Message: "Rate exceeded"}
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
			switch c {
			case "event before the park":
				if e := h.updater.Wake(context.Background()); e != nil {
					t.Fatal(e)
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
				if e := h.updater.Wake(context.Background()); e != nil {
					t.Fatalf("an event retry cannot end the wait, so it must not fail: %v", e)
				}
			}
			if len(h.tasks.sent) != 0 {
				t.Fatalf("wait ended: %v", h.tasks.sent)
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
