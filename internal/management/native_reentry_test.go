package management

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dt "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sfntypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle/lifecycletest"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/modelcatalog"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
)

func nativeReentryClient(t *testing.T, lost, running bool, respond ...http.HandlerFunc) (*sfn.Client, *lifecycle.AWS, *atomic.Int32) {
	t.Helper()
	client, native, starts := lifecycletest.NativeClient(t, lost, running, respond...)
	if e := native.Store.Initialize(t.Context(), lifecycle.Binding{OwnerID: 1, AppID: 2, InstallationID: 3, AppTable: native.Store.Table, Account: "111122223333", Region: "us-east-1", AppStack: "app", AssetsStack: "assets", Origin: "https://lifecycle.test", Installed: strings.Repeat("a", 64), Schema: "schema1"}); e != nil {
		t.Fatal(e)
	}

	return client, native, starts
}

type reviewExecution struct {
	mu         sync.Mutex
	input, arn string
	missing    atomic.Bool
	onStart    func(string)
}

func (e *reviewExecution) frozenInput() []byte {
	e.mu.Lock()
	defer e.mu.Unlock()
	return []byte(e.input)
}

func (e *reviewExecution) respond(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var in map[string]string
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	switch target := r.Header.Get("X-Amz-Target"); {
	case strings.HasSuffix(target, "StartExecution"):
		e.input = in["input"]
		e.arn = strings.Replace(in["stateMachineArn"], ":stateMachine:", ":execution:", 1) + ":" + in["name"]
		if e.onStart != nil {
			e.onStart(e.input)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"executionArn": e.arn, "startDate": 1})
	case strings.HasSuffix(target, "DescribeExecution"):
		if e.missing.Load() {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"__type":"ExecutionDoesNotExist"}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"executionArn": e.arn, "input": e.input, "status": "RUNNING", "startDate": 1})
	default:
		http.Error(w, "unexpected call "+target, 400)
	}
}

func updateGate(t *testing.T, store lifecycle.Store, change func(*lifecycle.State)) lifecycle.State {
	t.Helper()
	before, err := store.Read(t.Context())
	if err != nil {
		t.Error(err)
		return lifecycle.State{}
	}
	after := before
	change(&after)
	if err := store.Save(t.Context(), before, after); err != nil {
		t.Error(err)
		return lifecycle.State{}
	}
	// Save advances the revision on its own copy. A subsequent conditional
	// write must use the committed revision.
	saved, err := store.Read(t.Context())
	if err != nil {
		t.Error(err)
	} else if saved.AdmissionOpen != after.AdmissionOpen || saved.WritersOpen != after.WritersOpen || saved.AdmissionEpoch != after.AdmissionEpoch {
		t.Error("saved admission gate differs from requested state")
	}
	return saved
}

func pauseAdmission(state *lifecycle.State) {
	state.AdmissionOpen = false
	state.AdmissionEpoch++
}

func nativeProgress(native *lifecycle.AWS) *reviewprogress.DynamoStore {
	return &reviewprogress.DynamoStore{API: native.Dynamo, Table: native.Store.Table, LifecycleTable: native.Store.Table}
}

func admitReview(ctx context.Context, progress *reviewprogress.DynamoStore, frozen cloudstage.PrepareRequest) error {
	_, err := progress.Admit(ctx, reviewprogress.Request{RepositoryID: 42, PullNumber: 7, RunID: frozen.RunID, Automatic: frozen.Automatic, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40), LifecycleEpoch: frozen.LifecycleEpoch})
	return err
}

