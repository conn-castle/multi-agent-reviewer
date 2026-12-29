package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dt "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sfnTypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/smithy-go/middleware"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

func TestNativeReplayAttemptsIntentAndStatusIndependently(t *testing.T) {
	for _, failures := range []string{"intent", "intent-status"} {
		t.Run(failures, func(t *testing.T) {
			store, api := localStore(t)
			ctx := context.Background()
			if e := store.Accept(ctx, Intent{RepositoryID: 1, Repository: "owner/repo", Pull: 1, InstallationID: 3, Delivery: "poison", Kind: "automatic"}); e != nil {
				t.Fatal(e)
			}
			batch := events.SQSEvent{Records: []events.SQSMessage{{MessageId: "saved", Body: `{"kind":"refresh"}`}}}
			if e := store.Record(ctx, "status/saved", batch, nil); e != nil {
				t.Fatal(e)
			}
			visited := map[string]int{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.Header.Get("X-Amz-Target"), "GetParameter") {
					fmt.Fprint(w, `{"Parameter":{"Value":"{\"lifecycleReplayFunction\":\"replay\",\"lifecycleStatusFunction\":\"status\",\"settingsTable\":\"app\"}"}}`)
					return
				}
				var payload map[string]json.RawMessage
				_ = json.NewDecoder(r.Body).Decode(&payload)
				stage := "status"
				if raw := payload["operation"]; raw != nil {
					var op string
					_ = json.Unmarshal(raw, &op)
					stage = strings.TrimPrefix(op, "lifecycle_")
				}
				visited[stage]++
				if stage == "replay" || strings.Contains(failures, stage) {
					w.Header().Set("X-Amz-Function-Error", "Unhandled")
				}
				fmt.Fprint(w, `{}`)
			}))
			defer server.Close()
			cfg := syntheticConfig(server.URL)
			a := &AWS{Store: store, Dynamo: api, SSM: ssm.NewFromConfig(cfg), Lambda: lambda.NewFromConfig(cfg)}
			e := a.Replay(ctx)
			if e == nil || !strings.Contains(e.Error(), "waiting review could not start") {
				t.Fatalf("intent failure omitted: %v", e)
			}
			for _, stage := range []string{"replay", "status"} {
				if visited[stage] != 1 {
					t.Fatalf("%s skipped/starved: %+v", stage, visited)
				}
			}
			if visited["metadata"] != 0 {
				t.Fatalf("Replay should no longer invoke lifecycle_metadata: %+v", visited)
			}
			if strings.Contains(failures, "status") && !strings.Contains(e.Error(), "the saved review status could not be sent") {
				t.Fatalf("independent status failure omitted: %s", e)
			}
			pending, _ := store.Pending(ctx)
			if len(pending) != 1 {
				t.Fatal("failed intent lost")
			}
			rows, _ := store.query(ctx, "status/")
			want := 0
			if strings.Contains(failures, "status") {
				want = 1
			}
			if len(rows) != want {
				t.Fatal("status ack did not follow its own result")
			}
		})
	}
}

