package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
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
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

func TestNativeAttemptCoverageRequiresStopsIncludingSucceeded(t *testing.T) {
	for _, scenario := range []string{"succeeded-live", "caught-timeout-succeeded", "capacity-retry", "failed-submit-capacity", "failed-submit-unknown"} {
		t.Run(scenario, func(t *testing.T) {
			store, _ := localStore(t)
			ctx := context.Background()
			execution := "arn:aws:states:us-east-1:111122223333:execution:ReviewMachine49B6703C-local:review"
			cluster := "arn:aws:ecs:us-east-1:111122223333:cluster/MultiAgentReviewer-local"
			t.Setenv("MAR_LIFECYCLE_CLUSTER", cluster)
			definition := "arn:aws:ecs:us-east-1:111122223333:task-definition/reviewer:1"
			task := "arn:aws:ecs:us-east-1:111122223333:task/MultiAgentReviewer-local/task"
			scheduled := float64(time.Now().Add(-time.Minute).Unix())
			params := string(mustJSON(map[string]any{"Cluster": cluster, "TaskDefinition": definition, "Group": execution}))
			event := func(id, previous int, kind string, details any) map[string]any {
				return map[string]any{"id": id, "previousEventId": previous, "timestamp": scheduled + float64(id), "type": kind, strings.ToLower(kind[:1]) + kind[1:] + "EventDetails": details}
			}
			history := []any{event(1, 0, "ExecutionStarted", map[string]any{"input": "{}"}), event(2, 1, "TaskScheduled", map[string]any{"resourceType": "ecs", "resource": "runTask.sync", "parameters": params})}
			submitted := string(mustJSON(map[string]any{"Tasks": []any{map[string]string{"TaskArn": task}}}))
			switch scenario {
			case "capacity-retry":
				history = append(history, event(3, 2, "TaskSubmitFailed", map[string]any{"resourceType": "ecs", "error": "AmazonECS.Unknown", "cause": `{"Tasks":[],"Failures":[{"Reason":"RESOURCE:MEMORY"}]}`}), event(4, 3, "TaskScheduled", map[string]any{"resourceType": "ecs", "resource": "runTask.sync", "parameters": params}), event(5, 4, "TaskSubmitted", map[string]any{"resourceType": "ecs", "output": submitted}))
			case "failed-submit-capacity", "failed-submit-unknown":
				cause := `{"Tasks":[],"Failures":[{"Reason":"RESOURCE:MEMORY"}]}`
				code := "AmazonECS.Unknown"
				if scenario == "failed-submit-unknown" {
					cause = "response lost"
					code = "ECS.ServerException"
				}
				history = append(history, event(3, 2, "TaskSubmitFailed", map[string]any{"resourceType": "ecs", "error": code, "cause": cause}))
			default:
				details := map[string]any{"resourceType": "ecs", "output": submitted}
				history = append(history, event(3, 2, "TaskSubmitted", details))
				if scenario == "caught-timeout-succeeded" {
					history = append(history, event(4, 3, "TaskTimedOut", map[string]any{"resourceType": "ecs", "error": "States.Timeout"}))
				}
			}
			var expired atomic.Bool
			var describes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if expired.Load() {
					t.Error("retained drain consulted expired native APIs")
					w.WriteHeader(410)
					return
				}
				target := r.Header.Get("X-Amz-Target")
				switch {
				case strings.HasSuffix(target, "GetExecutionHistory"):
					_ = json.NewEncoder(w).Encode(map[string]any{"events": history})
				case strings.HasSuffix(target, "DescribeTasks"):
					describes.Add(1)
					fmt.Fprintf(w, `{"tasks":[{"taskArn":%q,"lastStatus":"RUNNING"}]}`, task)
				default:
					t.Errorf("unexpected native call %s", target)
					w.WriteHeader(400)
				}
			}))
			defer server.Close()
			cfg := syntheticConfig(server.URL)
			a := &AWS{Store: store, Config: cfg, Cache: memoryRecovery(), SFN: sfn.NewFromConfig(cfg), ECS: ecs.NewFromConfig(cfg)}
			id := "sfn-" + fingerprint(execution)
			if e := store.Barrier().Register(ctx, maintenance.Writer{ID: id, Kind: "sfn", Native: execution}, true); e != nil {
				t.Fatal(e)
			}
			status := "SUCCEEDED"
			if strings.HasPrefix(scenario, "failed-submit") {
				status = "FAILED"
			}
			detail := mustJSON(map[string]string{"executionArn": execution, "status": status})
			if e := a.NativeEvent(ctx, events.CloudWatchEvent{Source: "aws.states", Detail: detail}); e != nil {
				t.Fatal(e)
			}
			st, _ := store.Read(ctx)
			done, e := a.Drain(ctx, st)
			if scenario == "failed-submit-capacity" {
				if e != nil || !done {
					t.Fatalf("definitive no-task attempt blocked drain: %v %v", done, e)
				}
				return
			}
			if done {
				t.Fatal("terminal workflow authorized drain without complete stop coverage")
			}
			if scenario == "failed-submit-unknown" {
				if e == nil {
					t.Fatal("ambiguous submit lacks actionable blocker")
				}
				return
			}
			if e != nil || describes.Load() == 0 {
				t.Fatalf("successful workflow skipped live task inspection: %v", e)
			}
			// Preserve the actual task's Group alongside its exact native identity.
			stopped := mustJSON(map[string]any{"taskArn": task, "group": execution, "clusterArn": cluster, "taskDefinitionArn": definition, "lastStatus": "STOPPED", "containers": []any{map[string]int{"exitCode": 0}}})
			if e := a.NativeEvent(ctx, events.CloudWatchEvent{Source: "aws.ecs", Detail: stopped}); e != nil {
				t.Fatal(e)
			}
			expired.Store(true)
			done, e = a.Drain(ctx, st)
			if e != nil || !done {
				t.Fatalf("retained complete attempt/task coverage failed after retention: %v %v", done, e)
			}
			receipt, ok, e := a.receipt(ctx, task)
			if e != nil || !ok || receipt.Group != execution {
				t.Fatalf("native Group lost: %+v %v", receipt, e)
			}
		})
	}
}

