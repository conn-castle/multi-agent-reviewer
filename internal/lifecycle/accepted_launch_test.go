package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dt "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

// acceptedLaunch is one managed launch through Store.StartExecution or
// Store.RunTask against the fake AWS.
type acceptedLaunch struct {
	name      string
	operation string // the AWS call that sends the launch
	id        string // the launch's registration
	reply     string // what identifies AWS's reply: the execution or task ARN
	status    string // the task status AWS's reply reports; none for a workflow
	// send returns the reply's execution or task ARN and, for a task, the
	// status it reports.
	send func(r *closeRig) (string, string, error)
}

func acceptedLaunches() []acceptedLaunch {
	machine := "arn:aws:states:us-east-1:111122223333:stateMachine:ReviewMachine49B6703C-local"
	execution := &sfn.StartExecutionInput{StateMachineArn: aws.String(machine), Name: aws.String("accepted"), Input: aws.String(`{"exact":"request"}`)}
	token := strings.Repeat("6", 64)
	sum := sha256.Sum256([]byte(reviewClusterName + token))
	task := &ecs.RunTaskInput{Cluster: aws.String(reviewClusterName), TaskDefinition: aws.String(authDefinition), ClientToken: aws.String(token)}
	return []acceptedLaunch{
		{name: "workflow", operation: "StartExecution", id: maintenance.ExecutionWriterID(executionARNForTest(machine, "accepted")), reply: executionARNForTest(machine, "accepted"), send: func(r *closeRig) (string, string, error) {
			out, e := r.store.Barrier().StartExecution(r.ctx, r.a.SFN, execution)
			if out == nil {
				return "", "", e
			}
			return aws.ToString(out.ExecutionArn), "", e
		}},
		{name: "sign-in task", operation: "RunTask", id: "ecs-" + hex.EncodeToString(sum[:]), reply: taskNamed("accepted"), status: "PROVISIONING", send: func(r *closeRig) (string, string, error) {
			out, e := r.store.Barrier().RunTask(r.ctx, r.a.ECS, task)
			if out == nil || len(out.Tasks) != 1 {
				return "", "", e
			}
			return aws.ToString(out.Tasks[0].TaskArn), aws.ToString(out.Tasks[0].LastStatus), e
		}},
	}
}

// setState stands for Pause or an end event deciding a registration while its
// launch is in flight.
func (r *closeRig) setState(id, state string) error {
	_, e := r.store.API.TransactWriteItems(r.ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []dt.TransactWriteItem{{Update: &dt.Update{TableName: aws.String(r.store.Table), Key: maintenance.Key("writer/" + id), UpdateExpression: aws.String("SET launch_state=:state"), ExpressionAttributeValues: map[string]dt.AttributeValue{":state": &dt.AttributeValueMemberS{Value: state}}}}}})
	return e
}

// setAdmission opens or closes admission of new work, as Pause and Resume do.
func (r *closeRig) setAdmission(t *testing.T, open bool) {
	t.Helper()
	if _, e := r.store.API.TransactWriteItems(r.ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []dt.TransactWriteItem{{Update: &dt.Update{TableName: aws.String(r.store.Table), Key: maintenance.Key(maintenance.Control), UpdateExpression: aws.String("SET admission_open=:open"), ExpressionAttributeValues: map[string]dt.AttributeValue{":open": &dt.AttributeValueMemberBOOL{Value: open}}}}}}); e != nil {
		t.Fatal(e)
	}
}

func (r *closeRig) launchedAt(t *testing.T, id string) bool {
	t.Helper()
	out, e := r.store.API.GetItem(r.ctx, &dynamodb.GetItemInput{TableName: aws.String(r.store.Table), Key: maintenance.Key("writer/" + id), ConsistentRead: aws.Bool(true)})
	if e != nil {
		t.Fatal(e)
	}
	if out == nil || len(out.Item) == 0 {
		out, e = r.store.API.GetItem(r.ctx, &dynamodb.GetItemInput{TableName: aws.String(r.store.Table), Key: maintenance.Key("finished/" + id), ConsistentRead: aws.Bool(true)})
		if e != nil {
			t.Fatal(e)
		}
	}
	if out == nil {
		return false
	}
	_, ok := out.Item["launched_at"].(*dt.AttributeValueMemberN)
	return ok
}

