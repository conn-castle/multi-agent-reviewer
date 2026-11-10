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
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/codebuild"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/smithy-go/middleware"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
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

func TestReconcileVerificationUsesExactRetainedTargetLaunch(t *testing.T) {
	for _, kind := range []string{"verify", "efs-verify"} {
		t.Run(kind, func(t *testing.T) {
			store, _ := localStore(t)
			ctx := context.Background()
			a := &AWS{Store: store, Config: syntheticConfig(""), Cache: memoryRecovery()}
			cluster := "MultiAgentReviewer-fixture"
			definition := "arn:aws:ecs:us-east-1:111122223333:task-definition/target-" + kind + ":2"
			token := strings.Repeat("c", 64)
			arn := "arn:aws:ecs:us-east-1:111122223333:task/" + cluster + "/target"
			receipt := NativeReceipt{ARN: arn, Cluster: clusterARN("us-east-1", a.Cache.Account, cluster), Definition: definition, StartedBy: token[:36], Status: "STOPPED", Succeeded: true}
			if err := a.retainNative(ctx, receipt); err != nil {
				t.Fatal(err)
			}
			key := kind + "/1"
			request := &ecs.RunTaskInput{Cluster: aws.String(cluster), TaskDefinition: aws.String(definition), ClientToken: aws.String(token)}
			o := &Operation{ID: strings.Repeat("e", 64), Native: map[string]string{"sql-request/" + key: token, "sql-input/" + key: string(mustJSON(request))}}
			oldTask := SQLTask{Cluster: cluster, Definition: strings.TrimSuffix(definition, ":2") + ":1"}
			if _, err := a.Cache.Write(ctx, sourceKey(o), SourceInventory{SQL: oldTask, EFS: oldTask}); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"taskArns":[]}`) }))
			defer server.Close()
			a.ECS = ecs.NewFromConfig(syntheticConfig(server.URL))
			// Source inventory retains revision1, but Verify launched revision2.
			// Only that exact target launch can find the retained terminal receipt.
			if done, err := a.Reconcile(ctx, o); err != nil || !done {
				t.Fatalf("target task was not reconciled: %v %v", done, err)
			}
			if o.Native["sql-arn/"+key] != arn || o.Native["sql-ended/"+key] != "true" {
				t.Fatalf("missing exact terminal binding: %+v", o.Native)
			}
			o.Native["sql-request/"+key] = strings.Repeat("d", 64)
			delete(o.Native, "sql-arn/"+key)
			if _, err := a.Reconcile(ctx, o); err == nil {
				t.Fatal("mismatched retained client token accepted")
			}
		})
	}
}
func memoryRecovery() Cache {
	return Cache{API: &encryptedCache{objects: map[string]encryptedObject{}}, Bucket: "recovery", Account: "111122223333", KeyARN: "fixture-key"}
}

func TestSQLReentryFindsRetainedTargetInsteadOfChangedCaller(t *testing.T) {
	for _, mode := range []string{"verify", "efs-verify"} {
		t.Run(mode, func(t *testing.T) {
			store, _ := localStore(t)
			ctx := context.Background()
			a := &AWS{Store: store, Cache: memoryRecovery(), Config: syntheticConfig("")}
			cluster := "MultiAgentReviewer-fixture"
			definition := "arn:aws:ecs:us-east-1:111122223333:task-definition/target:2"
			token := strings.Repeat("c", 64)
			arn := "arn:aws:ecs:us-east-1:111122223333:task/" + cluster + "/target"
			if err := a.retainNative(ctx, NativeReceipt{ARN: arn, Cluster: clusterARN("us-east-1", a.Cache.Account, cluster), Definition: definition, StartedBy: token[:36], Status: "STOPPED", Succeeded: true}); err != nil {
				t.Fatal(err)
			}
			before, _ := store.Read(ctx)
			next := before
			key := mode + "/1"
			next.Operation = &Operation{ID: strings.Repeat("e", 64), Execution: "owned", Phase: "verify", Attempt: 1, Native: map[string]string{"sql-request/" + key: token, "sql-input/" + key: string(mustJSON(&ecs.RunTaskInput{Cluster: aws.String(cluster), TaskDefinition: aws.String(definition), ClientToken: aws.String(token)}))}}
			if err := store.Save(ctx, before, next); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"taskArns":[]}`) }))
			defer server.Close()
			a.ECS = ecs.NewFromConfig(syntheticConfig(server.URL))
			current, _ := store.Read(ctx)
			if _, _, err := a.sql(ctx, current.Operation, SQLTask{Cluster: cluster, Definition: strings.TrimSuffix(definition, ":2") + ":1"}, mode); err != nil {
				t.Fatal(err)
			}
			saved, _ := store.Read(ctx)
			if saved.Operation.Native["sql-arn/"+key] != arn {
				t.Fatal("SQL re-entry lost exact target receipt")
			}
		})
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