func TestNativeLaunchReentryReconcilesExactRequestAndRetainsSuccessAfterExpiry(t *testing.T) {
	for _, kind := range []string{"sfn", "ecs"} {
		for _, first := range []string{"success", "lost-response", "pending"} {
			t.Run(kind+"/"+first, func(t *testing.T) {
				store, api := localStore(t)
				ctx := context.Background()
				var calls atomic.Int32
				machine := "arn:aws:states:us-east-1:111122223333:stateMachine:FixtureMachine4389872B-local"
				task := "arn:aws:ecs:us-east-1:111122223333:task/cluster/task"
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					n := calls.Add(1)
					if n == 1 && first != "success" {
						connection, _, e := w.(http.Hijacker).Hijack()
						if e != nil {
							t.Error(e)
							return
						}
						_ = connection.Close()
						return
					}
					if kind == "sfn" {
						fmt.Fprintf(w, `{"executionArn":%q,"startDate":1}`, executionARNForTest(machine, "same"))
					} else {
						fmt.Fprintf(w, `{"tasks":[{"taskArn":%q}]}`, task)
					}
				}))
				defer server.Close()
				cfg := syntheticConfig(server.URL)
				var launch func() error
				if kind == "sfn" {
					client := sfn.NewFromConfig(cfg)
					in := &sfn.StartExecutionInput{StateMachineArn: aws.String(machine), Name: aws.String("same"), Input: aws.String(`{"exact":true}`)}
					launch = func() error {
						out, e := store.Barrier().StartExecution(ctx, client, in)
						if e == nil && (out == nil || aws.ToString(out.ExecutionArn) != executionARNForTest(machine, "same")) {
							t.Fatal("wrong native execution receipt")
						}
						return e
					}
				} else {
					client := ecs.NewFromConfig(cfg)
					in := &ecs.RunTaskInput{Cluster: aws.String("cluster"), TaskDefinition: aws.String("auth:1"), ClientToken: aws.String(strings.Repeat("a", 64))}
					launch = func() error {
						out, e := store.Barrier().RunTask(ctx, client, in)
						if e == nil && (out == nil || len(out.Tasks) != 1 || aws.ToString(out.Tasks[0].TaskArn) != task) {
							t.Fatal("wrong native task receipt")
						}
						return e
					}
				}
				e := launch()
				if (e != nil) != (first != "success") {
					t.Fatalf("first launch: %v", e)
				}
				writers, e := store.Barrier().Writers(ctx)
				if e != nil || len(writers) != 1 {
					t.Fatal(e)
				}
				owner := writers[0].LaunchOwner
				if first == "pending" {
					_, e = api.UpdateItem(ctx, &dynamodb.UpdateItemInput{TableName: aws.String(store.Table), Key: maintenance.Key("writer/" + writers[0].ID), UpdateExpression: aws.String("SET launch_state=:pending"), ExpressionAttributeValues: map[string]dt.AttributeValue{":pending": maintenance.S("pending")}})
					if e != nil {
						t.Fatal(e)
					}
				}
				if e = launch(); e != nil {
					t.Fatalf("exact reentry failed: %v", e)
				}
				row := readWriter(t, store, writers[0].ID)
				if row["launch_owner"] != owner || row["launch_state"] != "launched" {
					t.Fatal("reentry replaced ownership or failed to reconcile")
				}
				before := calls.Load()
				want := int32(1)
				if first != "success" {
					want = 2
				}
				if before != want {
					t.Fatalf("native duplicate calls %d", before)
				}
				// A genuine retained response can be reused after native idempotency expires.
				_, e = api.UpdateItem(ctx, &dynamodb.UpdateItemInput{TableName: aws.String(store.Table), Key: maintenance.Key("writer/" + writers[0].ID), UpdateExpression: aws.String("SET started=:old"), ExpressionAttributeValues: map[string]dt.AttributeValue{":old": maintenance.N(time.Now().AddDate(-1, 0, 0).Unix())}})
				if e != nil {
					t.Fatal(e)
				}
				if e = store.Barrier().Finish(ctx, writers[0].ID); e != nil {
					t.Fatal(e)
				}
				if e = launch(); e != nil || calls.Load() != before {
					t.Fatalf("finished reentry resubmitted native work: %v", e)
				}
				active, _ := store.Barrier().Writers(ctx)
				if len(active) != 0 {
					t.Fatal("finished receipt remains active writer")
				}
				// Closing admission still fences a cached successful re-entry.
				st, _ := store.Read(ctx)
				next := st
				next.AdmissionOpen = false
				if e = store.Save(ctx, st, next); e != nil {
					t.Fatal(e)
				}
				if e = launch(); e == nil || calls.Load() != before {
					t.Fatal("cached success bypassed admission")
				}
			})
		}
	}
}

