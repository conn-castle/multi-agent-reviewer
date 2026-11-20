package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aws/aws-lambda-go/lambdacontext"
	awslambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/smithy-go/middleware"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

func syntheticConfig(endpoint string) aws.Config {
	return aws.Config{APIOptions: []func(*middleware.Stack) error{awsbody.HideWriterTo}, Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), BaseEndpoint: aws.String(endpoint), RetryMaxAttempts: 1}
}

func TestAsyncLambdaRetryHasIndependentWriterLifetime(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	// Simulate a crashed delivery whose deferred cleanup never ran. AWS keeps
	// this request ID when retrying, but the old attempt must remain drainable.
	prior := maintenance.LambdaWriter("same-async-request", time.Now())
	if err := store.Barrier().Register(ctx, prior, false); err != nil {
		t.Fatal(err)
	}
	calls := 0
	wrapped := maintenance.WrapWriter(func(ctx context.Context, _ json.RawMessage) error {
		writers, err := store.Barrier().Writers(ctx)
		if err != nil || len(writers) != 2 {
			t.Fatalf("retry lacks independent ownership: %+v %v", writers, err)
		}
		calls++
		return nil
	}, syntheticConfig(os.Getenv("MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT")), store.Table)
	for range 2 {
		invoke := lambdacontext.NewContext(ctx, &lambdacontext.LambdaContext{AwsRequestID: prior.ID})
		if _, err := wrapped.Invoke(invoke, []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
		writers, err := store.Barrier().Writers(ctx)
		if err != nil || len(writers) != 1 || writers[0].ID != prior.ID || writers[0].NotBefore != prior.NotBefore {
			t.Fatalf("retry retired or shortened crashed owner: %+v %v", writers, err)
		}
	}
	if calls != 2 {
		t.Fatal("retry did not reach durable work")
	}
}

func TestSummaryRespectsCallerBudgetAndKeepsBackgroundCatalogBudget(t *testing.T) {
	for _, edge := range []bool{false, true} {
		t.Run(fmt.Sprint("edge=", edge), func(t *testing.T) {
			store, _ := localStore(t)
			ctx := context.Background()
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if edge {
					<-r.Context().Done()
					return
				}
				select {
				case <-time.After(2200 * time.Millisecond):
				case <-r.Context().Done():
					return
				}
				_ = json.NewEncoder(w).Encode(CatalogDocument{Protocol: Protocol})
			}))
			defer server.Close()
			budget := 4 * time.Second
			if edge {
				budget = 500 * time.Millisecond
			}
			bounded, cancel := context.WithTimeout(ctx, budget)
			defer cancel()
			summary, err := (&AWS{Store: store, Catalog: Catalog{HTTP: server.Client(), URL: server.URL}}).Summary(bounded)
			if err != nil || summary.Installed != "v1.0.0" || summary.URL != "https://lifecycle.test/" || summary.Blocker == "" {
				t.Fatalf("catalog timeout erased known summary or background budget: %+v %v", summary, err)
			}
			var cached availability
			read := store.get(ctx, "availability", &cached)
			if edge && !errors.Is(read, ErrMissing) {
				t.Fatal("expired HTTP observation wrote a cache refresh")
			}
			if !edge && read != nil {
				t.Fatalf("five-second background lookup could not retain result: %v", read)
			}
		})
	}
}

