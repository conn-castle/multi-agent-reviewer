package lifecycle

import (
	"context"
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

func fixtureBundle() install.Bundle {
	params := map[string]any{}
	for _, key := range []string{"ArtifactsBucket", "ImageRepositoryName", "GitHubAppId", "GitHubInstallationId", "CatalogURL"} {
		params[key] = map[string]string{"Type": "String"}
	}
	params["LogLevel"] = map[string]string{"Type": "String", "Default": "INFO"}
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
	code := map[string]install.CodeIdentity{}
	for name, parameter := range map[string]string{"management": "ManagementCode", "webhook": "WebhookCode", "review-status": "ReviewStatusCode", "review-recorder": "ReviewRecorderCode"} {
		code[name] = install.IdentifyCode([]byte(name))
		params[parameter] = map[string]string{"Type": "String"}
	}
	app := mustJSON(map[string]any{"Parameters": params, "Outputs": map[string]any{"ReleaseID": map[string]any{"Value": map[string]string{"Ref": "ReleaseID"}}}, "Resources": map[string]any{"Function": map[string]string{"Type": "AWS::Lambda::Function"}}})
	b := install.Bundle{NativeWorkerSHA: strings.Repeat("b", 64), NativeTools: install.EmbeddedNativeRecipe(), NativeRecipe: install.EmbeddedNativeRecipe().ID(), PreparedImages: map[string]string{}, Version: "v1.2.3", Images: images, LambdaCode: code, AssetsTemplate: json.RawMessage(`{"Parameters":{"ReleaseID":{"Type":"String","AllowedPattern":"[a-f0-9]{64}"}},"Outputs":{"ReleaseID":{"Value":{"Ref":"ReleaseID"}}},"Resources":{"Bucket":{"Type":"AWS::S3::Bucket"}}}`), ApplicationTemplate: app, BootstrapTemplate: app}
	for _, p := range install.NativeTargets {
		b.PreparedImages[p] = "sha256:" + strings.Repeat("a", 64)
	}
	b.LifecycleTemplate = json.RawMessage(`{"Parameters":{"ReleaseID":{"Type":"String","AllowedPattern":"[a-f0-9]{64}"},"CatalogURL":{"Type":"String"},"ControllerDigest":{"Type":"String"},"LogLevel":{"Type":"String","Default":"INFO"}},"Outputs":{"ReleaseID":{"Value":{"Ref":"ReleaseID"}}},"Resources":{"Table":{"Type":"AWS::DynamoDB::Table"}}}`)
	b.Schema = strings.Repeat("1", 64)
	return b
}

func fixtureCandidate() Candidate {
	b := fixtureBundle()
	return Candidate{Version: b.Version, BundleID: b.ID(), Schema: b.Schema, ControllerDigest: b.ControllerDigest(), Release: ObjectRef{URL: "https://releases.test/release.json", SHA256: strings.Repeat("e", 64), Bytes: 100}, Worker: ObjectRef{URL: "https://releases.test/worker", SHA256: b.NativeWorkerSHA, Bytes: 100}}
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
	b := Binding{OwnerLogin: "owner", Account: "111122223333", Region: "us-east-1", OwnerID: 1, AppID: 2, InstallationID: 3, AppStack: "app", AssetsStack: "assets", Origin: "https://lifecycle.test", Installed: strings.Repeat("c", 64), Version: "v1.0.0", Schema: strings.Repeat("1", 64)}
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
	arn := strings.Replace(aws.ToString(in.StateMachineArn), ":stateMachine:", ":execution:", 1) + ":" + aws.ToString(in.Name)
	n.executions[arn] = &sfn.DescribeExecutionOutput{ExecutionArn: aws.String(arn), Input: in.Input, Status: stypes.ExecutionStatusRunning}
	if n.lost {
		n.lost = false
		return nil, errors.New("lost native response")
	}
	return &sfn.StartExecutionOutput{ExecutionArn: aws.String(arn)}, nil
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

func TestSimultaneousOwnerStartsCannotCreateTwoOperations(t *testing.T) {
	s, _ := localStore(t)
	ctx := context.Background()
	st, _ := s.Read(ctx)
	native := &nativeExecutions{executions: map[string]*sfn.DescribeExecutionOutput{}}
	stacks := newFakeCloud(st.Binding.Installed)
	stacks.stacks["MarAssets"].StackName, stacks.stacks["MultiAgentReviewer"].StackName = aws.String(st.Binding.AssetsStack), aws.String(st.Binding.AppStack)
	c := Controller{Store: s, SFN: native, Stacks: stacks, Machine: "arn:aws:states:us-east-1:111122223333:stateMachine:Lifecycle"}
	target := fixtureCandidate()
	ready := Readiness(st, target)
	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() { <-start; results <- c.Start(ctx, 1, ready, target) }()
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
}