func TestNativeReplayAttemptsIntentStatusAndMetadataIndependently(t *testing.T) {
	for _, failures := range []string{"intent", "intent-status", "intent-metadata", "intent-status-metadata"} {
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
			e := a.Replay(ctx, "")
			if e == nil || !strings.Contains(e.Error(), "eligibility/start failed") {
				t.Fatalf("intent failure omitted: %v", e)
			}
			for _, stage := range []string{"replay", "status", "metadata"} {
				if visited[stage] != 1 {
					t.Fatalf("%s skipped/starved: %+v", stage, visited)
				}
			}
			for _, stage := range []string{"status", "metadata"} {
				if strings.Contains(failures, stage) {
					want := "saved status replay failed"
					if stage == "metadata" {
						want = "version reporting failed"
					}
					if !strings.Contains(e.Error(), want) {
						t.Fatalf("independent failure omitted: %s", e)
					}
				}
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

func TestApplyFailureBeforeMutationExplainsUnchangedReleaseAndKeepsApprovedActions(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	before, _ := store.Read(ctx)
	after := before
	after.AdmissionOpen = false
	after.WritersOpen = false
	after.Operation = &Operation{ID: strings.Repeat("e", 64), Execution: "saved-execution", Phase: "apply_failed", Hold: true, Target: fixtureCandidate().Pinned()}
	if e := store.Save(ctx, before, after); e != nil {
		t.Fatal(e)
	}
	page := HTTP{Controller: Controller{Store: store}}
	recorder := httptest.NewRecorder()
	page.Serve(recorder, httptest.NewRequest("GET", "https://lifecycle.test/", nil), Actor{ID: 1})
	body := recorder.Body.String()
	for _, want := range []string{"No release changes have begun.", "Resume update", "Prepare update", "Update MAR", "Verify and reopen"} {
		if !strings.Contains(body, want) {
			t.Fatalf("pre-mutation failure omits %q", want)
		}
	}
	if recorder.Code != 200 || strings.Contains(body, "Cancel update") {
		t.Fatal("failed update must offer resume without Cancel UI", recorder.Code)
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
				if strings.HasSuffix(r.Header.Get("X-Amz-Target"), "GetExecutionHistory") {
					fmt.Fprint(w, `{"events":[{"id":1,"type":"ExecutionStarted","executionStartedEventDetails":{"input":"{}"}}]}`)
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
			a := &AWS{Store: store, SFN: sfnClient, Config: cfg, Cache: memoryRecovery()}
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

// GetExecutionHistory API responses do not normally truncate. These defensive
// cases verify that unexpected or incomplete API evidence cannot authorize drain,
// even when matching STOPPED group receipts already happen to exist.
func TestNativeSubmittedAPIPayloadStaysHeldDespiteStoppedGroupReceipts(t *testing.T) {
	for _, scenario := range []string{"truncated-true", "invalid-json", "invalid-identity", "missing-identity", "incomplete-tasks", "incomplete-count", "invalid-parameters"} {
		t.Run(scenario, func(t *testing.T) {
			store, _ := localStore(t)
			ctx := context.Background()
			execution := "arn:aws:states:us-east-1:111122223333:execution:ReviewMachine49B6703C-local:invalid-api"
			cluster := "arn:aws:ecs:us-east-1:111122223333:cluster/MultiAgentReviewer-local"
			definition := "arn:aws:ecs:us-east-1:111122223333:task-definition/reviewer:1"
			task := "arn:aws:ecs:us-east-1:111122223333:task/MultiAgentReviewer-local/stopped"
			parameters := string(mustJSON(map[string]any{"Cluster": cluster, "TaskDefinition": definition, "Group": execution, "Count": 1}))
			output := string(mustJSON(map[string]any{"Tasks": []any{map[string]string{"TaskArn": task}}}))
			submitted := map[string]any{"resourceType": "ecs", "output": output}
			switch scenario {
			case "truncated-true":
				submitted["outputDetails"] = map[string]bool{"truncated": true}
			case "invalid-json":
				submitted["output"] = "incomplete JSON"
			case "invalid-identity":
				submitted["output"] = `{"Tasks":[{"TaskArn":"not-an-arn:task/stopped"}]}`
			case "missing-identity":
				submitted["output"] = `{"Tasks":[{}]}`
			case "incomplete-tasks":
				submitted["output"] = `{}`
			case "incomplete-count":
				parameters = string(mustJSON(map[string]any{"Count": 2}))
			case "invalid-parameters":
				parameters = "null"
			}
			history := []any{
				map[string]any{"id": 1, "type": "ExecutionStarted", "executionStartedEventDetails": map[string]string{"input": "{}"}},
				map[string]any{"id": 2, "previousEventId": 1, "type": "TaskScheduled", "taskScheduledEventDetails": map[string]any{"resourceType": "ecs", "parameters": parameters}},
				map[string]any{"id": 3, "previousEventId": 2, "type": "TaskSubmitted", "taskSubmittedEventDetails": submitted},
			}
			var nativeCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				nativeCalls.Add(1)
				switch {
				case strings.HasSuffix(r.Header.Get("X-Amz-Target"), "GetExecutionHistory"):
					_ = json.NewEncoder(w).Encode(map[string]any{"events": history})
				case strings.HasSuffix(r.Header.Get("X-Amz-Target"), "DescribeExecution"):
					fmt.Fprintf(w, `{"executionArn":%q,"status":"SUCCEEDED"}`, execution)
				default:
					t.Error("incomplete native evidence caused an inventory or inferred-identity lookup")
					w.WriteHeader(400)
				}
			}))
			defer server.Close()
			a := &AWS{Store: store, SFN: sfn.NewFromConfig(syntheticConfig(server.URL))}
			if e := store.Barrier().Register(ctx, maintenance.Writer{ID: "invalid-api", Kind: "sfn", Native: execution}, true); e != nil {
				t.Fatal(e)
			}
			// Matching native Group/definition is useful provenance, never an alternative
			// source of a missing submission identity or proof of coverage.
			for _, id := range []string{task, task + "-another"} {
				stopped := mustJSON(map[string]any{"taskArn": id, "clusterArn": cluster, "taskDefinitionArn": definition, "group": execution, "lastStatus": "STOPPED", "containers": []any{map[string]int{"exitCode": 0}}})
				if e := a.NativeEvent(ctx, events.CloudWatchEvent{Source: "aws.ecs", Detail: stopped}); e != nil {
					t.Fatal(e)
				}
			}
			terminal := events.CloudWatchEvent{Source: "aws.states", Detail: mustJSON(map[string]string{"executionArn": execution, "status": "SUCCEEDED"})}
			if e := a.NativeEvent(ctx, terminal); e == nil {
				t.Fatal("incomplete submitted API payload accepted")
			}
			state, e := store.Read(ctx)
			if e != nil {
				t.Fatal(e)
			}
			if done, e := a.Drain(ctx, state); e == nil || done {
				t.Fatalf("stopped group receipts resolved unknown API identities: done=%v error=%v", done, e)
			}
			writers, e := store.Barrier().Writers(ctx)
			if e != nil || len(writers) != 1 {
				t.Fatalf("unknown native work was retired: %+v %v", writers, e)
			}
			if _, found, e := a.receipt(ctx, execution); e != nil || found {
				t.Fatalf("invalid execution coverage was retained as usable: found=%v error=%v", found, e)
			}
			receipt, found, e := a.receipt(ctx, task)
			if e != nil || !found || receipt.Group != execution || receipt.Status != "STOPPED" {
				t.Fatalf("compact native Group/STOPPED provenance was lost: %+v %v", receipt, e)
			}
			if nativeCalls.Load() != 3 {
				t.Fatalf("unexpected native reconciliation calls: %d", nativeCalls.Load())
			}
		})
	}
}
