package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/cfn"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dt "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	et "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

func readWriter(t *testing.T, store Store, id string) map[string]string {
	t.Helper()
	out, e := store.API.GetItem(context.Background(), &dynamodb.GetItemInput{TableName: aws.String(store.Table), Key: maintenance.Key("writer/" + id), ConsistentRead: aws.Bool(true)})
	if e != nil {
		t.Fatalf("retained launch row read failed: %v", e)
	}
	if out == nil || len(out.Item) == 0 {
		out, e = store.API.GetItem(context.Background(), &dynamodb.GetItemInput{TableName: aws.String(store.Table), Key: maintenance.Key("finished/" + id), ConsistentRead: aws.Bool(true)})
		if e != nil {
			t.Fatalf("retained launch row read failed: %v", e)
		}
	}
	if out == nil || len(out.Item) == 0 {
		t.Fatalf("retained launch row missing: %v", e)
	}
	row := map[string]string{}
	for k, v := range out.Item {
		if text, ok := v.(*dt.AttributeValueMemberS); ok {
			row[k] = text.Value
		}
	}
	return row
}

func TestConfiguredExecutionRejectionDoesNotBlockDrain(t *testing.T) {
	for _, code := range []string{"AccessDeniedException", "InvalidExecutionInput"} {
		t.Run(code, func(t *testing.T) {
			store, _ := localStore(t)
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/x-amz-json-1.0")
				w.Header().Set("X-Amzn-Requestid", "authoritative-rejection")
				w.WriteHeader(400)
				fmt.Fprintf(w, `{"__type":%q,"message":"synthetic rejection"}`, code)
			}))
			defer server.Close()
			machine := "arn:aws:states:us-east-1:111122223333:stateMachine:review"
			cfg := maintenance.Configure(syntheticConfig(os.Getenv("MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT")), store.Table)
			cfg.BaseEndpoint = aws.String(server.URL)
			client := sfn.NewFromConfig(cfg)
			in := &sfn.StartExecutionInput{StateMachineArn: aws.String(machine), Name: aws.String("rejected"), Input: aws.String(`{"run_id":"exact-input"}`)}
			_, e := client.StartExecution(context.Background(), in)
			if e == nil || calls.Load() != 1 {
				t.Fatalf("real rejected native start not reached: %v calls=%d", e, calls.Load())
			}
			row := readWriter(t, store, maintenance.ExecutionWriterID(executionARNForTest(machine, "rejected")))
			if row["launch_state"] != "rejected" || row["rejection_code"] != code || !strings.Contains(row["launch_request"], "exact-input") || row["pin"] == "" {
				t.Fatalf("no authoritative exact rejection receipt: %+v", row)
			}
			if fence, e := store.Barrier().FenceExecution(context.Background(), in); len(fence) == 0 || e != nil {
				t.Fatalf("rejected execution treated as launched: %v", e)
			}
			writers, e := store.Barrier().Writers(context.Background())
			if e != nil || len(writers) != 0 {
				t.Fatalf("nonlaunched execution kept drain blocked: %+v %v", writers, e)
			}
			before, _ := store.Read(context.Background())
			after := before
			after.AdmissionOpen = false
			after.WritersOpen = false
			after.Operation = &Operation{ID: strings.Repeat("e", 64), Execution: "update-execution", Phase: "running", Step: "pause"}
			if e = store.Save(context.Background(), before, after); e != nil {
				t.Fatal(e)
			}
			native := &AWS{Store: store}
			if done, _, e := native.Drain(context.Background()); e != nil || !done {
				t.Fatalf("rejected launch blocked drain: %v %v", done, e)
			}
			if calls.Load() != 1 {
				t.Fatal("no-launch proof depended on missing-execution lookup")
			}
		})
	}
}
func executionARNForTest(machine, name string) string {
	return strings.Replace(machine, ":stateMachine:", ":execution:", 1) + ":" + name
}