func TestFrozenManualReviewConfirmationThroughConfiguredSDK(t *testing.T) {
	for _, scenario := range []string{"running", "completed-receipt", "completed-retired", "missing", "stale-epoch-missing", "wrong-input", "wrong-arn", "lookup-error", "empty-response"} {
		t.Run(scenario, func(t *testing.T) {
			f, _, _, _, form, post := liveStartFixture(t)
			ctx := context.Background()
			var mu sync.Mutex
			var frozenInput, executionARN, lookupMode string
			status := "RUNNING"
			var describes atomic.Int32
			client, native, starts := nativeReentryClient(t, false, false, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				var in map[string]string
				if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
					t.Error(err)
					w.WriteHeader(400)
					return
				}
				w.Header().Set("Content-Type", "application/x-amz-json-1.0")
				switch {
				case strings.HasSuffix(r.Header.Get("X-Amz-Target"), "StartExecution"):
					frozenInput = in["input"]
					executionARN = strings.Replace(in["stateMachineArn"], ":stateMachine:", ":execution:", 1) + ":" + in["name"]
					_ = json.NewEncoder(w).Encode(map[string]any{"executionArn": executionARN, "startDate": 1})
				case strings.HasSuffix(r.Header.Get("X-Amz-Target"), "DescribeExecution"):
					describes.Add(1)
					if lookupMode == "lookup-error" {
						w.WriteHeader(500)
						fmt.Fprint(w, `{"__type":"ServiceUnavailableException","message":"synthetic lookup outage"}`)
						return
					}
					if lookupMode == "missing" || frozenInput == "" {
						w.WriteHeader(400)
						fmt.Fprint(w, `{"__type":"ExecutionDoesNotExist"}`)
						return
					}
					if in["executionArn"] != executionARN {
						t.Errorf("lookup targeted wrong workflow: %s", in["executionArn"])
					}
					if lookupMode == "empty-response" {
						fmt.Fprint(w, `{}`)
						return
					}
					input, arn := frozenInput, executionARN
					if lookupMode == "wrong-input" {
						input += " "
					} // valid JSON, different exact bytes
					if lookupMode == "wrong-arn" {
						arn += "-foreign"
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"executionArn": arn, "input": input, "status": status, "startDate": 1})
				default:
					t.Errorf("unexpected native operation: %s", r.Header.Get("X-Amz-Target"))
					w.WriteHeader(400)
				}
			})
			f.h.Lifecycle, f.h.Reviews.Executions = native, client
			f.h.Reviews.Claims = &reviewprogress.DynamoStore{API: native.Dynamo, Table: native.Store.Table}
			requestID := "72345678-1234-4234-8234-123456789abc"
			originalID := ""
			if strings.Contains(scenario, "missing") {
				// Frozen metadata is not launch proof: no native start or writer
				// exists for this request, which can be retained while paused.
				record, err := f.h.freezeReview(ctx, Repository{ID: 42, Name: "acme/widget"}, 7, f.h.Settings.(*settingsMemory).doc)
				if err != nil {
					t.Fatal(err)
				}
				if err = f.store.Create(ctx, "review-start:"+userKey(f.config.Owner.ID), requestID, record); err != nil {
					t.Fatal(err)
				}
			} else {
				code, review, body := post(form(requestID))
				if code != 200 || starts.Load() != 1 {
					t.Fatalf("initial guarded start: %d %s starts=%d", code, body, starts.Load())
				}
				originalID = review.ID
				frozen, decode := cloudstage.DecodeExecutionInput([]byte(frozenInput))
				if decode != nil {
					t.Fatal(decode)
				}
				admitted := nativeProgress(native)
				if err := admitReview(ctx, admitted, frozen); err != nil {
					t.Fatal(err)
				}

				writers, err := native.Store.Barrier().Writers(ctx)
				if err != nil || len(writers) != 1 {
					t.Fatalf("native launch lacks retained ownership: %+v %v", writers, err)
				}
				if scenario == "completed-receipt" {
					if err := native.Store.Barrier().Finish(ctx, writers[0].ID); err != nil {
						t.Fatal(err)
					}
				} else if scenario != "running" {
					// Represent an old, already-retired writer in this exact owned
					// disposable fixture. Never change the production barrier gates.
					_, err := native.Dynamo.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String(native.Store.Table), Key: maintenance.Key("writer/" + writers[0].ID)})
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			paused := updateGate(t, native.Store, func(s *lifecycle.State) {
				s.AdmissionEpoch++
				s.AdmissionOpen = scenario == "stale-epoch-missing"
				s.WritersOpen = s.AdmissionOpen
			})
			mu.Lock()
			lookupMode = scenario
			if strings.HasPrefix(scenario, "completed-") {
				status = "SUCCEEDED"
			}
			mu.Unlock()
			lookupBefore := describes.Load()
			code, review, body := post(form(requestID))
			wantCode, wantStarts, wantPending := 503, int32(1), 0
			switch scenario {
			case "running", "completed-receipt", "completed-retired":
				wantCode = 200
				if review.ID != originalID {
					t.Errorf("confirmation changed original review: %+v", review)
				}
			case "missing", "stale-epoch-missing":
				wantCode, wantStarts, wantPending = 202, 0, 1
			}
			if code != wantCode || starts.Load() != wantStarts {
				t.Fatalf("paused frozen request: %d %s starts=%d, want status=%d starts=%d", code, body, starts.Load(), wantCode, wantStarts)
			}
			if describes.Load() != lookupBefore+1 {
				t.Fatalf("request did not make one native lookup: %d", describes.Load()-lookupBefore)
			}
			pending, err := native.Store.Pending(ctx)
			if err != nil || len(pending) != wantPending {
				t.Fatalf("unexpected waiting intent: %+v %v", pending, err)
			}
			after, err := native.Store.Read(ctx)
			if err != nil || after.AdmissionOpen != paused.AdmissionOpen || after.WritersOpen != paused.WritersOpen || after.AdmissionEpoch != paused.AdmissionEpoch {
				t.Fatalf("confirmation changed maintenance fence: %+v %v", after, err)
			}
		})
	}
}

func TestProviderStartAndDisconnectReenterThroughConfiguredNativeSDK(t *testing.T) {
	for _, operation := range []string{"connect", "disconnect"} {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/lost=%t", operation, lost), func(t *testing.T) {
				f, cloud := connectionFixture(t)
				ctx := context.Background()
				if operation == "disconnect" {
					if e := f.h.Connections.Start(ctx, "", f.now); e != nil {
						t.Fatal(e)
					}
					attempt := currentAttempt(t, f)
					handoff, e := f.h.Connections.handoff(attempt)
					if e != nil {
						t.Fatal(e)
					}
					if e = handoff.PublishConnected(ctx); e != nil {
						t.Fatal(e)
					}
					cloud.states[attempt.arn()] = "SUCCEEDED"
				}
				client, _, starts := nativeReentryClient(t, lost, false)
				if operation == "disconnect" {
					old := currentAttempt(t, f)
					f.h.Connections.Executions = connectionReentrySDK{Client: client, prior: old.arn()}
				} else {
					f.h.Connections.Executions = client
				}
				expected := ""
				if operation == "disconnect" {
					expected = currentAttempt(t, f).ID
				}
				call := func(id string) error {
					if operation == "disconnect" {
						return f.h.Connections.Disconnect(ctx, id, f.now)
					}
					return f.h.Connections.Start(ctx, id, f.now)
				}
				e := call(expected)
				if (e != nil) != lost {
					t.Fatalf("first call %v", e)
				}
				attempt := currentAttempt(t, f)
				if e = call(attempt.ID); e != nil {
					t.Fatalf("public caller could not resume exact attempt: %v", e)
				}
				if currentAttempt(t, f).ID != attempt.ID {
					t.Fatal("reentry minted another workflow identity")
				}
				want := int32(1)
				if lost {
					want = 2
				}
				if starts.Load() != want {
					t.Fatalf("native starts=%d want=%d", starts.Load(), want)
				}
			})
		}
	}
}