// A launch AWS accepted is reported as accepted even when Pause or an end
// event finished its registration while the launch was in flight: the caller
// gets AWS's reply, the registration stays finished and keeps the reply, and
// an exact re-entry returns that reply without sending anything.
func TestAcceptedLaunchIsReportedAfterItsRegistrationFinished(t *testing.T) {
	for _, l := range acceptedLaunches() {
		t.Run(l.name, func(t *testing.T) {
			r := newCloseRig(t)
			r.fake.launch = taskNamed("accepted")
			r.fake.before = func(operation string, call int) {
				if operation == l.operation {
					if e := r.store.Barrier().Finish(r.ctx, l.id); e != nil {
						t.Error(e)
					}
				}
			}
			got, _, e := l.send(r)
			if e != nil || got != l.reply {
				t.Fatalf("the caller got %q, %v; want AWS's reply %q", got, e, l.reply)
			}
			row := readWriter(t, r.store, l.id)
			if row["launch_state"] != "finished" || !strings.Contains(row["launch_response"], l.reply) || !r.launchedAt(t, l.id) {
				t.Fatalf("the finished registration does not keep the reply: %v", row)
			}
			if l.operation == "RunTask" && row["task_arn"] != l.reply {
				t.Fatalf("the task's ARN was not kept: %v", row)
			}
			r.fake.before = nil
			// The retained reply, not the answer a finished registration gives
			// without one: for a workflow an "already exists" error, for a
			// task its recorded ARN as STOPPED.
			again, status, e := l.send(r)
			if e != nil || again != l.reply || status != l.status || r.fake.count(l.operation) != 1 {
				t.Fatalf("re-entry got %q (%q), %v after %d sends", again, status, e, r.fake.count(l.operation))
			}
			if row = readWriter(t, r.store, l.id); row["launch_state"] != "finished" {
				t.Fatalf("re-entry reopened the registration: %v", row)
			}
			// While admission is closed (an update is pausing), re-entry is
			// refused before the retained reply is read: no reply, an error,
			// and nothing sent.
			r.setAdmission(t, false)
			again, _, e = l.send(r)
			if e == nil || again != "" || r.fake.count(l.operation) != 1 {
				t.Fatalf("re-entry while admission is closed got %q, %v after %d sends", again, e, r.fake.count(l.operation))
			}
		})
	}
}

// The reply is kept only on a finished registration of this launch: a
// different recorded task and a rejected registration still fail the launch.
func TestAcceptedLaunchKeptOnlyWhereItFits(t *testing.T) {
	launches := acceptedLaunches()
	t.Run("a different task already recorded", func(t *testing.T) {
		l := launches[1]
		r := newCloseRig(t)
		r.fake.launch = taskNamed("accepted")
		other := taskNamed("other")
		r.fake.before = func(operation string, call int) {
			if operation == l.operation {
				if e := r.store.Barrier().TaskLaunched(r.ctx, l.id, other); e != nil {
					t.Error(e)
				}
				if e := r.store.Barrier().Finish(r.ctx, l.id); e != nil {
					t.Error(e)
				}
			}
		}
		if _, _, e := l.send(r); e == nil || !strings.Contains(e.Error(), "could not be retained") {
			t.Fatalf("a reply naming another task was accepted: %v", e)
		}
		if row := readWriter(t, r.store, l.id); row["task_arn"] != other || row["launch_response"] != "" || row["launch_state"] != "finished" {
			t.Fatalf("the recorded task was replaced: %v", row)
		}
	})
	for _, l := range launches {
		t.Run(l.name+", registration rejected", func(t *testing.T) {
			r := newCloseRig(t)
			r.fake.launch = taskNamed("accepted")
			r.fake.before = func(operation string, call int) {
				if operation == l.operation {
					if e := r.setState(l.id, "rejected"); e != nil {
						t.Error(e)
					}
				}
			}
			if _, _, e := l.send(r); e == nil || !strings.Contains(e.Error(), "could not be retained") {
				t.Fatalf("a launch on a rejected registration was reported as kept: %v", e)
			}
			if row := readWriter(t, r.store, l.id); row["launch_state"] != "rejected" || row["launch_response"] != "" {
				t.Fatalf("the rejected registration was changed: %v", row)
			}
		})
	}
}

