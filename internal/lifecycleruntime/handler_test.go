package lifecycleruntime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-lambda-go/events"
)

// The update's own workflow, as named in testdata/events.
const updateMachine = "arn:aws:states:us-east-1:111122223333:stateMachine:MultiAgentReviewerLifecycle"

// expected is testdata/events/expected.json: for each event, the lifecycle
// stack rule that delivers it to the Failure function (none for events that
// are not the update's), and what the function then does. The CDK tests check
// the rules against the same events.
type expected map[string]struct {
	Rule   *string `json:"rule"`
	Action *string `json:"action"`
}

func readEvents(t *testing.T) (expected, map[string]events.CloudWatchEvent) {
	t.Helper()
	dir := filepath.Join("testdata", "events")
	raw, e := os.ReadFile(filepath.Join(dir, "expected.json"))
	if e != nil {
		t.Fatal(e)
	}
	var want expected
	if e = json.Unmarshal(raw, &want); e != nil {
		t.Fatal(e)
	}
	got := map[string]events.CloudWatchEvent{}
	for name := range want {
		raw, e := os.ReadFile(filepath.Join(dir, name+".json"))
		if e != nil {
			t.Fatal(e)
		}
		var event events.CloudWatchEvent
		if e = json.Unmarshal(raw, &event); e != nil {
			t.Fatalf("%s: %v", name, e)
		}
		got[name] = event
	}
	return want, got
}

// recorder notes what the Failure function did, in order.
type recorder struct {
	calls []string
	fail  map[string]error
}

func (r *recorder) target() failureTarget {
	return failureTarget{
		Interrupted: func(_ context.Context, execution, status string) error {
			r.calls = append(r.calls, "interrupted "+execution+" "+status)
			return r.fail["interrupted"]
		},
		Native: func(_ context.Context, event events.CloudWatchEvent) error {
			r.calls = append(r.calls, "native "+event.Source)
			return r.fail["native"]
		},
		Wake: func(context.Context) error {
			r.calls = append(r.calls, "wake")
			return r.fail["wake"]
		},
	}
}

func TestEveryDeliveredEventEndsTheUpdatesWaitOrEndsTheUpdate(t *testing.T) {
	want, all := readEvents(t)
	delivered := 0
	for name, w := range want {
		if w.Rule == nil {
			continue // no rule delivers it; see the CDK tests
		}
		delivered++
		t.Run(name, func(t *testing.T) {
			r := &recorder{}
			if e := onFailureEvent(context.Background(), updateMachine, r.target(), all[name]); e != nil {
				t.Fatal(e)
			}
			var expect []string
			switch *w.Action {
			case "wake":
				expect = []string{"wake"}
			case "native+wake":
				// The receipt is recorded before the woken step looks for it.
				expect = []string{"native " + all[name].Source, "wake"}
			case "interrupted":
				var d struct {
					Execution string `json:"executionArn"`
					Status    string `json:"status"`
				}
				_ = json.Unmarshal(all[name].Detail, &d)
				expect = []string{"interrupted " + d.Execution + " " + d.Status}
			default:
				t.Fatalf("unknown action %q", *w.Action)
			}
			if !slices.Equal(r.calls, expect) {
				t.Fatalf("calls %q, want %q", r.calls, expect)
			}
		})
	}
	if delivered < 10 {
		t.Fatalf("only %d delivered events are covered", delivered)
	}
}

// A failed receipt must not keep Pause waiting until its re-check, and both
// failures are reported so EventBridge's retry runs them again.
func TestAReceiptFailureStillEndsTheWait(t *testing.T) {
	_, all := readEvents(t)
	r := &recorder{fail: map[string]error{"native": errors.New("receipt unavailable")}}
	e := onFailureEvent(context.Background(), updateMachine, r.target(), all["review-task-stopped"])
	if e == nil || !strings.Contains(e.Error(), "receipt unavailable") || !slices.Equal(r.calls, []string{"native aws.ecs", "wake"}) {
		t.Fatalf("calls %q, error %v", r.calls, e)
	}
}

// Without the update machine's ARN, no execution can be mistaken for the
// update's own; each is a review workflow that ended.
func TestUpdateMachineIsRecognizedOnlyByItsExactARN(t *testing.T) {
	_, all := readEvents(t)
	for _, machine := range []string{"", updateMachine + "Other"} {
		r := &recorder{}
		if e := onFailureEvent(context.Background(), machine, r.target(), all["update-execution-aborted"]); e != nil {
			t.Fatal(e)
		}
		if !slices.Equal(r.calls, []string{"native aws.states", "wake"}) {
			t.Fatalf("machine %q: calls %q", machine, r.calls)
		}
	}
}

func TestAnEventFromAnotherSourceIsAnErrorAndWakesNothing(t *testing.T) {
	_, all := readEvents(t)
	event := all["stack-application-updated"]
	event.Source, event.DetailType = "aws.s3", "Object Created"
	r := &recorder{}
	e := onFailureEvent(context.Background(), updateMachine, r.target(), event)
	if e == nil || !strings.Contains(e.Error(), `"aws.s3"`) || len(r.calls) != 0 {
		t.Fatalf("calls %q, error %v", r.calls, e)
	}
}