func TestUnknownLaunchDoesNotResubmitAfterNativeIdempotencyWindow(t *testing.T) {
	for _, kind := range []string{"sfn", "ecs"} {
		t.Run(kind, func(t *testing.T) {
			store, api := localStore(t)
			ctx := context.Background()
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				connection, _, e := w.(http.Hijacker).Hijack()
				if e != nil {
					t.Error(e)
					return
				}
				_ = connection.Close()
			}))
			defer server.Close()
			cfg := syntheticConfig(server.URL)
			var launch func() error
			if kind == "sfn" {
				client := sfn.NewFromConfig(cfg)
				request := &sfn.StartExecutionInput{StateMachineArn: aws.String("arn:aws:states:us-east-1:111122223333:stateMachine:ReviewMachine49B6703C-local"), Name: aws.String("uncertain"), Input: aws.String(`{}`)}
				launch = func() error { _, e := store.Barrier().StartExecution(ctx, client, request); return e }
			} else {
				client := ecs.NewFromConfig(cfg)
				request := &ecs.RunTaskInput{Cluster: aws.String("cluster"), TaskDefinition: aws.String("auth:1"), ClientToken: aws.String(strings.Repeat("a", 64))}
				launch = func() error { _, e := store.Barrier().RunTask(ctx, client, request); return e }
			}
			if e := launch(); e == nil {
				t.Fatal("lost response was accepted")
			}
			writers, e := store.Barrier().Writers(ctx)
			if e != nil || len(writers) != 1 {
				t.Fatal(e)
			}
			_, e = api.UpdateItem(ctx, &dynamodb.UpdateItemInput{TableName: aws.String(store.Table), Key: maintenance.Key("writer/" + writers[0].ID), UpdateExpression: aws.String("SET started=:old"), ExpressionAttributeValues: map[string]dt.AttributeValue{":old": maintenance.N(time.Now().AddDate(-1, 0, 0).Unix())}})
			if e != nil {
				t.Fatal(e)
			}
			if e = launch(); e == nil || !strings.Contains(e.Error(), "window elapsed") || calls.Load() != 1 {
				t.Fatalf("expired uncertainty resent work: %v calls=%d", e, calls.Load())
			}
			retained, _ := store.Barrier().Writers(ctx)
			if len(retained) != 1 || retained[0].LaunchOwner != writers[0].LaunchOwner {
				t.Fatal("expiry retired uncertain ownership")
			}
		})
	}
}

func TestDocumentedNativeThrottleRejectionsRequireEverySDKAttempt(t *testing.T) {
	for _, code := range []string{"ThrottlingException", "ExecutionLimitExceeded", "UnknownLimitFailure"} {
		for _, mixed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/mixed=%t", code, mixed), func(t *testing.T) {
				store, _ := localStore(t)
				var calls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					n := calls.Add(1)
					w.Header().Set("Content-Type", "application/x-amz-json-1.0")
					if mixed && n == 1 {
						w.WriteHeader(500)
						fmt.Fprint(w, `{"__type":"InternalServerError"}`)
						return
					}
					w.WriteHeader(400)
					fmt.Fprintf(w, `{"__type":%q}`, code)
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
				_, e := store.Barrier().StartExecution(context.Background(), sfn.NewFromConfig(cfg), &sfn.StartExecutionInput{StateMachineArn: aws.String("arn:aws:states:us-east-1:111122223333:stateMachine:ReviewMachine49B6703C-local"), Name: aws.String("throttle"), Input: aws.String(`{}`)})
				if e == nil {
					t.Fatal("rejection claimed success")
				}
				writers, e := store.Barrier().Writers(context.Background())
				if e != nil {
					t.Fatal(e)
				}
				safe := !mixed && code != "UnknownLimitFailure"
				if safe && len(writers) != 0 {
					t.Fatalf("definitive no-launch rejection remains held: %+v", writers)
				}
				if !safe && (len(writers) != 1 || writers[0].LaunchState != "uncertain") {
					t.Fatal("mixed or unknown attempt history was retired")
				}
				if code == "ThrottlingException" && calls.Load() != 2 {
					t.Fatal("complete SDK throttle retry sequence was not exercised")
				}
			})
		}
	}
}

type cancelAfterNativeClaim struct {
	maintenance.API
	cancel context.CancelFunc
}