func TestAmbiguousSDKAttemptBeforeRejectionRetainsExactLaunchAndCannotBeRetiredByRetry(t *testing.T) {
	for _, failure := range []string{"server-error", "lost-response"} {
		t.Run(failure, func(t *testing.T) {
			store, _ := localStore(t)
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				w.Header().Set("Content-Type", "application/x-amz-json-1.0")
				if n == 1 {
					if failure == "lost-response" {
						connection, _, e := w.(http.Hijacker).Hijack()
						if e != nil {
							t.Error(e)
							return
						}
						_ = connection.Close()
						return
					}
					w.WriteHeader(500)
					fmt.Fprint(w, `{"__type":"InternalServerError","message":"synthetic lost result"}`)
				} else {
					w.WriteHeader(400)
					fmt.Fprint(w, `{"__type":"AccessDeniedException","message":"synthetic later denial"}`)
				}
			}))
			defer server.Close()
			cfg := syntheticConfig(server.URL)
			cfg.RetryMaxAttempts = 2
			cfg.Retryer = func() aws.Retryer {
				return retry.NewStandard(func(o *retry.StandardOptions) {
					o.MaxAttempts = 2
					o.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
				})
			}
			client := sfn.NewFromConfig(cfg)
			request := &sfn.StartExecutionInput{StateMachineArn: aws.String("arn:aws:states:us-east-1:111122223333:stateMachine:review"), Name: aws.String("ambiguous"), Input: aws.String(`{"run_id":"exact-input"}`)}
			if _, e := store.Barrier().StartExecution(context.Background(), client, request); e == nil || !strings.Contains(e.Error(), "unconfirmed") {
				t.Fatalf("ambiguous launch not retained: %v", e)
			}
			writers, e := store.Barrier().Writers(context.Background())
			if e != nil || len(writers) != 1 || writers[0].LaunchState != "uncertain" || !strings.Contains(writers[0].Request, "exact-input") {
				t.Fatalf("ambiguous SDK history was treated as rejection: %+v %v", writers, e)
			}
			if calls.Load() != 2 {
				t.Fatalf("SDK retry scenario not exercised: %d", calls.Load())
			}
			if _, e = store.Barrier().StartExecution(context.Background(), client, request); e == nil {
				t.Fatal("unconfirmed predecessor accepted another native attempt")
			}
			if calls.Load() != 3 {
				t.Fatal("exact idempotent re-entry did not reach the SDK")
			}
			retained, e := store.Barrier().Writers(context.Background())
			if e != nil || len(retained) != 1 || retained[0].LaunchState != "uncertain" || retained[0].LaunchOwner != writers[0].LaunchOwner || retained[0].Request != writers[0].Request {
				t.Fatalf("later rejection cleared or replaced the earlier possible launch: %+v %v", retained, e)
			}
		})
	}

}

func TestConfiguredECSLaunchPersistsDefinitiveNoTaskRejectionAndKeepsPartialLaunch(t *testing.T) {
	for _, scenario := range []string{"denied", "failures", "partial", "invalid"} {
		t.Run(scenario, func(t *testing.T) {
			store, _ := localStore(t)
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/x-amz-json-1.1")
				switch scenario {
				case "denied":
					w.WriteHeader(400)
					fmt.Fprint(w, `{"__type":"AccessDeniedException","message":"synthetic denied"}`)
				case "failures":
					fmt.Fprint(w, `{"tasks":[],"failures":[{"reason":"RESOURCE:MEMORY"}]}`)
				case "partial":
					fmt.Fprint(w, `{"tasks":[{"taskArn":"arn:aws:ecs:us-east-1:111122223333:task/cluster/task"}],"failures":[{"reason":"RESOURCE:MEMORY"}]}`)
				}
			}))
			defer server.Close()
			cfg := maintenance.Configure(syntheticConfig(os.Getenv("MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT")), store.Table)
			cfg.BaseEndpoint = aws.String(server.URL)
			client := ecs.NewFromConfig(cfg)
			request := &ecs.RunTaskInput{Cluster: aws.String("cluster"), TaskDefinition: aws.String("auth:1"), ClientToken: aws.String(strings.Repeat("c", 64)), Overrides: &et.TaskOverride{ContainerOverrides: []et.ContainerOverride{{Name: aws.String("host")}}}}
			if scenario == "invalid" {
				request.NetworkConfiguration = &et.NetworkConfiguration{AwsvpcConfiguration: &et.AwsVpcConfiguration{}}
			}
			_, e := client.RunTask(context.Background(), request)
			writers, read := store.Barrier().Writers(context.Background())
			if read != nil {
				t.Fatal(read)
			}
			sum := sha256.Sum256([]byte("cluster" + strings.Repeat("c", 64)))
			row := readWriter(t, store, "ecs-"+hex.EncodeToString(sum[:]))
			if scenario == "invalid" {
				if calls.Load() != 0 || row["rejection_code"] != "InvalidParams" {
					t.Fatal("SDK validation rejection did not retain no-launch proof")
				}
			} else if calls.Load() != 1 {
				t.Fatalf("native SDK boundary not exercised: %d", calls.Load())
			}
			if scenario == "partial" {
				if e != nil || len(writers) != 1 || writers[0].TaskARN == "" || row["launch_state"] != "launched" {
					t.Fatalf("partial launch was retired: %+v %v", writers, e)
				}
			} else if e == nil || len(writers) != 0 || row["launch_state"] != "rejected" || !strings.Contains(row["launch_request"], "auth:1") {
				t.Fatalf("definite ECS rejection blocked drain or lost identity: %+v %v", writers, e)
			}
		})
	}
}