func TestModelCatalogReentersMatchingNativeJobThroughConfiguredSDK(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprint(lost), func(t *testing.T) {
			f, cloud := connectionFixture(t)
			addCatalog(f, cloud)
			ctx := context.Background()
			client, native, starts := nativeReentryClient(t, lost, false)
			f.h.Connections.Store = DynamoStore{API: native.Dynamo, Table: native.Store.Table}
			if e := f.h.Connections.Start(ctx, "", f.now); e != nil {
				t.Fatal(e)
			}
			attempt := currentAttempt(t, f)
			publishConnectionResult(t, f.h.Connections, attempt)
			cloud.states[attempt.arn()] = "SUCCEEDED"
			c := f.h.Catalog
			c.Store = modelcatalog.DynamoStore{API: native.Dynamo, Table: native.Store.Table}
			control := &unavailableLifecycleMetadata{API: native.Dynamo, fail: "control"}
			c.Barrier, c.Executions = maintenance.Store{API: control, Table: native.Store.Table}, client
			require := func(ok bool, detail ...any) {
				t.Helper()
				if !ok {
					t.Fatal(detail...)
				}
			}
			gate := func(open bool) {
				t.Helper()
				updateGate(t, native.Store, func(s *lifecycle.State) { s.AdmissionOpen = open })
			}
			invoke, logs := Invocation(f.h), captureLogs(t)
			refresh := func(want int32, failure bool) modelcatalog.Catalog {
				t.Helper()
				logs.buf.Reset()
				_, err := invoke(ctx, []byte(`{"operation":"catalog_refresh"}`))
				require((err != nil) == failure && starts.Load() == want, "starts, expected, error:", starts.Load(), want, err)
				if failure {
					logs.find("model_catalog_request_failed", "catalog_unavailable")
				} else {
					logs.none("model_catalog_request_failed")
				}
				row, err := c.Store.Load(ctx, "codex")
				require(err == nil || errors.Is(err, modelcatalog.ErrMissing), "load catalog", err)
				return row
			}
			launch := func(job *modelcatalog.Job) error {
				t.Helper()
				require(job != nil, "missing pending claim")
				in, err := c.execution(*job)
				require(err == nil, "encode launch", err)
				_, err = client.StartExecution(ctx, in)
				return err
			}
			refresh(0, true) // unreadable gate
			control.fail = ""
			gate(false)
			for range 2 {
				require(refresh(0, false).Pending == nil, "claimed while paused")
			}

			// Close after admission. Reopen just before expiry and complete
			// after it, even if the native response was lost.
			const window = modelcatalog.RefreshWindow
			pause := func() { gate(false) }
			gate(true)
			control.afterRead = pause
			old := refresh(0, false).Pending
			f.now = f.now.Add(window - time.Second)
			gate(true)
			job := refresh(1, lost).Pending
			want := int32(1)
			if lost {
				want = 2
			}
			retry := refresh(want, false).Pending
			require(job != nil && retry != nil && *job == *retry, "retry replaced job", job, retry)
			require(job.Expires == f.now.Add(window).Unix(), "short window", job)
			var exists *sfntypes.ExecutionAlreadyExists
			require(errors.As(launch(old), &exists) && starts.Load() == want, "late original launch escaped")
			f.now = f.now.Add(2 * time.Second)
			choices := &modelcatalog.Choices{Models: []string{"gpt"}, Efforts: []string{"high"}}
			err := c.Store.Complete(ctx, *job, choices, "", f.now)
			require(err == nil && refresh(want, false).Updated == f.now.Unix(), "completion lost", err)

			// Manual refreshes of current choices also recover, immediately
			// or after a second pause during replacement at expiry.
			manual := func() {
				control.afterRead = pause
				_, err := c.Views(ctx, true, true)
				require(errors.Is(err, maintenance.ErrPaused), "manual refresh", err)
			}
			manual()
			old = refresh(want, false).Pending
			gate(true)
			if lost {
				f.now = f.now.Add(window)
				manual()
				gate(true)
			}
			want++
			job = refresh(want, false).Pending
			require(old != nil && job != nil && job.ID != old.ID && job.Expires == f.now.Add(window).Unix(), "manual claim not renewed", job)
			f.now = f.now.Add(window)
			row := refresh(want, false)
			require(row.Error == "refresh_expired" && row.Pending == nil, "unreported launch", row)

			// The next day the original launch completes just before replacement.
			f.now = f.now.Add(modelcatalog.MaxAge)
			control.afterRead = pause
			old = refresh(want, false).Pending
			gate(true)
			control.afterRead = func() {
				require(launch(old) == nil, "original start failed")
				require(c.Store.Complete(ctx, *old, choices, "", f.now) == nil, "original completion failed")
			}
			want++
			row = refresh(want, false)
			require(row.Pending == nil && row.Updated == f.now.Unix(), "refreshed a current catalog again", row)

			// A day later it is only launched just before replacement.
			f.now = f.now.Add(modelcatalog.MaxAge)
			control.afterRead = pause
			old = refresh(want, false).Pending
			gate(true)
			control.afterRead = func() { require(launch(old) == nil, "concurrent start failed") }
			want++
			job = refresh(want, false).Pending
			require(old != nil && job != nil && *job == *old, "replaced concurrent launch", job)
			gate(false)
			refresh(want, false)
			f.now = f.now.Add(window - time.Second)
			gate(true)
			job = refresh(want, false).Pending
			require(job != nil && *job == *old, "replaced running job", job)
		})
	}
}

func TestWaitingReviewReentersBeforeAdmissionThroughConfiguredNativeSDK(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprint(lost), func(t *testing.T) {
			f, _, _, _, _, _ := liveStartFixture(t)
			ctx := context.Background()
			client, native, starts := nativeReentryClient(t, lost, true)
			state, e := native.Store.Read(ctx)
			if e != nil {
				t.Fatal(e)
			}
			f.h.Lifecycle = native
			f.h.Reviews.Claims = &reviewprogress.DynamoStore{API: native.Dynamo, Table: native.Store.Table}
			f.h.Reviews.Executions = client
			intent := lifecycle.Intent{RepositoryID: 42, Repository: "acme/widget", Pull: 7, SenderID: f.config.Owner.ID, InstallationID: 3, Delivery: "same-durable-request", Kind: "manual"}
			first, e := f.h.ReplayIntent(ctx, intent, state.AdmissionEpoch)
			if (e != nil) != lost {
				t.Fatalf("first replay %v", e)
			}
			second, e := f.h.ReplayIntent(ctx, intent, state.AdmissionEpoch)
			if e != nil || first.RunID == "" || second.RunID != first.RunID {
				t.Fatalf("pending replay did not join exact execution: %+v %+v %v", first, second, e)
			}
			want := int32(1)
			if lost {
				want = 2
			}
			if starts.Load() != want {
				t.Fatalf("native starts=%d want=%d", starts.Load(), want)
			}
		})
	}
}

type connectionReentrySDK struct {
	*sfn.Client
	prior string
}

func (c connectionReentrySDK) DescribeExecution(ctx context.Context, in *sfn.DescribeExecutionInput, options ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	if aws.ToString(in.ExecutionArn) == c.prior {
		return &sfn.DescribeExecutionOutput{ExecutionArn: in.ExecutionArn, Status: "SUCCEEDED"}, nil
	}
	return c.Client.DescribeExecution(ctx, in, options...)
}