func (s cancelAfterNativeClaim) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	out, e := s.API.TransactWriteItems(ctx, in, opts...)
	if e == nil {
		for _, item := range in.TransactItems {
			if item.Update != nil && strings.Contains(aws.ToString(item.Update.UpdateExpression), "launch_owner") {
				s.cancel()
				break
			}
		}
	}
	return out, e
}
func TestCancellationBeforeInvokeIsNoSendButAfterSendRemainsHeld(t *testing.T) {
	for _, sent := range []bool{false, true} {
		t.Run(fmt.Sprint(sent), func(t *testing.T) {
			store, api := localStore(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); cancel(); fmt.Fprint(w, `{}`) }))
			defer server.Close()
			barrier := store.Barrier()
			if !sent {
				barrier.API = cancelAfterNativeClaim{API: api, cancel: cancel}
			}
			_, e := barrier.StartExecution(ctx, sfn.NewFromConfig(syntheticConfig(server.URL)), &sfn.StartExecutionInput{StateMachineArn: aws.String("arn:aws:states:us-east-1:111122223333:stateMachine:ReviewMachine49B6703C-local"), Name: aws.String("cancel"), Input: aws.String(`{}`)})
			if e == nil {
				t.Fatal("cancelled launch reported success")
			}
			writers, e := store.Barrier().Writers(context.Background())
			if e != nil {
				t.Fatal(e)
			}
			if !sent && (len(writers) != 0 || calls.Load() != 0) {
				t.Fatal("proved pre-invoke cancellation retained a possible launch")
			}
			if sent && (len(writers) != 1 || writers[0].LaunchState != "uncertain" || calls.Load() != 1) {
				t.Fatal("after-send cancellation erased possible launch")
			}
		})
	}
}

func TestLostResponseReentryUsesAuthoritativeTerminalReceiptWithoutResubmission(t *testing.T) {
	for _, kind := range []string{"sfn", "ecs"} {
		t.Run(kind, func(t *testing.T) {
			store, _ := localStore(t)
			ctx := context.Background()
			var starts atomic.Int32
			machine := "arn:aws:states:us-east-1:111122223333:stateMachine:FixtureMachine4389872B-local"
			cluster := "arn:aws:ecs:us-east-1:111122223333:cluster/local"
			definition := "arn:aws:ecs:us-east-1:111122223333:task-definition/auth:1"
			task := "arn:aws:ecs:us-east-1:111122223333:task/local/auth"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.Header.Get("X-Amz-Target"), "DescribeExecution") {
					fmt.Fprint(w, `{"status":"SUCCEEDED"}`)
					return
				}
				if strings.HasSuffix(r.Header.Get("X-Amz-Target"), "ListTasks") {
					// ECS no longer lists the ended work.
					fmt.Fprint(w, `{"taskArns":[]}`)
					return
				}
				starts.Add(1)
				connection, _, e := w.(http.Hijacker).Hijack()
				if e != nil {
					t.Error(e)
					return
				}
				_ = connection.Close()
			}))
			defer server.Close()
			cfg := syntheticConfig(server.URL)
			sfnClient := sfn.NewFromConfig(cfg)
			ecsClient := ecs.NewFromConfig(cfg)
			request := &sfn.StartExecutionInput{StateMachineArn: aws.String(machine), Name: aws.String("terminal"), Input: aws.String(`{}`)}
			taskRequest := &ecs.RunTaskInput{Cluster: aws.String(cluster), TaskDefinition: aws.String(definition), ClientToken: aws.String(strings.Repeat("a", 64))}
			if kind == "sfn" {
				if _, e := store.Barrier().StartExecution(ctx, sfnClient, request); e == nil {
					t.Fatal("lost response accepted")
				}
			} else {
				if _, e := store.Barrier().RunTask(ctx, ecsClient, taskRequest); e == nil {
					t.Fatal("lost response accepted")
				}
			}
			t.Setenv("MAR_LIFECYCLE_CLUSTER", cluster)
			a := &AWS{Store: store, SFN: sfnClient, ECS: ecsClient, Config: cfg, Cache: Cache{Account: "111122223333"}}
			if kind == "sfn" {
				if e := a.NativeEvent(ctx, events.CloudWatchEvent{Source: "aws.states", Detail: mustJSON(map[string]string{"executionArn": executionARNForTest(machine, "terminal"), "status": "SUCCEEDED"})}); e != nil {
					t.Fatal(e)
				}
				_, e := store.Barrier().StartExecution(ctx, sfnClient, request)
				var exists *sfnTypes.ExecutionAlreadyExists
				if !errors.As(e, &exists) {
					t.Fatalf("retained terminal execution did not produce callers' supported existing-execution result: %v", e)
				}
			} else {
				if e := a.NativeEvent(ctx, events.CloudWatchEvent{Source: "aws.ecs", Detail: mustJSON(map[string]any{"taskArn": task, "clusterArn": cluster, "taskDefinitionArn": definition, "startedBy": strings.Repeat("a", 36), "lastStatus": "STOPPED", "containers": []any{map[string]int{"exitCode": 0}}})}); e != nil {
					t.Fatal(e)
				}
				out, e := store.Barrier().RunTask(ctx, ecsClient, taskRequest)
				if e != nil || out == nil || len(out.Tasks) != 1 || aws.ToString(out.Tasks[0].TaskArn) != task || aws.ToString(out.Tasks[0].LastStatus) != "STOPPED" {
					t.Fatalf("retained native stop identity not returned: %+v %v", out, e)
				}
			}
			if starts.Load() != 1 {
				t.Fatal("terminal reentry resubmitted native work")
			}
			active, e := store.Barrier().Writers(ctx)
			if e != nil || len(active) != 0 {
				t.Fatal("terminal receipt remains active")
			}
		})
	}
}