func TestSchemaLaunchRejectionIsRetainedWithoutLookingForANeverStartedTask(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	before, _ := store.Read(ctx)
	after := before
	after.Binding.Setup = true
	if e := store.Save(ctx, before, after); e != nil {
		t.Fatal(e)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if !strings.HasSuffix(r.Header.Get("X-Amz-Target"), "RunTask") {
			t.Error("schema rejection queried native task absence")
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		w.WriteHeader(400)
		fmt.Fprint(w, `{"__type":"InvalidParameterException","message":"synthetic invalid task request"}`)
	}))
	defer server.Close()
	a := &AWS{Store: store, ECS: ecs.NewFromConfig(syntheticConfig(server.URL))}
	event := cfn.Event{RequestType: cfn.RequestCreate, StackID: before.Binding.AppStack, RequestID: "schema-rejected", ResourceProperties: map[string]interface{}{"SQLTask": string(mustJSON(SQLTask{Cluster: "cluster", Definition: "schema:1", Subnets: []string{"subnet"}, SecurityGroups: []string{"sg"}})), "ManagementCode": "synthetic-pin"}}
	if _, _, e := a.SchemaProvision(ctx, event); e == nil {
		t.Fatal("rejected schema launch reported success")
	}
	var receipt provisionTask
	if e := store.get(ctx, "provision/"+fingerprint(event.StackID+event.RequestID), &receipt); e != nil || receipt.Rejection != "InvalidParameterException" || receipt.LaunchInput == "" {
		t.Fatalf("schema rejection proof missing: %+v %v", receipt, e)
	}
	if calls.Load() != 1 {
		t.Fatalf("schema rejection made %d native calls", calls.Load())
	}
}

type closeBeforeClaim struct {
	maintenance.API
	close func()
}

func (s closeBeforeClaim) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, options ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	for _, item := range in.TransactItems {
		if item.Update != nil && strings.Contains(aws.ToString(item.Update.UpdateExpression), "launch_owner") {
			s.close()
			break
		}
	}
	return s.API.TransactWriteItems(ctx, in, options...)
}

// afterListing runs once Drain has listed the open writers.
type afterListing struct {
	maintenance.API
	run func()
}

func (s afterListing) Query(ctx context.Context, in *dynamodb.QueryInput, options ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	out, e := s.API.Query(ctx, in, options...)
	s.run()
	return out, e
}
func TestAdmissionClosureFencesPreparedLaunchWithoutLeaseOrNativeListing(t *testing.T) {
	store, api := localStore(t)
	ctx := context.Background()
	var nativeCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nativeCalls.Add(1)
		t.Error("closed admission allowed native launch")
		w.WriteHeader(500)
	}))
	defer server.Close()
	barrier := maintenance.Store{Table: store.Table, API: closeBeforeClaim{API: api, close: func() {
		before, e := store.Read(ctx)
		if e != nil {
			t.Fatal(e)
		}
		after := before
		after.AdmissionOpen = false
		if e = store.Save(ctx, before, after); e != nil {
			t.Fatal(e)
		}
	}}}
	request := &sfn.StartExecutionInput{StateMachineArn: aws.String("arn:aws:states:us-east-1:111122223333:stateMachine:review"), Name: aws.String("closed-before-launch"), Input: aws.String(`{}`)}
	if _, e := barrier.StartExecution(ctx, sfn.NewFromConfig(syntheticConfig(server.URL)), request); e == nil {
		t.Fatal("admission closure failed to fence launch")
	}
	// A replacement that found the launch still prepared must not settle it
	// between Drain's listing and its rejection.
	fence, e := store.Barrier().FenceExecution(ctx, request)
	if e != nil || len(fence) == 0 {
		t.Fatalf("prepared launch has no fence: %v", e)
	}
	draining := store
	draining.API = afterListing{API: api, run: func() {
		if _, e := api.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: fence}); !maintenance.Conflict(e) {
			t.Errorf("fence after admission closed: %v", e)
		}
	}}
	if done, _, e := (&AWS{Store: draining}).Drain(ctx); e != nil || !done {
		t.Fatalf("unlaunched prepared registration trapped drain: %v %v", done, e)
	}
	writers, e := store.Barrier().Writers(ctx)
	if e != nil || len(writers) != 0 || nativeCalls.Load() != 0 {
		t.Fatal("no-launch fence depended on a native observation or lease")
	}
}

func TestDefinitiveRejectionAllowsAnExactRequestRetryAfterPermissionRepair(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	var calls atomic.Int32
	machine := "arn:aws:states:us-east-1:111122223333:stateMachine:review"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		if calls.Add(1) == 1 {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"__type":"AccessDeniedException","message":"synthetic denied"}`)
			return
		}
		fmt.Fprintf(w, `{"executionArn":%q,"startDate":1}`, executionARNForTest(machine, "repair"))
	}))
	defer server.Close()
	client := sfn.NewFromConfig(syntheticConfig(server.URL))
	request := &sfn.StartExecutionInput{StateMachineArn: aws.String(machine), Name: aws.String("repair"), Input: aws.String(`{"exact":"request"}`)}
	if _, e := store.Barrier().StartExecution(ctx, client, request); e == nil {
		t.Fatal("rejection claimed success")
	}
	if out, e := store.Barrier().StartExecution(ctx, client, request); e != nil || out == nil || aws.ToString(out.ExecutionArn) != executionARNForTest(machine, "repair") {
		t.Fatalf("authoritative no-launch receipt trapped exact repaired retry: %+v %v", out, e)
	}
	writers, e := store.Barrier().Writers(ctx)
	if e != nil || len(writers) != 1 || writers[0].LaunchState != "launched" || calls.Load() != 2 {
		t.Fatalf("repaired retry lost native ownership: %+v %v", writers, e)
	}
}