func TestNativeDrainUsesRetainedTaskAndExecutionReceiptsAfterNativeRetention(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	var calls atomic.Int32
	var missing atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.Header.Get("X-Amz-Target"), "GetExecutionHistory") {
			output, _ := json.Marshal(map[string]any{"Tasks": []map[string]string{{"TaskArn": "arn:aws:ecs:us-east-1:111122223333:task/fixture/auth"}}})
			_ = json.NewEncoder(w).Encode(map[string]any{"events": []any{map[string]any{"id": 1, "type": "ExecutionStarted", "executionStartedEventDetails": map[string]string{"input": "{}"}}, map[string]any{"id": 2, "type": "TaskScheduled", "taskScheduledEventDetails": map[string]string{"resourceType": "ecs", "parameters": `{"Count":1}`}}, map[string]any{"id": 3, "previousEventId": 2, "type": "TaskSubmitted", "taskSubmittedEventDetails": map[string]string{"resourceType": "ecs", "output": string(output)}}}})
			return
		}
		calls.Add(1)
		if missing.Load() {
			fmt.Fprint(w, `{"tasks":[],"failures":[{"reason":"MISSING"}]}`)
			return
		}
		t.Errorf("expired native history consulted: %s", r.Header.Get("X-Amz-Target"))
		w.WriteHeader(410)
	}))
	defer server.Close()
	cfg := syntheticConfig(server.URL)
	a := &AWS{Config: cfg, Store: store, Cache: Cache{Account: "111122223333"}, ECS: ecs.NewFromConfig(cfg), SFN: sfn.NewFromConfig(cfg)}
	token := strings.Repeat("d", 64)
	cluster := "arn:aws:ecs:us-east-1:111122223333:cluster/fixture"
	definition := "arn:aws:ecs:us-east-1:111122223333:task-definition/auth:1"
	arn := "arn:aws:ecs:us-east-1:111122223333:task/fixture/auth"
	_, e := store.Barrier().RegisterTask(ctx, &ecs.RunTaskInput{Cluster: aws.String(cluster), TaskDefinition: aws.String(definition), ClientToken: aws.String(token)})
	if e != nil {
		t.Fatal(e)
	}
	raw := json.RawMessage(fmt.Sprintf(`{"taskArn":%q,"clusterArn":%q,"taskDefinitionArn":%q,"startedBy":%q,"lastStatus":"STOPPED","containers":[{"exitCode":0}]}`, arn, cluster, definition, token[:36]))
	if e = a.NativeEvent(ctx, events.CloudWatchEvent{Source: "aws.ecs", Detail: raw}); e != nil {
		t.Fatal(e)
	}
	execution := "arn:aws:states:us-east-1:111122223333:execution:review:old"
	sum := sha256.Sum256([]byte(execution))
	if e = store.Barrier().Register(ctx, maintenance.Writer{ID: "sfn-" + hex.EncodeToString(sum[:]), Kind: "sfn", Native: execution, Started: time.Now().AddDate(0, 0, -100).Unix()}, true); e != nil {
		t.Fatal(e)
	}
	detail, _ := json.Marshal(map[string]string{"executionArn": execution, "status": "FAILED"})
	if e = a.NativeEvent(ctx, events.CloudWatchEvent{Source: "aws.states", Detail: detail}); e != nil {
		t.Fatal(e)
	}
	// A delayed registration can still drain from the permanent native receipt.
	if e = store.Barrier().Register(ctx, maintenance.Writer{ID: "sfn-" + hex.EncodeToString(sum[:]), Kind: "sfn", Native: execution}, true); e != nil {
		t.Fatal(e)
	}
	t.Setenv("MAR_LIFECYCLE_CLUSTER", cluster)
	if done, _, e := a.Drain(ctx); e != nil || !done {
		t.Fatalf("durable drain %v %v", done, e)
	}
	if calls.Load() != 0 {
		t.Fatal("drain depended on expired native records")
	}
	writers, e := store.Barrier().Writers(ctx)
	if e != nil || len(writers) != 0 {
		t.Fatalf("completed native registrations retained: %+v %v", writers, e)
	}
	// Absence without a receipt remains a blocker, never a termination guess.
	if e = store.Barrier().Register(ctx, maintenance.Writer{ID: "unknown", Kind: "ecs", Native: arn + "-unknown"}, true); e != nil {
		t.Fatal(e)
	}
	calls.Store(0)
	missing.Store(true)
	if done, _, e := a.Drain(ctx); e == nil || done {
		t.Fatal("missing native work without receipt authorized drain")
	}
}

func TestReplayPendingAndPoisonRequestsDoNotStarveOtherPRsAndManualSurvives(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	for n := 1; n <= 3; n++ {
		if e := store.Accept(ctx, Intent{RepositoryID: int64(n), Repository: "owner/repo", Pull: 1, InstallationID: 3, SenderID: 1, Delivery: fmt.Sprint(n), Kind: "manual"}); e != nil {
			t.Fatal(e)
		}
	}
	if e := store.Accept(ctx, Intent{RepositoryID: 3, Repository: "owner/repo", Pull: 1, InstallationID: 3, SenderID: 88, Delivery: "automatic-latest", Kind: "automatic"}); e != nil {
		t.Fatal(e)
	}
	var visited []int64
	e := store.Replay(ctx, func(ctx context.Context, i Intent) error {
		visited = append(visited, i.RepositoryID)
		switch i.RepositoryID {
		case 1:
			return ErrReplayPending
		case 2:
			return errors.New("PR API unavailable")
		case 3:
			if i.Kind != "manual" || i.SenderID != 1 || i.Delivery != "automatic-latest" {
				t.Errorf("manual intent lost on latest revision: %+v", i)
			}
		}
		return nil
	})
	if e == nil || len(visited) != 3 {
		t.Fatalf("unrelated requests starved: %v %v", visited, e)
	}
	pending, e := store.Pending(ctx)
	if e != nil || len(pending) != 2 {
		t.Fatalf("pending/failed acceptance lost: %+v %v", pending, e)
	}
	// Repeated automatic delivery still matches its original immutable identity.
	if e = store.Accept(ctx, Intent{RepositoryID: 3, Repository: "owner/repo", Pull: 1, InstallationID: 3, SenderID: 88, Delivery: "automatic-latest", Kind: "automatic"}); e != nil {
		t.Fatal(e)
	}
}