func TestQueuedManualRequestKeepsDeliveryOwnershipAfterReopenAndReplay(t *testing.T) {
	f, _, _, _, form, post := liveStartFixture(t)
	ctx := context.Background()
	client, native, starts := nativeReentryClient(t, false, true)
	f.h.Lifecycle = native
	f.h.Reviews.Claims = &reviewprogress.DynamoStore{API: native.Dynamo, Table: native.Store.Table}
	f.h.Reviews.Executions = client
	updateGate(t, native.Store, func(s *lifecycle.State) { s.AdmissionOpen = false })
	requestID := "82345678-1234-4234-8234-123456789abc"
	code, _, body := post(form(requestID))
	var ack struct{ Pending int }
	_ = json.Unmarshal([]byte(body), &ack)
	if code != 202 || ack.Pending != 1 {
		t.Fatalf("accepted request count: %d %s", code, body)
	}
	open := updateGate(t, native.Store, func(s *lifecycle.State) {
		s.AdmissionOpen = true
		s.AdmissionEpoch++
	})
	if code, _, body := post(form(requestID)); code != 202 || starts.Load() != 0 {
		t.Fatalf("reopened retry bypassed durable receipt: %d %s starts=%d", code, body, starts.Load())
	}
	// Exercise replay, then acknowledge/remove its pending intent normally.
	if err := native.Store.Replay(ctx, func(ctx context.Context, i lifecycle.Intent) error {
		_, err := f.h.ReplayIntent(ctx, i, open.AdmissionEpoch)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if starts.Load() != 1 {
		t.Fatalf("replay starts=%d", starts.Load())
	}
	if code, _, body := post(form(requestID)); code != 202 || starts.Load() != 1 {
		t.Fatalf("completed delivery started a second run: %d %s starts=%d", code, body, starts.Load())
	}
	if pending, err := native.Store.Pending(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("replayed intent reappeared: %+v %v", pending, err)
	}
	changed := form(requestID)
	changed.Set("pull", "8")
	if code, _, body := post(changed); code != 409 || starts.Load() != 1 || !strings.Contains(body, "review_start_conflict") {
		t.Fatalf("receipt rebound to another PR: %d %s", code, body)
	}
}

func TestQueuedManualAcceptanceCountsOtherMalformedIntents(t *testing.T) {
	f, _, _, _, form, post := liveStartFixture(t)
	ctx := context.Background()
	_, native, _ := nativeReentryClient(t, false, false)
	f.h.Lifecycle = native
	f.h.Reviews.Claims = &reviewprogress.DynamoStore{API: native.Dynamo, Table: native.Store.Table}
	updateGate(t, native.Store, func(s *lifecycle.State) { s.AdmissionOpen = false })
	if err := native.Store.Record(ctx, "intent/99/9", map[string]string{"revision": "malformed"}, nil); err != nil {
		t.Fatal(err)
	}
	code, _, body := post(form("92345678-1234-4234-8234-123456789abc"))
	var ack struct{ Pending int }
	_ = json.Unmarshal([]byte(body), &ack)
	if code != 202 || ack.Pending != 2 {
		t.Fatalf("display decoded other retained intents: %d %s", code, body)
	}
}

func TestFrozenMissingNativeLookupCannotReplaceAdmittedReview(t *testing.T) {
	for _, claimFailure := range []bool{false, true} {
		t.Run(fmt.Sprint("claimUnavailable=", claimFailure), func(t *testing.T) {
			f, _, _, _, form, post := liveStartFixture(t)
			ctx := context.Background()
			var execution reviewExecution
			client, native, starts := nativeReentryClient(t, false, false, execution.respond)
			f.h.Lifecycle, f.h.Reviews.Executions = native, client
			f.h.Reviews.Claims = &reviewprogress.DynamoStore{API: native.Dynamo, Table: native.Store.Table}
			id := "82345678-1234-4234-8234-123456789abc"
			code, original, body := post(form(id))
			if code != 200 || starts.Load() != 1 {
				t.Fatalf("initial start: %d %s", code, body)
			}
			frozen, err := cloudstage.DecodeExecutionInput(execution.frozenInput())
			if err != nil {
				t.Fatal(err)
			}
			progress := nativeProgress(native)
			if err := admitReview(ctx, progress, frozen); err != nil {
				t.Fatal(err)
			}

			updateGate(t, native.Store, pauseAdmission)
			if claimFailure {
				failed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var request struct{ ConsistentRead bool }
					_ = json.NewDecoder(r.Body).Decode(&request)
					if !request.ConsistentRead {
						t.Error("absence proof used an eventual claim read")
					}
					w.WriteHeader(500)
					fmt.Fprint(w, `{"__type":"InternalServerError","message":"synthetic admission lookup outage"}`)
				}))
				defer failed.Close()
				native.Dynamo = dynamodb.NewFromConfig(aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(failed.URL), Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), RetryMaxAttempts: 1})
				f.h.Reviews.Claims.API = native.Dynamo
			}

			execution.missing.Store(true)
			code, _, body = post(form(id))
			pending, err := native.Store.Pending(ctx)
			want := 409
			if claimFailure {
				want = 503
			}
			if code != want || starts.Load() != 1 || err != nil || len(pending) != 0 {
				t.Fatalf("eventually-consistent native absence duplicated admitted review: status=%d body=%s starts=%d pending=%+v err=%v", code, body, starts.Load(), pending, err)
			}
			execution.missing.Store(false)
			f.h.Reviews.Claims.API = progress.API
			code, confirmed, body := post(form(id))
			if code != 200 || confirmed.ID != original.ID || starts.Load() != 1 {
				t.Fatalf("original confirmation did not recover: %d %s", code, body)
			}

		})
	}
}

type unavailableLifecycleMetadata struct {
	maintenance.API
	fail      string
	reads     int
	afterRead func()
}