func TestSDKCancellationImmediatelyBeforeTransportRetainsNoSendProof(t *testing.T) {
	store, _ := localStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(500) }))
	defer server.Close()
	cfg := syntheticConfig(server.URL)
	cfg.APIOptions = append(cfg.APIOptions, func(stack *middleware.Stack) error {
		return stack.Finalize.Add(middleware.FinalizeMiddlewareFunc("SyntheticCancelBeforeTransport", func(ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler) (middleware.FinalizeOutput, middleware.Metadata, error) {
			cancel()
			return next.HandleFinalize(ctx, in)
		}), middleware.After)
	})
	_, e := store.Barrier().StartExecution(ctx, sfn.NewFromConfig(cfg), &sfn.StartExecutionInput{StateMachineArn: aws.String("arn:aws:states:us-east-1:111122223333:stateMachine:ReviewMachine49B6703C-local"), Name: aws.String("unsent"), Input: aws.String(`{}`)})
	if e == nil || calls.Load() != 0 {
		t.Fatalf("before-send cancellation reached native API or reported success: %v calls=%d", e, calls.Load())
	}
	writers, e := store.Barrier().Writers(context.Background())
	if e != nil || len(writers) != 0 {
		t.Fatalf("SDK's explicit no-send attempt remained uncertain: %+v %v", writers, e)
	}
}

func TestIdleReplayLogVolume(t *testing.T) {
	var queries, checks, ssmGets, invokes atomic.Int32
	var wake atomic.Value
	var refuse atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch target := r.Header.Get("X-Amz-Target"); {
		case strings.HasSuffix(target, ".GetItem"):
			var in struct{ Key map[string]map[string]string }
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				t.Error(err)
			}
			if strings.HasSuffix(in.Key["sk"]["S"], "cursor") {
				fmt.Fprint(w, `{}`)
				return
			}
			checks.Add(1)
			fmt.Fprint(w, `{"Item":{"data":{"S":"{\"admission_open\":true}"},"admission_open":{"BOOL":true}}}`)
		case strings.HasSuffix(target, ".Query"):
			queries.Add(1)
			fmt.Fprint(w, `{"Items":[]}`)
		case strings.HasSuffix(target, ".GetParameter"):
			ssmGets.Add(1)
			fmt.Fprint(w, `{"Parameter":{"Value":"{\"lifecycleReplayFunction\":\"replay\",\"lifecycleStatusFunction\":\"status\",\"settingsTable\":\"app\"}"}}`)
		case strings.Contains(r.URL.Path, "/functions/wake/"):
			body, _ := io.ReadAll(r.Body)
			wake.Store(body)
			if r.Header.Get("X-Amz-Invocation-Type") != "Event" {
				t.Error("synchronous replay wake")
			}
		default:
			invokes.Add(1)
			body, _ := io.ReadAll(r.Body)
			if !strings.Contains(r.URL.Path, "/functions/replay/") || r.Header.Get("X-Amz-Invocation-Type") != "Event" || string(body) != `{"operation":"catalog_refresh"}` {
				t.Errorf("unexpected invocation %s %s", r.URL.Path, body)
			}
			if refuse.Load() {
				w.WriteHeader(http.StatusBadRequest)
			}
		}
	}))
	defer server.Close()
	cfg := syntheticConfig(server.URL)
	a := &AWS{Store: Store{API: dynamodb.NewFromConfig(cfg), Table: "fixture"}, SSM: ssm.NewFromConfig(cfg), Lambda: lambda.NewFromConfig(cfg)}
	logs := logbudgettest.Capture(t, "lifecycle-replay")
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: logbudget.RequestID})
	if _, err := logctxtest.Invoke(t, ctx, logctx.Lambda(a.Replay), nil); err != nil || queries.Load() != 2 || checks.Load() < 2 || ssmGets.Load() != 0 || invokes.Load() != 0 {
		t.Fatalf("Replay: intent and status queries=%d gate reads=%d ssm=%d invokes=%d err=%v", queries.Load(), checks.Load(), ssmGets.Load(), invokes.Load(), err)
	}
	// ReplaySchedule runs once per day and idle Replay makes zero SSM or Lambda calls.
	logbudgettest.Shared(t, "idle Replay timer", 1, 1, logs.Bytes())

	a.ReplayFunction = "wake"
	for i, kick := range []func(context.Context) error{a.Updater().KickReplay, a.Controller("").KickReplay} {
		refused := i == 0
		refuse.Store(refused)
		err := kick(ctx)
		payload, _ := wake.Swap([]byte(nil)).([]byte)
		if err != nil || len(payload) == 0 {
			t.Fatalf("missing replay wake: %v", err)
		}
		if err := a.ReplayEvent(ctx, payload); (err != nil) != refused || invokes.Swap(0) != 1 {
			t.Fatalf("reopened, refused=%v: %v", refused, err)
		}
	}
}