func TestPausedStatusAndDLQAreRetainedBeforeAcknowledgementAndReplayAfterReopen(t *testing.T) {
	store, api := localStore(t)
	ctx := context.Background()
	before, _ := store.Read(ctx)
	after := before
	after.AdmissionOpen = false
	after.WritersOpen = false
	if e := store.Save(ctx, before, after); e != nil {
		t.Fatal(e)
	}
	queue := "arn:aws:sqs:us-east-1:111122223333:status.fifo"
	dlq := queue + "-dlq"
	t.Setenv("MAR_STATUS_QUEUE_ARN", queue)
	t.Setenv("MAR_STATUS_DLQ_ARN", dlq)
	wrapped := maintenance.WrapWriter(func(context.Context, json.RawMessage) error {
		t.Error("paused status writer ran before reopen")
		return nil
	}, syntheticConfig(os.Getenv("MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT")), store.Table)
	for n, source := range []string{queue, dlq} {
		batch := events.SQSEvent{Records: []events.SQSMessage{{MessageId: fmt.Sprint(n), EventSource: "aws:sqs", EventSourceARN: source, Body: `{"version":1,"kind":"refresh","event_id":"event","event":{"execution_arn":"execution"}}`, Attributes: map[string]string{"MessageGroupId": "review-status", "SentTimestamp": fmt.Sprint(1000 + n)}}}}
		invoke := lambdacontext.NewContext(ctx, &lambdacontext.LambdaContext{AwsRequestID: fmt.Sprint(n)})
		if _, e := wrapped.Invoke(invoke, mustJSON(batch)); e != nil {
			t.Fatal(e)
		}
	}
	rows, e := store.query(ctx, "status/")
	if e != nil || len(rows) != 2 {
		t.Fatalf("acknowledged messages have no durable storage: %d %v", len(rows), e)
	}
	for _, row := range rows {
		if _, ttl := row["expires"]; ttl {
			t.Fatal("maintenance delivery can expire")
		}
	}
	// Actual retained replay invokes the bound private app handler and deletes
	// only after its success while the same writer gate remains open.
	before, _ = store.Read(ctx)
	after = before
	after.WritersOpen = true
	after.AdmissionOpen = true
	if e = store.Save(ctx, before, after); e != nil {
		t.Fatal(e)
	}
	var invoked atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.Header.Get("X-Amz-Target"), "GetParameter") {
			fmt.Fprint(w, `{"Parameter":{"Value":"{\"lifecycleStatusFunction\":\"status-function\"}"}}`)
			return
		}
		var batch events.SQSEvent
		if json.NewDecoder(r.Body).Decode(&batch) != nil || len(batch.Records) != 1 || batch.Records[0].EventSourceARN != queue {
			t.Error("retained queue envelope changed or DLQ was not normalized")
		}
		invoked.Add(1)
		fmt.Fprint(w, `{}`)
	}))
	defer server.Close()
	cfg := syntheticConfig(server.URL)
	a := &AWS{Store: store, Dynamo: api, SSM: ssm.NewFromConfig(cfg), Lambda: awslambda.NewFromConfig(cfg)}
	if e = a.replayStatus(ctx); e != nil {
		t.Fatal(e)
	}
	rows, e = store.query(ctx, "status/")
	if e != nil || len(rows) != 0 || invoked.Load() != 2 {
		t.Fatalf("retained status was not replayed: rows=%d invokes=%d %v", len(rows), invoked.Load(), e)
	}
}