func (s *unavailableLifecycleMetadata) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	key := in.Key["sk"].(*dt.AttributeValueMemberS).Value
	if key == maintenance.Control || strings.HasPrefix(key, "delivery/") {
		s.reads++
		if s.fail == "control" && key == maintenance.Control || s.fail == "delivery" && strings.HasPrefix(key, "delivery/") {
			return nil, errors.New("synthetic metadata outage")
		}
	}
	if key == maintenance.Control && s.afterRead != nil {
		defer s.afterRead()
		s.afterRead = nil
	}
	return s.API.GetItem(ctx, in, opts...)
}
func TestFrozenNativeConfirmationIgnoresLifecycleMetadataOutage(t *testing.T) {
	for _, fail := range []string{"control", "delivery"} {
		t.Run(fail, func(t *testing.T) {
			f, _, _, _, form, post := liveStartFixture(t)
			var execution reviewExecution
			client, native, starts := nativeReentryClient(t, false, false, execution.respond)
			f.h.Lifecycle, f.h.Reviews.Executions = native, client
			f.h.Reviews.Claims = &reviewprogress.DynamoStore{API: native.Dynamo, Table: native.Store.Table}
			id := "92345678-1234-4234-8234-123456789abc"
			code, original, body := post(form(id))
			if code != 200 {
				t.Fatalf("initial start: %d %s", code, body)
			}
			frozen, err := cloudstage.DecodeExecutionInput(execution.frozenInput())
			if err != nil {
				t.Fatal(err)
			}
			claims := nativeProgress(native)
			if err := admitReview(context.Background(), claims, frozen); err != nil {
				t.Fatal(err)
			}
			f.h.Reviews.Claims = claims

			metadata := &unavailableLifecycleMetadata{API: native.Store.API, fail: fail}
			native.Store.API = metadata
			code, confirmed, body := post(form(id))
			if code != 200 || confirmed.ID != original.ID || starts.Load() != 1 || metadata.reads != 0 {
				t.Fatalf("matching frozen execution depended on lifecycle metadata: %d %s starts=%d reads=%d", code, body, starts.Load(), metadata.reads)
			}
			conflict := form(id)
			conflict.Set("pull", "8")
			if code, _, body := post(conflict); code != 409 || !strings.Contains(body, "review_start_conflict") {
				t.Fatalf("frozen scope conflict hidden by storage: %d %s", code, body)
			}
		})
	}
}

type pauseAfterReviewFreeze struct {
	Store
	close func()
}

func (s pauseAfterReviewFreeze) Create(ctx context.Context, pk, sk string, record Record) error {
	err := s.Store.Create(ctx, pk, sk, record)
	if err == nil && strings.HasPrefix(pk, "review-start:") {
		s.close()
	}
	return err
}
func TestPausedNativeStartRetainsOnlyFencedUnadmittedRequest(t *testing.T) {
	f, _, _, _, form, post := liveStartFixture(t)
	ctx := context.Background()
	client, native, starts := nativeReentryClient(t, false, false)
	f.h.Lifecycle, f.h.Reviews.Executions = native, client
	f.h.Reviews.Claims = &reviewprogress.DynamoStore{API: native.Dynamo, Table: native.Store.Table}
	f.h.Store = pauseAfterReviewFreeze{Store: f.store, close: func() {
		updateGate(t, native.Store, pauseAdmission)
	}}
	id := "a2345678-1234-4234-8234-123456789abc"
	code, _, body := post(form(id))
	if code != 202 || starts.Load() != 0 {
		t.Fatalf("pre-send pause lost retained request: %d %s starts=%d", code, body, starts.Load())
	}
	pending, err := native.Store.Pending(ctx)
	if err != nil || len(pending) != 1 {
		t.Fatalf("missing durable request: %+v %v", pending, err)
	}
	record, err := f.store.Get(ctx, "review-start:"+userKey(f.config.Owner.ID), id)
	if err != nil {
		t.Fatal(err)
	}
	old, err := cloudstage.DecodeExecutionInput([]byte(record.ReviewStart.Input))
	if err != nil {
		t.Fatal(err)
	}
	open := updateGate(t, native.Store, func(s *lifecycle.State) { s.AdmissionOpen = true })
	replay, err := f.h.ReplayIntent(ctx, pending[0], open.AdmissionEpoch)
	if err != nil {
		t.Fatal(err)
	}
	if replay.RunID == old.RunID || starts.Load() != 1 {
		t.Fatalf("no current replacement: %+v starts=%d", replay, starts.Load())
	}
	// A delayed in-flight SDK invocation can still create its old workflow after
	// reopen. Its transactional admission, including initial epoch zero, must fail.
	if _, err := client.StartExecution(ctx, &sfn.StartExecutionInput{StateMachineArn: aws.String(record.ReviewStart.Machine), Name: aws.String(old.RunID), Input: aws.String(record.ReviewStart.Input)}); err != nil {
		t.Fatal(err)
	}
	progress := nativeProgress(native)
	request := reviewprogress.Request{RepositoryID: 42, PullNumber: 7, RunID: old.RunID, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40), LifecycleEpoch: old.LifecycleEpoch}
	if _, err := progress.Admit(ctx, request); !errors.Is(err, maintenance.ErrPaused) {
		t.Fatalf("in-flight original bypassed replay fence: %v", err)
	}
	if _, found, err := progress.Lookup(ctx, 42, 7, old.RunID); err != nil || found {
		t.Fatalf("obsolete original got claim: %t %v", found, err)
	}
	request.RunID = replay.RunID
	request.LifecycleEpoch = open.AdmissionEpoch
	admitted, err := progress.Admit(ctx, request)
	if err != nil || admitted.Ordinal != 1 {
		t.Fatalf("current replay admission: %+v %v", admitted, err)
	}
}

type duringReviewRecord struct {
	Store
	beforeCreate, afterMissingGet func()
	used                          bool
}