func TestDeliveryReceiptSetsThirtyDayTTLWithoutExpiringIntents(t *testing.T) {
	store, api := localStore(t)
	ctx := context.Background()
	i := Intent{RepositoryID: 1, Repository: "owner/repo", Pull: 2, InstallationID: 3, SenderID: 4, Delivery: "ttl-check-delivery", Kind: "manual"}
	if e := store.Accept(ctx, i); e != nil {
		t.Fatal(e)
	}
	deliv, e := api.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(store.Table), Key: maintenance.Key("delivery/" + fingerprint(i.Delivery)), ConsistentRead: aws.Bool(true)})
	if e != nil {
		t.Fatal(e)
	}
	ttlAttr, ok := deliv.Item["expires"].(*dt.AttributeValueMemberN)
	if !ok {
		t.Fatalf("delivery/ missing expires attribute: %+v", deliv.Item)
	}
	var expires int64
	fmt.Sscan(ttlAttr.Value, &expires)
	wantMin := time.Now().Add(29 * 24 * time.Hour).Unix()
	wantMax := time.Now().Add(31 * 24 * time.Hour).Unix()
	if expires < wantMin || expires > wantMax {
		t.Fatalf("delivery/ expires = %d, want in [%d, %d]", expires, wantMin, wantMax)
	}
	intentItem, e := api.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(store.Table), Key: maintenance.Key(i.key()), ConsistentRead: aws.Bool(true)})
	if e != nil {
		t.Fatal(e)
	}
	if _, hasTTL := intentItem.Item["expires"]; hasTTL {
		t.Fatalf("intent/ must not have expires attribute: %+v", intentItem.Item)
	}
}

// A skipped Check stays clickable indefinitely, so its one-request receipt
// must outlive the 30-day TTL that bounds ordinary deliveries.
func TestAcceptOnceReceiptNeverExpiresAndRefusesAnotherRequest(t *testing.T) {
	store, api := localStore(t)
	ctx := context.Background()
	i := Intent{RepositoryID: 1, Repository: "owner/repo", Pull: 2, InstallationID: 3, SenderID: 4, Delivery: "skipped-check-delivery", Kind: "manual"}
	if e := store.AcceptOnce(ctx, i); e != nil {
		t.Fatal(e)
	}
	deliv, e := api.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(store.Table), Key: maintenance.Key("delivery/" + fingerprint(i.Delivery)), ConsistentRead: aws.Bool(true)})
	if e != nil {
		t.Fatal(e)
	}
	if len(deliv.Item) == 0 {
		t.Fatal("delivery receipt was not written")
	}
	if _, hasTTL := deliv.Item["expires"]; hasTTL {
		t.Fatalf("one-request receipt must not expire: %+v", deliv.Item)
	}
	other := i
	other.SenderID = 5
	if e := store.AcceptOnce(ctx, other); !errors.Is(e, ErrDeliveryConflict) {
		t.Fatalf("second sender err=%v, want ErrDeliveryConflict", e)
	}
}

