package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aws/smithy-go/middleware"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	stypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
)

func fixtureCandidate() Candidate {
	params := map[string]any{}
	for _, key := range []string{"ArtifactsBucket", "ImageRepositoryName", "GitHubAppId", "GitHubInstallationId"} {
		params[key] = map[string]string{"Type": "String"}
	}
	params["ReleaseID"] = map[string]string{"Type": "String", "AllowedPattern": "[a-f0-9]{64}"}
	images := map[string]string{}
	for _, target := range install.Targets {
		images[target] = "public.ecr.aws/example/mar/" + target + "@sha256:" + strings.Repeat("a", 64)
		parts := strings.Split(target, "-")
		for i, p := range parts {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
		params[strings.Join(parts, "")+"Digest"] = map[string]string{"Type": "String"}
	}
	app := mustJSON(map[string]any{"Parameters": params, "Outputs": map[string]any{"ReleaseID": map[string]any{"Value": map[string]string{"Ref": "ReleaseID"}}}, "Resources": map[string]any{"Function": map[string]string{"Type": "AWS::Lambda::Function"}}})
	b := install.Bundle{NativeWorkerSHA: strings.Repeat("b", 64), NativeTools: install.EmbeddedNativeRecipe(), NativeRecipe: install.EmbeddedNativeRecipe().ID(), PreparedImages: map[string]string{}, Version: "v1.2.3", Images: images, AssetsTemplate: json.RawMessage(`{"Parameters":{"ReleaseID":{"Type":"String","AllowedPattern":"[a-f0-9]{64}"}},"Outputs":{"ReleaseID":{"Value":{"Ref":"ReleaseID"}}},"Resources":{"Bucket":{"Type":"AWS::S3::Bucket"}}}`), ApplicationTemplate: app}
	for _, p := range install.NativeTargets {
		b.PreparedImages[p] = "sha256:" + strings.Repeat("a", 64)
	}
	p := Compatibility{Protocol: Protocol, BundleID: b.ID(), ReleaseSHA: fingerprint(b), WorkerSHA: strings.Repeat("b", 64), ControllerDigest: "sha256:" + strings.Repeat("a", 64), Sources: []string{strings.Repeat("c", 64)}, SourceSchema: "schema1", TargetSchema: "schema1", AdditiveOnly: true}
	for _, component := range []string{"aurora", "dynamodb", "efs", "s3", "configuration"} {
		p.Restore = append(p.Restore, RestoreQualification{Component: component, Protocol: Protocol, Schema: "schema1", EvidenceSHA: strings.Repeat("d", 64), EvidenceURL: "https://example.test/test-evidence", QualifiedAt: time.Date(2026, 10, 28, 0, 0, 0, 0, time.UTC), RealAWS: true, AllVersions: true, FixtureReads: true})
	}
	return Candidate{Bundle: b, Compatibility: p, ReleaseBytes: mustJSON(b), EvidenceVerified: true}
}

func TestPendingCancellationRejectsEveryRetryAndResume(t *testing.T) {
	for action, phase := range map[string]string{"retry-backup": "backup_failed", "retry-plan": "plan_failed", "resume": "apply_failed", "retry-checks": "checks_failed"} {
		t.Run(action, func(t *testing.T) {
			s, _ := localStore(t)
			ctx := context.Background()
			st, _ := s.Read(ctx)
			next := st
			next.AdmissionOpen = false
			next.WritersOpen = false
			next.Operation = &Operation{ID: strings.Repeat("e", 64), Phase: phase, Cancel: true, Hold: true, Execution: "pending-cancel", Native: map[string]string{"verified-history": "original"}}
			if err := s.Save(ctx, st, next); err != nil {
				t.Fatal(err)
			}
			before, _ := s.Read(ctx)
			native := &nativeExecutions{executions: map[string]*sfn.DescribeExecutionOutput{"pending-cancel": {Status: stypes.ExecutionStatusFailed}}}
			controller := Controller{Store: s, SFN: native, Machine: "arn:aws:states:us-east-1:111122223333:stateMachine:Lifecycle"}
			if err := controller.Action(ctx, before.Binding.OwnerID, before.Revision, action); err == nil || !strings.Contains(err.Error(), "cancellation is pending") {
				t.Fatalf("retry overrode cancellation: %v", err)
			}
			after, _ := s.Read(ctx)
			if fingerprint(before) != fingerprint(after) {
				t.Fatal("rejected retry changed operation or gates")
			}
		})
	}
}

func TestSummaryCountsMalformedWaitingRowsWithoutBreakingReplayValidation(t *testing.T) {
	s, _ := localStore(t)
	ctx := context.Background()
	if err := s.Record(ctx, "intent/42/7", map[string]string{"revision": "malformed"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Record(ctx, "availability", availability{Checked: time.Now().Unix(), Version: "v2.0.0"}, nil); err != nil {
		t.Fatal(err)
	}
	summary, err := (&AWS{Store: s}).Summary(ctx)
	if err != nil || summary.Pending != 1 || summary.Available != "v2.0.0" {
		t.Fatalf("display depended on intent decoding: %+v %v", summary, err)
	}
	if _, err := s.Pending(ctx); err == nil {
		t.Fatal("replay no longer rejects malformed retained requests")
	}
}

type staleCountReplica struct{ maintenance.API }

func (s staleCountReplica) Query(ctx context.Context, in *dynamodb.QueryInput, opts ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	if !aws.ToBool(in.ConsistentRead) {
		return &dynamodb.QueryOutput{Count: 0}, nil
	}
	return s.API.Query(ctx, in, opts...)
}
func TestWaitingCountObservesJustAcceptedIntentWithStaleReplica(t *testing.T) {
	s, _ := localStore(t)
	ctx := context.Background()
	if err := s.Accept(ctx, Intent{RepositoryID: 42, Repository: "owner/repo", Pull: 7, InstallationID: 3, Delivery: "just-accepted", Kind: "manual"}); err != nil {
		t.Fatal(err)
	}
	s.API = staleCountReplica{s.API}
	if count, err := s.PendingCount(ctx); err != nil || count != 1 {
		t.Fatalf("just-accepted request missing from count: %d %v", count, err)
	}
}
func TestUnqualifiedReleaseCannotBeOffered(t *testing.T) {
	c := fixtureCandidate()
	source := strings.Repeat("c", 64)
	if e := c.Ready(source, "schema1"); e != nil {
		t.Fatal(e)
	}
	for _, mutate := range []func(*Candidate){func(c *Candidate) { c.Compatibility.Restore = nil }, func(c *Candidate) { c.Compatibility.Restore[0].RealAWS = false }, func(c *Candidate) { c.Compatibility.Restore[3].AllVersions = false }, func(c *Candidate) { c.Compatibility.Restore[0].FailedObjects = 1 }, func(c *Candidate) { c.Compatibility.Withdrawn = true }, func(c *Candidate) { c.Compatibility.WorkerSHA = "unpinned" }, func(c *Candidate) { c.Compatibility.Sources = nil }} {
		c = fixtureCandidate()
		mutate(&c)
		if c.Ready(source, "schema1") == nil {
			t.Fatal("unsafe release was offered")
		}
	}
	if fixtureCandidate().Ready("unknown", "schema1") == nil {
		t.Fatal("unknown source accepted")
	}
}

// Local integration tests exercise the real DynamoDB transaction boundary. An
// explicit loopback endpoint is mandatory; these cannot reach customer AWS.
func localStore(t *testing.T) (Store, *dynamodb.Client) {
	t.Helper()
	endpoint := os.Getenv("MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT")
	if endpoint == "" {
		t.Skip("set MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT to a disposable loopback DynamoDB service")
	}
	if !strings.HasPrefix(endpoint, "http://127.0.0.1:") {
		t.Fatal("lifecycle test endpoint must be loopback")
	}
	table := fmt.Sprintf("mar-lifecycle-test-%d", time.Now().UnixNano())
	trace := newDynamoTrace(t, table)
	api := dynamodb.NewFromConfig(aws.Config{APIOptions: []func(*middleware.Stack) error{awsbody.HideWriterTo}, Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")}, func(o *dynamodb.Options) {
		o.BaseEndpoint = aws.String(endpoint)
		o.APIOptions = append(o.APIOptions, trace.install)
	})
	ctx := context.Background()
	_, e := api.CreateTable(ctx, &dynamodb.CreateTableInput{TableName: aws.String(table), BillingMode: dtypes.BillingModePayPerRequest, KeySchema: []dtypes.KeySchemaElement{{AttributeName: aws.String("pk"), KeyType: dtypes.KeyTypeHash}, {AttributeName: aws.String("sk"), KeyType: dtypes.KeyTypeRange}}, AttributeDefinitions: []dtypes.AttributeDefinition{{AttributeName: aws.String("pk"), AttributeType: dtypes.ScalarAttributeTypeS}, {AttributeName: aws.String("sk"), AttributeType: dtypes.ScalarAttributeTypeS}}})
	if e != nil {
		t.Fatal(e)
	}
	// Only this uniquely created disposable fixture is retired; no service,
	// persistent history, volume or preexisting table is touched.
	t.Cleanup(func() {
		_, e := api.DeleteTable(context.Background(), &dynamodb.DeleteTableInput{TableName: aws.String(table)})
		if e != nil {
			t.Errorf("retire owned fixture %s: %v", table, e)
		}
	})
	s := Store{API: api, Table: table}
	b := Binding{OwnerLogin: "owner", Account: "111122223333", Region: "us-east-1", OwnerID: 1, AppID: 2, InstallationID: 3, AppStack: "app", AssetsStack: "assets", Origin: "https://lifecycle.test", Installed: strings.Repeat("c", 64), Version: "v1.0.0", Schema: "schema1"}
	if e = s.Initialize(ctx, b); e != nil {
		t.Fatal(e)
	}
	return s, api
}

type nativeExecutions struct {
	mu         sync.Mutex
	executions map[string]*sfn.DescribeExecutionOutput
	lost       bool
	starts     int
}

func (n *nativeExecutions) DescribeExecution(_ context.Context, in *sfn.DescribeExecutionInput, _ ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	v := n.executions[aws.ToString(in.ExecutionArn)]
	if v == nil {
		return nil, &stypes.ExecutionDoesNotExist{}
	}
	copy := *v
	return &copy, nil
}
func (n *nativeExecutions) StartExecution(_ context.Context, in *sfn.StartExecutionInput, _ ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.starts++
	arn := replaceMachine(aws.ToString(in.StateMachineArn)) + ":" + aws.ToString(in.Name)
	n.executions[arn] = &sfn.DescribeExecutionOutput{ExecutionArn: aws.String(arn), Input: in.Input, Status: stypes.ExecutionStatusRunning}
	if n.lost {
		n.lost = false
		return nil, errors.New("lost native response")
	}
	return &sfn.StartExecutionOutput{ExecutionArn: aws.String(arn)}, nil
}
func TestCompetingStartAndLostResponseRetainOneOwner(t *testing.T) {
	s, _ := localStore(t)
	ctx := context.Background()
	st, _ := s.Read(ctx)
	target := fixtureCandidate()
	native := &nativeExecutions{executions: map[string]*sfn.DescribeExecutionOutput{}, lost: true}
	c := Controller{Store: s, SFN: native, Machine: "arn:aws:states:us-east-1:111122223333:stateMachine:Lifecycle"}
	if e := c.Start(ctx, 99, Readiness(st, target), target, strings.Repeat("e", 64)); e == nil {
		t.Fatal("admin started update")
	}
	if e := c.Start(ctx, 1, "stale", target, strings.Repeat("e", 64)); !errors.Is(e, ErrStale) {
		t.Fatalf("stale=%v", e)
	}
	startErr := c.Start(ctx, 1, Readiness(st, target), target, strings.Repeat("e", 64))
	if startErr == nil {
		t.Fatal("lost start response reported success")
	}
	saved, e := s.Read(ctx)
	if e != nil || !saved.AdmissionOpen || !saved.WritersOpen || saved.AdmissionEpoch != st.AdmissionEpoch || saved.Operation == nil || saved.Operation.Hold || saved.Operation.Phase != "prepare" {
		t.Fatalf("lost response changed service gates or lost preparation ownership: %+v %v", saved, e)
	}
	if e = c.EnsureExecution(ctx, saved.Operation.ID); e != nil {
		t.Fatal(e)
	}
	if native.starts != 1 {
		t.Fatal("unknown response started a second attempt")
	}
	if e = c.Start(ctx, 1, Readiness(saved, target), target, strings.Repeat("f", 64)); e == nil {
		t.Fatal("competing operation admitted")
	}
	if e = c.Action(ctx, 99, saved.Revision, "cancel"); e == nil {
		t.Fatal("admin canceled update")
	}
}
func TestWaitingRequestCoalescesWithoutErasingConcurrentArrival(t *testing.T) {
	s, _ := localStore(t)
	ctx := context.Background()
	i := Intent{RepositoryID: 10, Repository: "owner/repo", Pull: 4, InstallationID: 3, Delivery: "one", Kind: "automatic"}
	if e := s.Accept(ctx, i); e != nil {
		t.Fatal(e)
	}
	if e := s.Accept(ctx, i); e != nil {
		t.Fatal(e)
	}
	i.Delivery = "two"
	if e := s.Accept(ctx, i); e != nil {
		t.Fatal(e)
	}
	rows, e := s.Pending(ctx)
	if e != nil || len(rows) != 1 || rows[0].Delivery != "two" || rows[0].Revision != 2 {
		t.Fatalf("coalesce=%+v %v", rows, e)
	}
	e = s.Replay(ctx, func(ctx context.Context, got Intent) error {
		if got.Delivery != "two" {
			t.Fatal("older intent replayed")
		}
		i.Delivery = "three"
		return s.Accept(ctx, i)
	})
	if e != nil {
		t.Fatal(e)
	}
	rows, e = s.Pending(ctx)
	if e != nil || len(rows) != 1 || rows[0].Delivery != "three" {
		t.Fatalf("new request erased: %+v %v", rows, e)
	}
	if e = s.Replay(ctx, func(context.Context, Intent) error { return errors.New("current permission check unavailable") }); e == nil {
		t.Fatal("failed eligibility read acknowledged request")
	}
	rows, _ = s.Pending(ctx)
	if len(rows) != 1 {
		t.Fatal("failed replay lost durable request")
	}
	if e = s.Replay(ctx, func(context.Context, Intent) error { return nil }); e != nil {
		t.Fatal(e)
	}
	rows, _ = s.Pending(ctx)
	if len(rows) != 0 {
		t.Fatal("successful replay not acknowledged")
	}
}
func TestMaintenanceParticipatesInActualReviewClaimTransaction(t *testing.T) {
	s, api := localStore(t)
	ctx := context.Background()
	progress := reviewprogress.DynamoStore{API: api, Table: s.Table, LifecycleTable: s.Table}
	req := reviewprogress.Request{RepositoryID: 10, PullNumber: 4, RunID: "run-one", Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40), Automatic: true, Limit: 2}
	if _, e := progress.Admit(ctx, req); e != nil {
		t.Fatal(e)
	}
	st, _ := s.Read(ctx)
	closed := st
	closed.AdmissionOpen = false
	if e := s.Save(ctx, st, closed); e != nil {
		t.Fatal(e)
	}
	req.RunID = "run-two"
	req.Head = strings.Repeat("c", 40)
	if _, e := progress.Admit(ctx, req); !errors.Is(e, maintenance.ErrPaused) {
		t.Fatalf("claim crossed closed admission: %v", e)
	}
	if e := s.Barrier().Register(ctx, maintenance.LambdaWriter("settings", time.Now()), true); !errors.Is(e, maintenance.ErrPaused) {
		t.Fatalf("writer crossed closed gate: %v", e)
	}
	// A preexisting review retains its idempotent claim while it drains.
	req.RunID = "run-one"
	req.Head = strings.Repeat("a", 40)
	if _, e := progress.Admit(ctx, req); e != nil {
		t.Fatalf("draining run lost its admission: %v", e)
	}
}

type boundedTasks struct {
	PhaseTasks
	plan func(context.Context, *Operation) (bool, error)
}

func (t boundedTasks) Plan(ctx context.Context, o *Operation) (bool, error) { return t.plan(ctx, o) }
func (t boundedTasks) Reconcile(context.Context, *Operation) (bool, error)  { return true, nil }
func TestCancellationWinsBeforeFirstReleaseMutation(t *testing.T) {
	s, _ := localStore(t)
	ctx := context.Background()
	st, _ := s.Read(ctx)
	native := &nativeExecutions{executions: map[string]*sfn.DescribeExecutionOutput{}}
	c := Controller{Store: s, SFN: native, Machine: "arn:aws:states:us-east-1:111122223333:stateMachine:Lifecycle"}
	target := fixtureCandidate()
	id := strings.Repeat("e", 64)
	if e := c.Start(ctx, 1, Readiness(st, target), target, id); e != nil {
		t.Fatal(e)
	}
	st, _ = s.Read(ctx)
	planState := st
	planState.Operation.Phase = "plan"
	if e := s.Save(ctx, st, planState); e != nil {
		t.Fatal(e)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	tasks := boundedTasks{plan: func(_ context.Context, o *Operation) (bool, error) {
		close(entered)
		<-release
		o.PlanHash = "planned"
		return true, nil
	}}
	w := Worker{Controller: c, Tasks: tasks}
	done := make(chan error, 1)
	go func() { _, e := w.Tick(ctx, Tick{Operation: id, Execution: planState.Operation.Execution}); done <- e }()
	<-entered
	st, _ = s.Read(ctx)
	if e := c.Action(ctx, 1, st.Revision, "cancel"); e != nil {
		t.Fatal(e)
	}
	close(release)
	if e := <-done; !errors.Is(e, ErrStale) {
		t.Fatalf("apply transition defeated saved cancellation: %v", e)
	}
	st, _ = s.Read(ctx)
	if st.Operation.ApplyStarted || !st.Operation.Cancel {
		t.Fatal("release mutation authorized after cancel")
	}
	result, e := w.Tick(ctx, Tick{Operation: id, Execution: st.Operation.Execution})
	if e != nil || !result.Done {
		t.Fatalf("cancel reopen: %+v %v", result, e)
	}
	st, _ = s.Read(ctx)
	if !st.AdmissionOpen || !st.WritersOpen || st.Operation.Hold || st.Operation.Phase != "canceled" {
		t.Fatalf("cancel did not restore prior state: %+v", st)
	}
}
func TestCancellationAfterFailureUsesTerminatedPredecessor(t *testing.T) {
	s, _ := localStore(t)
	ctx := context.Background()
	st, _ := s.Read(ctx)
	native := &nativeExecutions{executions: map[string]*sfn.DescribeExecutionOutput{}}
	c := Controller{Store: s, SFN: native, Machine: "arn:aws:states:us-east-1:111122223333:stateMachine:Lifecycle"}
	target := fixtureCandidate()
	id := strings.Repeat("e", 64)
	if e := c.Start(ctx, 1, Readiness(st, target), target, id); e != nil {
		t.Fatal(e)
	}
	st, _ = s.Read(ctx)
	next := st
	next.Operation.Phase = "backup_failed"
	if e := s.Save(ctx, st, next); e != nil {
		t.Fatal(e)
	}
	st, _ = s.Read(ctx)
	if e := c.Action(ctx, 1, st.Revision, "cancel"); e == nil {
		t.Fatal("continuation started while predecessor running")
	}
	old := st.Operation.Execution
	native.executions[old].Status = stypes.ExecutionStatusSucceeded
	if e := c.Action(ctx, 1, st.Revision, "cancel"); e != nil {
		t.Fatal(e)
	}
	st, _ = s.Read(ctx)
	if st.Operation.ID != id || st.Operation.Attempt != 2 || st.Operation.Execution == old || st.Operation.Predecessor != old || !st.Operation.Cancel {
		t.Fatalf("invalid continuation: %+v", st.Operation)
	}
}

func TestSimultaneousOwnerStartsCannotCreateTwoOperations(t *testing.T) {
	s, _ := localStore(t)
	ctx := context.Background()
	st, _ := s.Read(ctx)
	native := &nativeExecutions{executions: map[string]*sfn.DescribeExecutionOutput{}}
	c := Controller{Store: s, SFN: native, Machine: "arn:aws:states:us-east-1:111122223333:stateMachine:Lifecycle"}
	target := fixtureCandidate()
	ready := Readiness(st, target)
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, id := range []string{strings.Repeat("e", 64), strings.Repeat("f", 64)} {
		go func(id string) { <-start; results <- c.Start(ctx, 1, ready, target, id) }(id)
	}
	close(start)
	successes := 0
	for range 2 {
		if <-results == nil {
			successes++
		}
	}
	if successes != 1 || native.starts != 1 {
		t.Fatalf("simultaneous starts: successes=%d native starts=%d", successes, native.starts)
	}
}

func TestDelayedUnadmittedRunCannotCrossReopenedEpoch(t *testing.T) {
	s, api := localStore(t)
	ctx := context.Background()
	st, _ := s.Read(ctx)
	current := st
	current.AdmissionEpoch = 1
	if e := s.Save(ctx, st, current); e != nil {
		t.Fatal(e)
	}
	progress := reviewprogress.DynamoStore{API: api, Table: s.Table, LifecycleTable: s.Table}
	old := reviewprogress.Request{RepositoryID: 10, PullNumber: 4, RunID: "admitted-before-update", Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40), LifecycleEpoch: 1}
	if _, e := progress.Admit(ctx, old); e != nil {
		t.Fatal(e)
	}
	st, _ = s.Read(ctx)
	closed := st
	closed.AdmissionEpoch = 2
	closed.AdmissionOpen = false
	if e := s.Save(ctx, st, closed); e != nil {
		t.Fatal(e)
	}
	st, _ = s.Read(ctx)
	reopened := st
	reopened.AdmissionOpen = true
	if e := s.Save(ctx, st, reopened); e != nil {
		t.Fatal(e)
	}
	delayed := old
	delayed.RunID = "delayed-before-update"
	if _, e := progress.Admit(ctx, delayed); !errors.Is(e, maintenance.ErrPaused) {
		t.Fatalf("obsolete unadmitted work crossed reopen: %v", e)
	}
	if _, e := progress.Admit(ctx, old); e != nil {
		t.Fatalf("existing draining claim was invalidated: %v", e)
	}
	delayed.RunID = "latest-after-reopen"
	delayed.LifecycleEpoch = 2
	if _, e := progress.Admit(ctx, delayed); e != nil {
		t.Fatalf("latest eligible attempt rejected: %v", e)
	}
}

func TestProductionSizedStartPersistsOnlyImmutableReleaseReferences(t *testing.T) {
	s, _ := localStore(t)
	ctx := context.Background()
	st, _ := s.Read(ctx)
	target := fixtureCandidate()
	if file := os.Getenv("MAR_LIFECYCLE_TEST_RELEASE"); file != "" {
		raw, e := os.ReadFile(file)
		if e != nil {
			t.Fatal(e)
		}
		b, e := install.DecodeBundle(raw)
		if e != nil {
			t.Fatal(e)
		}
		target.Bundle = b
		target.ReleaseBytes = raw
	} else {
		var app map[string]any
		if e := json.Unmarshal(target.Bundle.ApplicationTemplate, &app); e != nil {
			t.Fatal(e)
		}
		app["Metadata"] = map[string]string{"production-sized-contract": strings.Repeat("x", 600000)}
		target.Bundle.ApplicationTemplate = mustJSON(app)
		target.ReleaseBytes = mustJSON(target.Bundle)
	}
	if len(target.ReleaseBytes) < 350000 {
		t.Fatal("test does not cover production-sized release templates")
	}
	hash := sha256.Sum256(target.ReleaseBytes)
	target.Compatibility.ReleaseSHA = hex.EncodeToString(hash[:])
	target.Compatibility.BundleID = target.Bundle.ID()
	target.Compatibility.ControllerDigest = strings.Split(target.Bundle.Images["management"], "@")[1]
	target.Release = ObjectRef{Key: "releases/accepted/release.json", SHA256: target.Compatibility.ReleaseSHA, Bytes: int64(len(target.ReleaseBytes))}
	native := &nativeExecutions{executions: map[string]*sfn.DescribeExecutionOutput{}}
	controller := Controller{Store: s, SFN: native, Machine: "arn:aws:states:us-east-1:111122223333:stateMachine:Lifecycle"}
	if e := controller.Start(ctx, 1, Readiness(st, target), target, strings.Repeat("e", 64)); e != nil {
		t.Fatal(e)
	}
	saved, e := s.Read(ctx)
	if e != nil {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(saved)
	if len(raw) > 60000 || len(saved.Operation.Target.Bundle.ApplicationTemplate) != 0 || saved.Operation.Target.Release.SHA256 != target.Compatibility.ReleaseSHA {
		t.Fatalf("operation embeds templates or lost immutable pins: bytes=%d", len(raw))
	}
	t.Logf("real release bytes=%d durable control bytes=%d", len(target.ReleaseBytes), len(raw))
}

func TestInitializedZeroEpochCannotAdmitAfterFirstMaintenance(t *testing.T) {
	s, api := localStore(t)
	ctx := context.Background()
	before, err := s.Read(ctx)
	if err != nil || before.AdmissionEpoch != 0 {
		t.Fatalf("must exercise actual Initialize default: %+v %v", before, err)
	}
	progress := reviewprogress.DynamoStore{API: api, Table: s.Table, LifecycleTable: s.Table}
	original := reviewprogress.Request{RepositoryID: 10, PullNumber: 4, RunID: "initial-zero-admitted", Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40), LifecycleEpoch: before.AdmissionEpoch}
	if _, err := progress.Admit(ctx, original); err != nil {
		t.Fatal(err)
	}
	closed := before
	closed.AdmissionOpen = false
	closed.AdmissionEpoch++
	if err := s.Save(ctx, before, closed); err != nil {
		t.Fatal(err)
	}
	closed, err = s.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reopened := closed
	reopened.AdmissionOpen = true
	if err := s.Save(ctx, closed, reopened); err != nil {
		t.Fatal(err)
	}
	delayed := original
	delayed.RunID = "initial-zero-delayed"
	_, err = progress.Admit(ctx, delayed)
	claim, read := api.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), ConsistentRead: aws.Bool(true), Key: map[string]dtypes.AttributeValue{"pk": maintenance.S("review-progress"), "sk": maintenance.S("10/4/run/" + delayed.RunID)}})
	if !errors.Is(err, maintenance.ErrPaused) || read != nil || claim == nil || len(claim.Item) != 0 {
		t.Fatalf("initial zero epoch crossed first reopen: admission=%v claim=%+v read=%v", err, claim, read)
	}
	if _, err := progress.Admit(ctx, original); err != nil {
		t.Fatalf("already admitted reentry lost: %v", err)
	}
	delayed.RunID = "current-first-upgrade"
	delayed.LifecycleEpoch = reopened.AdmissionEpoch
	if _, err := progress.Admit(ctx, delayed); err != nil {
		t.Fatalf("current epoch rejected: %v", err)
	}
	disabled := reviewprogress.DynamoStore{API: api, Table: s.Table}
	delayed.RunID = "lifecycle-disabled"
	delayed.LifecycleEpoch = 0
	if _, err := disabled.Admit(ctx, delayed); err != nil {
		t.Fatalf("disabled lifecycle compatibility lost: %v", err)
	}
}