func (s *duringReviewRecord) Get(ctx context.Context, pk, sk string) (Record, error) {
	record, err := s.Store.Get(ctx, pk, sk)
	if !s.used && s.afterMissingGet != nil && strings.HasPrefix(pk, "review-start:") && errors.Is(err, ErrMissing) {
		s.used = true
		s.afterMissingGet()
	}
	return record, err
}
func (s *duringReviewRecord) Create(ctx context.Context, pk, sk string, record Record) error {
	if !s.used && s.beforeCreate != nil && strings.HasPrefix(pk, "review-start:") {
		s.used = true
		s.beforeCreate()
	}
	return s.Store.Create(ctx, pk, sk, record)
}
func TestManualAcceptanceRechecksConcurrentFrozenOwnership(t *testing.T) {
	for _, checkpoint := range []string{"admitted-before-pause", "queued-before-freeze-save"} {
		t.Run(checkpoint, func(t *testing.T) {
			f, _, _, _, form, post := liveStartFixture(t)
			ctx := context.Background()
			var execution reviewExecution
			client, native, starts := nativeReentryClient(t, false, false, execution.respond)
			f.h.Lifecycle, f.h.Reviews.Executions = native, client
			f.h.Reviews.Claims = &reviewprogress.DynamoStore{API: native.Dynamo, Table: native.Store.Table}
			id := "b2345678-1234-4234-8234-123456789abc"
			hook := &duringReviewRecord{Store: f.store}
			f.h.Store = hook
			closeGate := func() lifecycle.State {
				return updateGate(t, native.Store, pauseAdmission)
			}
			if checkpoint == "admitted-before-pause" {
				hook.afterMissingGet = func() {
					if code, _, body := post(form(id)); code != 200 {
						t.Fatalf("concurrent original start: %d %s", code, body)
					}
					frozen, err := cloudstage.DecodeExecutionInput(execution.frozenInput())
					if err != nil {
						t.Fatal(err)
					}
					progress := nativeProgress(native)
					if err := admitReview(ctx, progress, frozen); err != nil {
						t.Fatal(err)
					}
					closeGate()
				}
			} else {
				hook.beforeCreate = func() {
					closed := closeGate()
					if code, _, body := post(form(id)); code != 202 {
						t.Fatalf("concurrent retained request: %d %s", code, body)
					}
					reopened := closed
					reopened.AdmissionOpen = true
					if err := native.Store.Save(ctx, closed, reopened); err != nil {
						t.Fatal(err)
					}
				}
			}
			code, _, body := post(form(id))
			pending, err := native.Store.Pending(ctx)
			wantCode, wantStarts, wantPending := 409, int32(1), 0
			if checkpoint == "queued-before-freeze-save" {
				wantCode, wantStarts, wantPending = 202, 0, 1
			}
			if code != wantCode || starts.Load() != wantStarts || err != nil || len(pending) != wantPending {
				t.Fatalf("concurrent ownership split: %d %s starts=%d pending=%+v err=%v", code, body, starts.Load(), pending, err)
			}
		})
	}
}

type reopenBeforeIntentWrite struct {
	maintenance.API
	after func()
	used  bool
}

func (s *reopenBeforeIntentWrite) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	for _, item := range in.TransactItems {
		if item.Put != nil {
			if key, ok := item.Put.Item["pk"].(*dt.AttributeValueMemberS); ok && key.Value == "lifecycle-intent" && !s.used {
				s.used = true
				s.after()
			}
		}
	}
	return s.API.TransactWriteItems(ctx, in, opts...)
}
func TestNewManualAcceptanceCannotCommitThroughReopen(t *testing.T) {
	f, _, _, _, form, post := liveStartFixture(t)
	ctx := context.Background()
	var execution reviewExecution
	client, native, starts := nativeReentryClient(t, false, false, execution.respond)
	f.h.Lifecycle, f.h.Reviews.Executions = native, client
	f.h.Reviews.Claims = &reviewprogress.DynamoStore{API: native.Dynamo, Table: native.Store.Table}
	closed := updateGate(t, native.Store, pauseAdmission)
	original := native.Store
	api := &reopenBeforeIntentWrite{API: original.API, after: func() {
		open := closed
		open.AdmissionOpen = true
		if err := original.Save(ctx, closed, open); err != nil {
			t.Fatal(err)
		}
	}}
	native.Store.API = api
	code, _, body := post(form("c2345678-1234-4234-8234-123456789abc"))
	pending, err := original.Pending(ctx)
	if !api.used || code != 200 || starts.Load() != 1 || err != nil || len(pending) != 0 {
		t.Fatalf("acceptance raced through reopen: %d %s starts=%d pending=%+v err=%v", code, body, starts.Load(), pending, err)
	}
}

func TestRetainedReceiptOwnsLateVisibleOriginalExecution(t *testing.T) {
	for _, phase := range []string{"before-replay", "after-replay", "receipt-unavailable", "lookup-error"} {
		t.Run(phase, func(t *testing.T) {
			f, _, _, _, form, post := liveStartFixture(t)
			ctx := context.Background()
			type nativeRun struct{ input, arn string }
			var mu sync.Mutex
			var oldID string
			visible := false
			runs := map[string]nativeRun{}
			client, native, starts := nativeReentryClient(t, false, false, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				var in map[string]string
				_ = json.NewDecoder(r.Body).Decode(&in)
				if strings.HasSuffix(r.Header.Get("X-Amz-Target"), "StartExecution") {
					run := nativeRun{in["input"], strings.Replace(in["stateMachineArn"], ":stateMachine:", ":execution:", 1) + ":" + in["name"]}
					runs[in["name"]] = run
					if oldID == "" {
						oldID = in["name"]
						connection, _, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						_ = connection.Close()
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"executionArn": run.arn, "startDate": 1})
					return
				}
				run := runs[oldID]
				if visible && phase == "lookup-error" {
					w.WriteHeader(500)
					fmt.Fprint(w, `{"__type":"ServiceUnavailableException"}`)
					return
				}
				if !visible || in["executionArn"] != run.arn {
					w.WriteHeader(400)
					fmt.Fprint(w, `{"__type":"ExecutionDoesNotExist"}`)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"executionArn": run.arn, "input": run.input, "status": "FAILED", "startDate": 1, "stopDate": 2})
			})
			f.h.Lifecycle, f.h.Reviews.Executions = native, client
			f.h.Reviews.Claims = &reviewprogress.DynamoStore{API: native.Dynamo, Table: native.Store.Table}
			id := "d2345678-1234-4234-8234-123456789abc"
			code, _, body := post(form(id))
			if code != 503 || starts.Load() != 1 {
				t.Fatalf("uncertain original launch: %d %s starts=%d", code, body, starts.Load())
			}
			mu.Lock()
			originalRun := runs[oldID]
			mu.Unlock()
			original, err := cloudstage.DecodeExecutionInput([]byte(originalRun.input))
			if err != nil {
				t.Fatal(err)
			}
			updateGate(t, native.Store, pauseAdmission)
			code, _, body = post(form(id))
			if code != 202 {
				t.Fatalf("unadmitted obsolete original not retained: %d %s", code, body)
			}
			closed, err := native.Store.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			open := closed
			open.AdmissionOpen = true
			if err := native.Store.Save(ctx, closed, open); err != nil {
				t.Fatal(err)
			}
			progress := nativeProgress(native)
			if phase != "before-replay" {
				if err := native.Store.Replay(ctx, func(ctx context.Context, i lifecycle.Intent) error {
					replay, err := f.h.ReplayIntent(ctx, i, open.AdmissionEpoch)
					if err != nil {
						return err
					}
					if replay.RunID == original.RunID {
						t.Fatal("replay reused obsolete execution")
					}
					_, err = progress.Admit(ctx, reviewprogress.Request{RepositoryID: i.RepositoryID, PullNumber: i.Pull, RunID: replay.RunID, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40), LifecycleEpoch: open.AdmissionEpoch})
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := admitReview(ctx, progress, original); !errors.Is(err, maintenance.ErrPaused) {
				t.Fatalf("late original bypassed epoch fence: %v", err)
			}
			if _, found, err := progress.Lookup(ctx, 42, 7, original.RunID); err != nil || found {
				t.Fatalf("original has an admission: %t %v", found, err)
			}
			mu.Lock()
			visible = true
			mu.Unlock()
			pendingBefore, err := native.Store.PendingCount(ctx)
			if err != nil {
				t.Fatal(err)
			}
			originalAPI := native.Store.API
			if phase == "receipt-unavailable" {
				native.Store.API = &unavailableLifecycleMetadata{API: originalAPI, fail: "delivery"}
			}
			startsBefore := starts.Load()
			code, summary, body := post(form(id))
			want := 202
			if phase == "receipt-unavailable" {
				want = 503
			}
			if code != want || summary.ID != "" || starts.Load() != startsBefore || code == 202 && !strings.Contains(body, `"queued":true`) {
				t.Fatalf("late original overrode retained ownership: %d %s starts=%d want=%d", code, body, starts.Load(), want)
			}
			native.Store.API = originalAPI
			if pending, err := native.Store.PendingCount(ctx); err != nil || pending != pendingBefore {
				t.Fatalf("confirmation changed replay intent: %d %v", pending, err)
			}
		})
	}
}