func TestHostedPreparationFailureDoesNotRegisterAnExecutionThatNeverLaunched(t *testing.T) {
	store, api := localStore(t)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		w.WriteHeader(400)
		fmt.Fprint(w, `{"__type":"ParameterNotFound","message":"synthetic deployment missing"}`)
	}))
	defer server.Close()
	_, e := hosted.Start(context.Background(), hosted.StartOptions{Repository: "acme/widget", PullNumber: 1, Bucket: "fixture-bucket"}, hosted.Clients{Barrier: api, SSM: ssm.NewFromConfig(syntheticConfig(server.URL))}, hosted.Outputs{LifecycleTable: store.Table, StateMachineArn: "arn:aws:states:us-east-1:111122223333:stateMachine:review", DeploymentParameter: deployment.Parameter})
	if e == nil || calls.Load() != 1 {
		t.Fatalf("preparation failure boundary not reached: %v calls=%d", e, calls.Load())
	}
	writers, e := store.Barrier().Writers(context.Background())
	if e != nil || len(writers) != 0 {
		t.Fatalf("failed preparation registered a never-launched execution: %+v %v", writers, e)
	}
}
func TestReplayResumesAfterTheLastAttemptWhenAnInvocationIsInterrupted(t *testing.T) {
	store, _ := localStore(t)
	for n := 1; n <= 3; n++ {
		if e := store.Accept(context.Background(), Intent{RepositoryID: int64(n), Repository: "owner/repo", Pull: 1, InstallationID: 3, Delivery: fmt.Sprint(n), Kind: "automatic"}); e != nil {
			t.Fatal(e)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := store.Replay(ctx, func(context.Context, Intent) error { cancel(); return errors.New("request interrupted") })
	if e == nil {
		t.Fatal("interrupted delivery claimed success")
	}
	var visited []int64
	e = store.Replay(context.Background(), func(_ context.Context, i Intent) error { visited = append(visited, i.RepositoryID); return nil })
	if e != nil || len(visited) != 3 || visited[0] != 2 {
		t.Fatalf("an interrupted first request starved later requests across invocations: %v %v", visited, e)
	}
}

func TestExecutionConsoleLinkPreservesARNAndRejectsInvalidRegion(t *testing.T) {
	arn := "arn:aws:states:us-east-1:111122223333:execution:Lifecycle:operation-1"
	want := "https://us-east-1.console.aws.amazon.com/states/home?region=us-east-1#/executions/details/" + arn
	if got := executionConsoleURL("us-east-1", arn); got != want {
		t.Fatalf("console link=%s", got)
	}
	for _, region := range []string{"us-east-1.evil.test", "us-east-1/path", "https://evil.test", ""} {
		if executionConsoleURL(region, arn) != "" {
			t.Fatal("invalid console host accepted")
		}
	}
}

type boundedObservationAPI struct {
	maintenance.API
	t                     *testing.T
	reads, counts, writes int
}

func (s *boundedObservationAPI) check(ctx context.Context) {
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > 10*time.Second || time.Until(deadline) <= 0 {
		s.t.Fatal("background summary storage escaped its whole-observation budget")
	}
}
func (s *boundedObservationAPI) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	s.check(ctx)
	s.reads++
	return s.API.GetItem(ctx, in, opts...)
}
func (s *boundedObservationAPI) Query(ctx context.Context, in *dynamodb.QueryInput, opts ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	s.check(ctx)
	s.counts++
	return s.API.Query(ctx, in, opts...)
}
func (s *boundedObservationAPI) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	s.check(ctx)
	s.writes++
	return s.API.TransactWriteItems(ctx, in, opts...)
}
func TestBackgroundSummaryBoundsStorageAndCachesCatalogPhaseTimeout(t *testing.T) {
	store, _ := localStore(t)
	api := &boundedObservationAPI{API: store.API, t: t}
	store.API = api
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); <-r.Context().Done() }))
	defer server.Close()
	a := AWS{Store: store, Catalog: Catalog{HTTP: server.Client(), URL: server.URL}}
	summary, err := a.Summary(context.Background())
	if err != nil || summary.Installed != "v1.0.0" || summary.Blocker == "" {
		t.Fatalf("background phase timeout lost known state: %+v %v", summary, err)
	}
	if api.reads == 0 || api.counts == 0 || api.writes != 1 {
		t.Fatalf("storage phases not exercised: %+v", api)
	}

	var cached availability
	plain := store
	plain.API = api.API
	if err := plain.get(context.Background(), "availability", &cached); err != nil || cached.Blocker == "" {
		t.Fatalf("catalog's own deadline did not populate negative cache: %+v %v", cached, err)
	}
	second, err := a.Summary(context.Background())
	if err != nil || second.Blocker != summary.Blocker || requests.Load() != 1 {
		t.Fatalf("negative cache did not suppress retry: %+v %v calls=%d", second, err, requests.Load())
	}

}