func TestReplayCursorsTolerateConcurrentErrStaleAndStatusConflict(t *testing.T) {
	store, api := localStore(t)
	ctx := context.Background()
	for n := 1; n <= 3; n++ {
		if e := store.Accept(ctx, Intent{RepositoryID: int64(n), Repository: "owner/repo", Pull: 1, InstallationID: 3, Delivery: fmt.Sprintf("stale-%d", n), Kind: "automatic"}); e != nil {
			t.Fatal(e)
		}
	}
	var visited []int64
	raced := false
	err := store.Replay(ctx, func(ctx context.Context, i Intent) error {
		visited = append(visited, i.RepositoryID)
		if !raced {
			raced = true
			// Concurrent invocation advances replay-cursor while this loop runs.
			if e := store.Record(ctx, "replay-cursor", struct{ Key string }{Key: "intent/2/1"}, struct{ Key string }{Key: i.key()}); e != nil {
				t.Errorf("concurrent cursor advance: %v", e)
			}
		}
		return nil
	})
	if err != nil || len(visited) != 3 {
		t.Fatalf("Replay aborted on ErrStale: visited=%v err=%v", visited, err)
	}
	if pending, e := store.Pending(ctx); e != nil || len(pending) != 0 {
		t.Fatalf("pending remained after ErrStale recovery: %+v %v", pending, e)
	}

	// Status replay tolerates status-replay-cursor ErrStale and concurrent status/ deletion when writers_open.
	for n := 1; n <= 2; n++ {
		batch := events.SQSEvent{Records: []events.SQSMessage{{MessageId: fmt.Sprint(n), Body: `{"kind":"refresh"}`}}}
		if e := store.Record(ctx, fmt.Sprintf("status/%d", n), batch, nil); e != nil {
			t.Fatal(e)
		}
	}
	var statusInvokes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.Header.Get("X-Amz-Target"), "GetParameter") {
			fmt.Fprint(w, `{"Parameter":{"Value":"{\"lifecycleStatusFunction\":\"status\"}"}}`)
			return
		}
		n := statusInvokes.Add(1)
		if n == 1 {
			// Concurrent replay advances status-replay-cursor and deletes status/1 before we delete it.
			_ = store.Record(ctx, "status-replay-cursor", struct{ Key string }{Key: "status/2"}, struct{ Key string }{Key: "status/1"})
			_, _ = api.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String(store.Table), Key: maintenance.Key("status/1")})
		}
		fmt.Fprint(w, `{}`)
	}))
	defer server.Close()
	cfg := syntheticConfig(server.URL)
	a := &AWS{Store: store, Dynamo: api, SSM: ssm.NewFromConfig(cfg), Lambda: lambda.NewFromConfig(cfg)}
	if e := a.replayStatus(ctx); e != nil {
		t.Fatalf("replayStatus failed on concurrent ErrStale/delete: %v", e)
	}
	if statusInvokes.Load() != 2 {
		t.Fatalf("statusInvokes = %d, want 2", statusInvokes.Load())
	}
	if rows, e := store.query(ctx, "status/"); e != nil || len(rows) != 0 {
		t.Fatalf("status rows remaining: %d %v", len(rows), e)
	}
}