func TestManualStartRetainsEpochRacesAcrossFreezeAndNativeResponse(t *testing.T) {
	for _, stage := range []string{"before-freeze", "native-response", "admitted-native-response"} {
		t.Run(stage, func(t *testing.T) {
			f, _, _, _, form, post := liveStartFixture(t)
			ctx := context.Background()
			var execution reviewExecution
			client, native, starts := nativeReentryClient(t, false, false, execution.respond)
			execution.onStart = func(input string) {
				if stage == "admitted-native-response" {
					frozen, err := cloudstage.DecodeExecutionInput([]byte(input))
					if err != nil {
						t.Error(err)
						return
					}
					if err := admitReview(ctx, nativeProgress(native), frozen); err != nil {
						t.Error(err)
						return
					}
				}
				updateGate(t, native.Store, pauseAdmission)
			}
			f.h.Lifecycle, f.h.Reviews.Executions = native, client
			f.h.Reviews.Claims = &reviewprogress.DynamoStore{API: native.Dynamo, Table: native.Store.Table}
			if stage == "before-freeze" {
				outputs := f.h.Reviews.Outputs
				f.h.Reviews.Outputs = func(ctx context.Context) (hosted.Outputs, error) {
					out, err := outputs(ctx)
					if err == nil {
						updateGate(t, native.Store, pauseAdmission)
					}
					return out, err
				}
			}
			code, _, body := post(form("e2345678-1234-4234-8234-123456789abc"))
			pending, err := native.Store.Pending(ctx)
			wantCode, wantStarts, wantPending := 202, int32(1), 1
			if stage == "before-freeze" {
				wantStarts = 0
			}
			if stage == "admitted-native-response" {
				wantCode, wantPending = 200, 0
			}
			if code != wantCode || starts.Load() != wantStarts || err != nil || len(pending) != wantPending {
				t.Fatalf("epoch race lost canonical request: stage=%s status=%d body=%s starts=%d pending=%+v error=%v", stage, code, body, starts.Load(), pending, err)
			}
		})
	}
}

func TestFrozenMissingExecutionDoesNotReadForeignAdmissionTable(t *testing.T) {
	f, _, _, _, form, post := liveStartFixture(t)
	ctx := context.Background()
	var execution reviewExecution
	client, native, starts := nativeReentryClient(t, false, false, execution.respond)
	f.h.Lifecycle, f.h.Reviews.Executions = native, client
	f.h.Reviews.Claims = &reviewprogress.DynamoStore{API: native.Dynamo, Table: native.Store.Table}
	id := "f2345678-1234-4234-8234-123456789abc"
	if code, _, body := post(form(id)); code != 200 {
		t.Fatalf("initial: %d %s", code, body)
	}
	original, err := cloudstage.DecodeExecutionInput(execution.frozenInput())
	if err != nil {
		t.Fatal(err)
	}
	if err := admitReview(ctx, nativeProgress(native), original); err != nil {
		t.Fatal(err)
	}
	_, foreign, _ := nativeReentryClient(t, false, false)
	updateGate(t, native.Store, func(s *lifecycle.State) {
		pauseAdmission(s)
		s.Binding.AppTable = foreign.Store.Table
	})
	execution.missing.Store(true)
	code, _, body := post(form(id))
	pending, err := native.Store.Pending(ctx)
	if code != 503 || starts.Load() != 1 || err != nil || len(pending) != 0 {
		t.Fatalf("foreign missing claim duplicated canonical admission: %d %s starts=%d pending=%+v error=%v", code, body, starts.Load(), pending, err)
	}
}

func TestNativeConfirmationLogsClaimLookupFailureWithoutLeakingResponse(t *testing.T) {
	f, _, _, _, form, post := liveStartFixture(t)
	var execution reviewExecution
	client, native, starts := nativeReentryClient(t, false, false, execution.respond)
	f.h.Lifecycle, f.h.Reviews.Executions = native, client
	f.h.Reviews.Claims = &reviewprogress.DynamoStore{API: native.Dynamo, Table: native.Store.Table}
	id := "12345678-1234-4234-8234-123456789abc"
	code, first, body := post(form(id))
	if code != 200 {
		t.Fatalf("initial: %d %s", code, body)
	}
	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		fmt.Fprint(w, `{"__type":"AccessDeniedException","message":"must-not-log-synthetic-token"}`)
	}))
	defer unavailable.Close()
	f.h.Reviews.Claims.API = dynamodb.NewFromConfig(aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(unavailable.URL), Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), RetryMaxAttempts: 1})
	logs := captureLogs(t)
	code, confirmed, body := post(form(id))
	if code != 200 || confirmed.ID != first.ID || starts.Load() != 1 {
		t.Fatalf("healthy receipt fallback could not confirm: %d %s", code, body)
	}
	row := logs.find("review_admission_lookup_failed", "review_admission_lookup_failed")
	if row["level"] != "ERROR" || row["error_code"] != "AccessDeniedException" {
		t.Fatalf("claim failure lost classification: %+v", row)
	}
	logs.excludes("must-not-log-synthetic-token")
}