// The outcome of an accepted launch whose registration was finished first
// replaces whatever an earlier attempt left on the row, as a normal save
// does: the row holds this reply with this attempt's request ID and no
// rejection code, after a rejected attempt, after an uncertain one whose
// reply was lost, and after an earlier accepted reply.
func TestAcceptedLaunchReplacesTheEarlierOutcome(t *testing.T) {
	for _, l := range acceptedLaunches() {
		for _, earlier := range []string{"rejected", "uncertain", "accepted"} {
			t.Run(l.name+" after "+earlier, func(t *testing.T) {
				r := newCloseRig(t)
				r.fake.launch = taskNamed("accepted")
				prior := ""
				switch earlier {
				case "rejected":
					r.fake.deny[l.operation] = true
					if _, _, e := l.send(r); e == nil {
						t.Fatal("a denied launch was not rejected")
					}
					r.fake.deny[l.operation] = false
				case "uncertain":
					r.fake.startFails = 1
					if _, _, e := l.send(r); e == nil || !strings.Contains(e.Error(), "unconfirmed") {
						t.Fatalf("a lost reply was not left unconfirmed: %v", e)
					}
				}
				var before map[string]string
				if earlier != "accepted" {
					if before = readWriter(t, r.store, l.id); before["launch_state"] != earlier || before["launch_request_id"] == "" {
						t.Fatalf("the earlier attempt left no receipt: %v", before)
					}
				}
				r.fake.before = func(operation string, call int) {
					if operation != l.operation {
						return
					}
					if earlier == "rejected" {
						// The new attempt is in flight; the rejected attempt's
						// receipt is still the row's latest outcome.
						if row := readWriter(t, r.store, l.id); row["rejection_code"] == "" || row["launch_request_id"] != before["launch_request_id"] {
							t.Errorf("the rejected attempt's receipt is gone before the new attempt has an outcome: %v", row)
						}
					}
					if earlier == "accepted" {
						// Another sender of the same launch saved its reply.
						prior = `{"executionArn":"` + executionNamed("accepted") + `","tasks":[{"taskArn":"` + l.reply + `"}],"startDate":0}`
						if _, e := r.store.API.TransactWriteItems(r.ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []dt.TransactWriteItem{{Update: &dt.Update{TableName: aws.String(r.store.Table), Key: maintenance.Key("writer/" + l.id), UpdateExpression: aws.String("SET launch_response=:response, launch_request_id=:request_id"), ExpressionAttributeValues: map[string]dt.AttributeValue{":response": &dt.AttributeValueMemberS{Value: prior}, ":request_id": &dt.AttributeValueMemberS{Value: "earlier-request"}}}}}}); e != nil {
							t.Error(e)
						}
					}
					if e := r.store.Barrier().Finish(r.ctx, l.id); e != nil {
						t.Error(e)
					}
				}
				if got, _, e := l.send(r); e != nil || got != l.reply {
					t.Fatalf("the caller got %q, %v", got, e)
				}
				accepted := fmt.Sprintf("%s-%d", l.operation, r.fake.count(l.operation))
				row := readWriter(t, r.store, l.id)
				if row["launch_state"] != "finished" || row["rejection_code"] != "" || row["launch_request_id"] != accepted || row["launch_response"] == prior || !strings.Contains(row["launch_response"], l.reply) || !r.launchedAt(t, l.id) {
					t.Fatalf("the row does not hold the accepted attempt's outcome (%s): %v", accepted, row)
				}
				if l.operation == "RunTask" && row["task_arn"] != l.reply {
					t.Fatalf("the task's ARN was not kept: %v", row)
				}
			})
		}
	}
}

// A save that fails for a reason other than the registration's state, such
// as throttling, is reported as it is, even when the registration has also
// finished: nothing else is written in its place.
func TestAcceptedLaunchSaveFailureIsReported(t *testing.T) {
	for _, l := range acceptedLaunches() {
		t.Run(l.name, func(t *testing.T) {
			r := newCloseRig(t)
			r.fake.launch = taskNamed("accepted")
			r.fake.before = func(operation string, call int) {
				if operation == l.operation {
					if e := r.store.Barrier().Finish(r.ctx, l.id); e != nil {
						t.Error(e)
					}
				}
			}
			r.store.API = throttledOutcome{r.store.API}
			_, _, e := l.send(r)
			var throttled *smithy.GenericAPIError
			if e == nil || !errors.As(e, &throttled) || maintenance.Conflict(e) {
				t.Fatalf("the throttled save was not reported as it is: %v", e)
			}
			if row := readWriter(t, r.store, l.id); row["launch_state"] != "finished" || row["launch_response"] != "" {
				t.Fatalf("a reply was written after the save failed: %v", row)
			}
		})
	}
}

// throttledOutcome throttles the save of a launch's outcome.
type throttledOutcome struct{ maintenance.API }

func (a throttledOutcome) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, options ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if len(in.TransactItems) == 1 && in.TransactItems[0].Update != nil && strings.HasPrefix(aws.ToString(in.TransactItems[0].Update.UpdateExpression), "SET launch_state=:state") {
		return nil, &smithy.GenericAPIError{Code: "ThrottlingException", Message: "synthetic"}
	}
	return a.API.TransactWriteItems(ctx, in, options...)
}