func TestNativeAuroraSnapshotUsesLegalIdentityAndPreservesFullOperation(t *testing.T) {
	var created string
	operation := strings.Repeat("a", 64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.Form.Get("Action") {
		case "DescribeDBClusterSnapshots":
			w.WriteHeader(404)
			fmt.Fprint(w, `<ErrorResponse><Error><Type>Sender</Type><Code>DBClusterSnapshotNotFoundFault</Code><Message>synthetic missing snapshot</Message></Error><RequestId>test</RequestId></ErrorResponse>`)
		case "CreateDBClusterSnapshot":
			created = r.Form.Get("DBClusterSnapshotIdentifier")
			if len(created) > 63 || !regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9-]*$`).MatchString(created) {
				t.Errorf("RDS rejected production identifier %q", created)
				w.WriteHeader(400)
				return
			}
			if r.Form.Get("Tags.Tag.2.Value") != operation {
				t.Errorf("full operation tag missing: %v", r.Form)
			}
			fmt.Fprint(w, `<CreateDBClusterSnapshotResponse><CreateDBClusterSnapshotResult><DBClusterSnapshot/></CreateDBClusterSnapshotResult></CreateDBClusterSnapshotResponse>`)
		default:
			t.Errorf("unexpected RDS action %q", r.Form.Get("Action"))
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	m := Backup{ID: strings.Repeat("b", 64), Operation: operation, Resources: []BackupResource{{Kind: "aurora", Name: "history-cluster"}}}
	b := Backups{RDS: rds.NewFromConfig(syntheticConfig(server.URL))}
	if done, e := b.Step(context.Background(), &m, 0); e != nil || done {
		t.Fatalf("snapshot launch %v %v", done, e)
	}
	if created == "" || m.Resources[0].Job != created {
		t.Fatal("native snapshot identity not retained for resume/expiry")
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
	a := &AWS{Config: cfg, Store: store, Cache: memoryRecovery(), ECS: ecs.NewFromConfig(cfg), SFN: sfn.NewFromConfig(cfg)}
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
	st, _ := store.Read(ctx)
	if done, e := a.Drain(ctx, st); e != nil || !done {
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
	if done, e := a.Drain(ctx, st); e == nil || done {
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

func TestNativeInventoryProcessesLargeCorpusInOneBoundedHelperAndResumesCheckpoint(t *testing.T) {
	store, _ := localStore(t)
	const count = 23050
	var listings, objects atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("versions") {
			listings.Add(1)
			start, _ := strconv.Atoi(r.URL.Query().Get("key-marker"))
			end := min(start+1000, count)
			w.Header().Set("Content-Type", "application/xml")
			fmt.Fprintf(w, `<ListVersionsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><IsTruncated>%t</IsTruncated>`, end < count)
			if end < count {
				fmt.Fprintf(w, "<NextKeyMarker>%d</NextKeyMarker><NextVersionIdMarker>next</NextVersionIdMarker>", end)
			}
			for i := start; i < end; i++ {
				fmt.Fprintf(w, `<Version><Key>object-%05d</Key><VersionId>version-%05d</VersionId><LastModified>2026-10-01T00:00:00Z</LastModified><ETag>etag</ETag><Size>1</Size></Version>`, i, i)
			}
			fmt.Fprint(w, "</ListVersionsResult>")
			return
		}
		objects.Add(1)
		fmt.Fprint(w, "x")
	}))
	defer server.Close()
	cfg := syntheticConfig(server.URL)
	a := &AWS{Store: store, Cache: memoryRecovery(), S3: s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })}
	o := &Operation{ID: strings.Repeat("e", 64), Backup: &Backup{ID: strings.Repeat("f", 64)}}
	proof, e := a.inventoryBatch(context.Background(), "history", InventoryPage{}, o)
	if e != nil || !proof.Finished || proof.Page != 23 || objects.Load() != count {
		t.Fatalf("large inventory incomplete: page=%d objects=%d error=%v", proof.Page, objects.Load(), e)
	}
	before := listings.Load()
	proof, e = a.inventoryBatch(context.Background(), "history", InventoryPage{}, o)
	if e != nil || !proof.Finished || listings.Load() != before {
		t.Fatalf("retry discarded completed backup pages: %v listings=%d", e, listings.Load())
	}
}

func TestPlanningCompletionAndVendorFailureRemainCancelableUntilNativeMutation(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	before, _ := store.Read(ctx)
	after := before
	after.AdmissionOpen = false
	after.WritersOpen = false
	after.Operation = &Operation{ID: strings.Repeat("e", 64), Execution: "owned-execution", Phase: "plan", Native: map[string]string{}, Hold: true, PreviousAdmission: true, PreviousWriters: true}
	if e := store.Save(ctx, before, after); e != nil {
		t.Fatal(e)
	}
	native := &nativeExecutions{executions: map[string]*sfn.DescribeExecutionOutput{}}
	c := Controller{Store: store, SFN: native, Machine: "arn:aws:states:us-east-1:111122223333:stateMachine:Lifecycle"}
	tasks := boundedTasks{plan: func(ctx context.Context, o *Operation) (bool, error) { o.PlanHash = "inspected"; return true, nil }}
	if _, e := (Worker{Controller: c, Tasks: tasks}).Tick(ctx, Tick{Operation: after.Operation.ID, Execution: after.Operation.Execution}); e != nil {
		t.Fatal(e)
	}
	saved, _ := store.Read(ctx)
	if saved.Operation.Phase != "apply" || saved.Operation.ApplyStarted {
		t.Fatal("planning closed cancellation before native effects")
	}
	// Real native Apply checks catalog before it can submit a build. No catalog
	// exists in this fixture; failure must not commit the first release mutation.
	a := &AWS{Store: store}
	if _, e := a.Apply(ctx, saved.Operation); e == nil || saved.Operation.ApplyStarted {
		t.Fatalf("pre-mutation catalog refusal committed apply: %v", e)
	}
	if e := c.Action(ctx, 1, saved.Revision, "cancel"); e != nil {
		t.Fatalf("safe cancellation was refused: %v", e)
	}
	// The same before-effect save rejects a stale task after cancel wins.
	saved.Operation.ApplyStarted = true
	if e := a.saveEffect(ctx, saved.Operation); !errors.Is(e, ErrStale) {
		t.Fatalf("stale mutator defeated cancellation: %v", e)
	}
}

func TestPlanRetryReinspectsFreshPlansAndBackupRetryKeepsCompletedCopies(t *testing.T) {
	for _, phase := range []string{"plan_failed", "backup_failed"} {
		t.Run(phase, func(t *testing.T) {
			store, _ := localStore(t)
			ctx := context.Background()
			before, _ := store.Read(ctx)
			native := &nativeExecutions{executions: map[string]*sfn.DescribeExecutionOutput{}}
			c := Controller{Store: store, SFN: native, Machine: "arn:aws:states:us-east-1:111122223333:stateMachine:Lifecycle"}
			target := fixtureCandidate()
			id := strings.Repeat("e", 64)
			if e := c.Start(ctx, 1, Readiness(before, target), target, id); e != nil {
				t.Fatal(e)
			}
			before, _ = store.Read(ctx)
			after := before
			after.Operation.Phase = phase
			after.Operation.Backup = &Backup{ID: "same-backup", Resources: []BackupResource{{Kind: "s3", Status: "COMPLETED", Copy: "same-copy"}}}
			after.Operation.Native["plan-prepared"] = "failed-plan"
			after.Operation.Native["plan-inspected"] = "failed-inspection"
			after.Operation.PlanHash = "failed-hash"
			if e := store.Save(ctx, before, after); e != nil {
				t.Fatal(e)
			}
			native.executions[after.Operation.Execution].Status = "SUCCEEDED"
			before, _ = store.Read(ctx)
			action := "retry-plan"
			if phase == "backup_failed" {
				action = "retry-backup"
			}
			if e := c.Action(ctx, 1, before.Revision, action); e != nil {
				t.Fatal(e)
			}
			saved, _ := store.Read(ctx)
			if saved.Operation.Backup == nil || saved.Operation.Backup.ID != "same-backup" || saved.Operation.Backup.Resources[0].Copy != "same-copy" {
				t.Fatal("retry discarded completed independent copies")
			}
			if phase == "plan_failed" && (saved.Operation.Phase != "plan" || saved.Operation.Native["plan-prepared"] != "" || saved.Operation.Native["plan-inspected"] != "" || saved.Operation.PlanHash != "") {
				t.Fatal("preparation retry reused consumed or failed plans")
			}
		})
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

func TestNativePartialApplyUsesPinnedTargetWithoutVendorCatalog(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	before, _ := store.Read(ctx)
	after := before
	after.AdmissionOpen = false
	after.WritersOpen = false
	key := "image-" + install.Targets[0] + "/1"
	after.Operation = &Operation{ID: strings.Repeat("e", 64), Execution: "owned", Phase: "apply", Attempt: 1, ApplyStarted: true, Hold: true, Native: map[string]string{"build-id/" + key: "existing-native-build"}}
	if e := store.Save(ctx, before, after); e != nil {
		t.Fatal(e)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.Header.Get("X-Amz-Target"), "BatchGetBuilds") {
			t.Errorf("unexpected native call %s", r.Header.Get("X-Amz-Target"))
		}
		calls.Add(1)
		fmt.Fprint(w, `{"builds":[{"id":"existing-native-build","buildComplete":false}]}`)
	}))
	defer server.Close()
	a := &AWS{Store: store, Cache: memoryRecovery(), Build: codebuild.NewFromConfig(syntheticConfig(server.URL))}
	if done, e := a.Apply(ctx, after.Operation); e != nil || done || calls.Load() != 1 {
		t.Fatalf("partial apply consulted vendor or lost native continuation: %v %v calls=%d", done, e, calls.Load())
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

func TestObservedBuildTerminationSurvivesNativeRetentionButPayloadAloneDoesNot(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	before, _ := store.Read(ctx)
	after := before
	after.Operation = &Operation{ID: strings.Repeat("e", 64), Execution: "owned", Phase: "backup", Attempt: 1, Native: map[string]string{"build-id/inventory-0/1": "retained-build"}}
	if e := store.Save(ctx, before, after); e != nil {
		t.Fatal(e)
	}
	cache := memoryRecovery()
	key := "operations/" + after.Operation.ID + "/build/inventory-0/1.json"
	if _, e := cache.Write(ctx, key, map[string]bool{"finished": true}); e != nil {
		t.Fatal(e)
	}
	var calls atomic.Int32
	var running atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprintf(w, `{"builds":[{"id":"retained-build","buildComplete":%t,"buildStatus":"SUCCEEDED"}]}`, !running.Load())
	}))
	defer server.Close()
	a := &AWS{Store: store, Cache: cache, Build: codebuild.NewFromConfig(syntheticConfig(server.URL))}
	if done, _, e := a.build(ctx, after.Operation, "inventory-0"); e != nil || !done {
		t.Fatalf("native terminal receipt failed: %v %v", done, e)
	}
	if e := a.saveEffect(ctx, after.Operation); e != nil {
		t.Fatal(e)
	}
	saved, _ := store.Read(ctx)
	count := calls.Load()
	if done, _, e := a.build(ctx, saved.Operation, "inventory-0"); e != nil || !done || calls.Load() != count {
		t.Fatal("durably observed successful termination required old native build history")
	}
	delete(saved.Operation.Native, "build-status/inventory-0/1")
	running.Store(true)
	if done, _, e := a.build(ctx, saved.Operation, "inventory-0"); e != nil || done || calls.Load() != count+1 {
		t.Fatal("a helper payload alone was treated as native shutdown proof")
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