func TestReplayClaimPollingAndDelayedSelfRequeueCap(t *testing.T) {
	oldBackoff := replayClaimBackoff
	oldDelay := pendingRequeueDelay
	replayClaimBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	pendingRequeueDelay = func(int) time.Duration { return time.Millisecond }
	t.Cleanup(func() {
		replayClaimBackoff = oldBackoff
		pendingRequeueDelay = oldDelay
	})

	t.Run("claim-appears-during-polling", func(t *testing.T) {
		store, _ := localStore(t)
		ctx := context.Background()
		if e := store.Accept(ctx, Intent{RepositoryID: 7, Repository: "owner/repo", Pull: 3, InstallationID: 3, Delivery: "claim-poll", Kind: "automatic"}); e != nil {
			t.Fatal(e)
		}
		var claimReads, requeues atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch target := r.Header.Get("X-Amz-Target"); {
			case strings.HasSuffix(target, ".GetItem"):
				var in struct{ TableName string }
				_ = json.NewDecoder(r.Body).Decode(&in)
				if in.TableName == "app" {
					if claimReads.Add(1) >= 2 {
						fmt.Fprint(w, `{"Item":{"pk":{"S":"review-progress"}}}`)
						return
					}
					fmt.Fprint(w, `{}`)
					return
				}
				// Forward lifecycle table reads to local DynamoDB? Not needed here if we use separate Dynamo clients.
			case strings.HasSuffix(target, ".GetParameter"):
				fmt.Fprint(w, `{"Parameter":{"Value":"{\"lifecycleReplayFunction\":\"app-replay\",\"lifecycleStatusFunction\":\"status\",\"settingsTable\":\"app\"}"}}`)
			default:
				if strings.Contains(r.URL.Path, "app-replay") {
					fmt.Fprint(w, `{"skipped":false,"run_id":"run1234567890123","repository_id":7,"pull":3}`)
					return
				}
				requeues.Add(1)
				fmt.Fprint(w, `{}`)
			}
		}))
		defer server.Close()
		cfg := syntheticConfig(server.URL)
		appDynamo := dynamodb.NewFromConfig(cfg)
		// Wait: a.Dynamo is used for BOTH claim GetItem AND replayStatus Delete! When status/ is empty, replayStatus skips Dynamo TransactWriteItems.
		a := &AWS{Store: store, Dynamo: appDynamo, SSM: ssm.NewFromConfig(cfg), Lambda: lambda.NewFromConfig(cfg), ReplayFunction: "arn:aws:lambda:us-east-1:111122223333:function:MultiAgentReviewerLifecycle-Replay:active"}
		if e := a.ReplayEvent(ctx, json.RawMessage(`{}`)); e != nil {
			t.Fatalf("claim polling did not succeed on pass 1: %v", e)
		}
		if claimReads.Load() != 2 || requeues.Load() != 0 {
			t.Fatalf("claimReads=%d requeues=%d, want 2 and 0", claimReads.Load(), requeues.Load())
		}
		if pending, e := store.Pending(ctx); e != nil || len(pending) != 0 {
			t.Fatalf("claimed intent was not acknowledged: %+v %v", pending, e)
		}
	})

	t.Run("delayed-requeue-and-attempt-cap", func(t *testing.T) {
		store, _ := localStore(t)
		ctx := context.Background()
		if e := store.Accept(ctx, Intent{RepositoryID: 8, Repository: "owner/repo", Pull: 4, InstallationID: 3, Delivery: "pending-cap", Kind: "automatic"}); e != nil {
			t.Fatal(e)
		}
		var requeueAttempts []int
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch target := r.Header.Get("X-Amz-Target"); {
			case strings.HasSuffix(target, ".GetItem"):
				fmt.Fprint(w, `{}`)
			case strings.HasSuffix(target, ".GetParameter"):
				fmt.Fprint(w, `{"Parameter":{"Value":"{\"lifecycleReplayFunction\":\"app-replay\",\"lifecycleStatusFunction\":\"status\",\"settingsTable\":\"app\"}"}}`)
			default:
				if strings.Contains(r.URL.Path, "app-replay") {
					fmt.Fprint(w, `{"skipped":false,"run_id":"run1234567890123","repository_id":8,"pull":4}`)
					return
				}
				var payload struct {
					Attempt int `json:"attempt"`
				}
				_ = json.NewDecoder(r.Body).Decode(&payload)
				requeueAttempts = append(requeueAttempts, payload.Attempt)
				fmt.Fprint(w, `{}`)
			}
		}))
		defer server.Close()
		cfg := syntheticConfig(server.URL)
		a := &AWS{Store: store, Dynamo: dynamodb.NewFromConfig(cfg), SSM: ssm.NewFromConfig(cfg), Lambda: lambda.NewFromConfig(cfg), ReplayFunction: "arn:aws:lambda:us-east-1:111122223333:function:MultiAgentReviewerLifecycle-Replay:active"}
		for attempt := 0; attempt <= maxPendingRequeueAttempts; attempt++ {
			if e := a.ReplayEvent(ctx, mustJSON(map[string]int{"attempt": attempt})); e != nil {
				t.Fatalf("attempt %d failed: %v", attempt, e)
			}
		}
		if len(requeueAttempts) != 3 || requeueAttempts[0] != 1 || requeueAttempts[1] != 2 || requeueAttempts[2] != 3 {
			t.Fatalf("requeueAttempts = %v, want [1 2 3] (capped at attempt 3)", requeueAttempts)
		}
	})
}