func TestBootstrapRejectsReviewStartBeforeFreezing(t *testing.T) {
	f, cloud, _, _, form, post := liveStartFixture(t)
	f.h.Bootstrap = true
	id := "22345678-1234-4234-8234-123456789abc"
	if code, _, body := post(form(id)); code != 409 || !strings.Contains(body, "Finish setup") || len(cloud.starts) != 0 {
		t.Fatalf("bootstrap reached review launch: %d %s starts=%d", code, body, len(cloud.starts))
	}
	if _, err := f.store.Get(context.Background(), "review-start:"+userKey(f.config.Owner.ID), id); !errors.Is(err, ErrMissing) {
		t.Fatalf("bootstrap froze a review: %v", err)
	}
}

type transientClaimRead struct {
	reviewprogress.API
	reads int
}

func (s *transientClaimRead) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	s.reads++
	if s.reads == 1 {
		return nil, &dt.ProvisionedThroughputExceededException{Message: aws.String("synthetic initial claim throttle")}
	}
	return s.API.GetItem(ctx, in, opts...)
}
func TestConfirmedOriginalUsesSubsequentlyProvenAdmission(t *testing.T) {
	f, _, _, _, form, post := liveStartFixture(t)
	ctx := context.Background()
	var execution reviewExecution
	client, native, starts := nativeReentryClient(t, false, false, execution.respond)
	f.h.Lifecycle, f.h.Reviews.Executions = native, client
	f.h.Reviews.Claims = &reviewprogress.DynamoStore{API: native.Dynamo, Table: native.Store.Table}
	id := "32345678-1234-4234-8234-123456789abc"
	code, original, body := post(form(id))
	if code != 200 {
		t.Fatalf("initial: %d %s", code, body)
	}
	frozen, err := cloudstage.DecodeExecutionInput(execution.frozenInput())
	if err != nil || frozen.Automatic {
		t.Fatalf("public manual producer was not manual: %+v %v", frozen, err)
	}
	progress := nativeProgress(native)
	if err := admitReview(ctx, progress, frozen); err != nil {
		t.Fatal(err)
	}
	updateGate(t, native.Store, pauseAdmission)
	read := &transientClaimRead{API: native.Dynamo}
	f.h.Reviews.Claims.API = read
	code, confirmed, body := post(form(id))
	pending, err := native.Store.Pending(ctx)
	if code != 200 || confirmed.ID != original.ID || starts.Load() != 1 || read.reads != 2 || err != nil || len(pending) != 0 {
		t.Fatalf("verified original lost proven admission: %d %s starts=%d reads=%d pending=%+v error=%v", code, body, starts.Load(), read.reads, pending, err)
	}
}

type pausedReviewWrites struct {
	Store
	reopen  bool
	creates int
}

func (s *pausedReviewWrites) Create(ctx context.Context, pk, sk string, record Record) error {
	if strings.HasPrefix(pk, "review-start:") {
		s.creates++
		if !s.reopen || s.creates == 1 {
			return maintenance.ErrPaused
		}
	}
	return s.Store.Create(ctx, pk, sk, record)
}
func TestExhaustedFreezeRetryRetainsPauseDiagnostic(t *testing.T) {
	f, cloud, _, _, form, post := liveStartFixture(t)
	store := &pausedReviewWrites{Store: f.store}
	f.h.Store = store
	logs := captureLogs(t)
	code, _, body := post(form("42345678-1234-4234-8234-123456789abc"))
	if code != 503 || store.creates != 2 || len(cloud.starts) != 0 {
		t.Fatalf("pause retry exceeded bound: %d %s creates=%d starts=%d", code, body, store.creates, len(cloud.starts))
	}
	logs.find("management_operation_failed", "review_start_paused")
}

func TestReopenedFreezeRetryRevalidatesCurrentPullRequest(t *testing.T) {
	f, _, pulls, _, form, post := liveStartFixture(t)
	ctx := context.Background()
	client, native, starts := nativeReentryClient(t, false, false)
	f.h.Lifecycle, f.h.Reviews.Executions = native, client
	f.h.Reviews.Claims = &reviewprogress.DynamoStore{API: native.Dynamo, Table: native.Store.Table}
	original := native.Store
	api := &reopenBeforeIntentWrite{API: original.API, after: func() {
		closed, err := original.Read(ctx)
		if err != nil || closed.AdmissionOpen {
			t.Fatalf("acceptance did not observe closed gate: %+v %v", closed, err)
		}
		open := closed
		open.AdmissionOpen = true
		if err := original.Save(ctx, closed, open); err != nil {
			t.Fatal(err)
		}
		pulls.mu.Lock()
		pulls.state = "closed"
		pulls.mu.Unlock()
	}}
	native.Store.API = api
	outputs := f.h.Reviews.Outputs
	closedOnce := false
	f.h.Reviews.Outputs = func(ctx context.Context) (hosted.Outputs, error) {
		out, err := outputs(ctx)
		if err == nil && !closedOnce {
			closedOnce = true
			updateGate(t, original, pauseAdmission)
		}
		return out, err
	}
	callsBefore := pulls.current
	code, _, body := post(form("52345678-1234-4234-8234-123456789abc"))
	pending, err := original.Pending(ctx)
	if code != 409 || !strings.Contains(body, "review_pull_closed") || pulls.current != callsBefore+2 || !api.used || starts.Load() != 0 || err != nil || len(pending) != 0 {
		t.Fatalf("reopen reused obsolete validation: %d %s current=%d starts=%d pending=%+v error=%v", code, body, pulls.current, starts.Load(), pending, err)
	}
}
