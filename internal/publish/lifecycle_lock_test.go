package publish

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// A Publish task belongs to one review workflow. Once that review's
// registration is finished (an update retired it) or the writer gate is
// closed, Publish must neither publish to GitHub nor record review history;
// while it may write, it publishes and records exactly as before.
func TestPublishWritesOnlyWhileItsReviewMayWrite(t *testing.T) {
	endpoint := os.Getenv("MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT")
	if endpoint == "" {
		t.Skip("set MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT to a disposable loopback DynamoDB service")
	}
	if !strings.HasPrefix(endpoint, "http://127.0.0.1:") {
		t.Fatal("lifecycle test endpoint must be loopback")
	}
	const execution = "arn:aws:states:us-east-1:111122223333:execution:ReviewMachine49B6703C-local:abcdefghijklmnop"
	sum := sha256.Sum256([]byte(execution))
	writer := maintenance.Writer{ID: "sfn-" + hex.EncodeToString(sum[:]), Kind: "sfn", Native: execution, Request: `{"name":"abcdefghijklmnop"}`, LaunchState: "launched"}
	for _, scenario := range []string{"open", "finished", "finished after publication", "finished during the history write", "writers paused"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			api := dynamodb.NewFromConfig(aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")}, func(o *dynamodb.Options) { o.BaseEndpoint = aws.String(endpoint) })
			table := fmt.Sprintf("mar-finalize-lock-test-%d", time.Now().UnixNano())
			if _, e := api.CreateTable(ctx, &dynamodb.CreateTableInput{TableName: aws.String(table), BillingMode: dtypes.BillingModePayPerRequest, KeySchema: []dtypes.KeySchemaElement{{AttributeName: aws.String("pk"), KeyType: dtypes.KeyTypeHash}, {AttributeName: aws.String("sk"), KeyType: dtypes.KeyTypeRange}}, AttributeDefinitions: []dtypes.AttributeDefinition{{AttributeName: aws.String("pk"), AttributeType: dtypes.ScalarAttributeTypeS}, {AttributeName: aws.String("sk"), AttributeType: dtypes.ScalarAttributeTypeS}}}); e != nil {
				t.Fatal(e)
			}
			// Only this uniquely created disposable fixture table is retired.
			t.Cleanup(func() {
				if _, e := api.DeleteTable(context.Background(), &dynamodb.DeleteTableInput{TableName: aws.String(table)}); e != nil {
					t.Errorf("retire owned fixture %s: %v", table, e)
				}
			})
			control := lifecycle.Store{API: api, Table: table}
			if e := control.Initialize(ctx, lifecycle.Binding{OwnerLogin: "owner", Account: "111122223333", Region: "us-east-1", OwnerID: 1, AppID: 2, InstallationID: 3, AppStack: "app", AssetsStack: "assets", Origin: "https://lifecycle.test", Installed: strings.Repeat("c", 64), Version: "v1.0.0", Schema: "schema1"}); e != nil {
				t.Fatal(e)
			}
			barrier := control.Barrier()
			if e := barrier.Register(ctx, writer, true); e != nil {
				t.Fatal(e)
			}
			t.Setenv("MAR_LIFECYCLE_PARENT", execution)
			switch scenario {
			case "finished":
				if e := barrier.Finish(ctx, writer.ID); e != nil {
					t.Fatal(e)
				}
			case "writers paused":
				st, e := control.Read(ctx)
				if e != nil {
					t.Fatal(e)
				}
				next := st
				next.AdmissionOpen, next.WritersOpen = false, false
				if e := control.Save(ctx, st, next); e != nil {
					t.Fatal(e)
				}
			}
			fx := newFixture(t)
			db := NewMemoryDB()
			pub := &FakePublisher{Login: "publisher"}
			deps := Deps{Store: fx.store, DB: db, Publisher: pub, AuthorizeWrite: barrier.AuthorizeWrite}
			switch scenario {
			case "finished after publication":
				deps.AfterGitHub = func() error { return barrier.Finish(ctx, writer.ID) }
			case "finished during the history write":
				deps.DB = retiredMidTransaction{MemoryDB: db, retire: func() error { return barrier.Finish(ctx, writer.ID) }}
			}
			result, err := Run(ctx, fx.request(true), deps)
			switch scenario {
			case "open":
				if err != nil || pub.Creates != 1 || len(db.Runs) != 1 || result.Publication == nil {
					t.Fatalf("a review that may write did not publish and record: err=%v creates=%d runs=%d", err, pub.Creates, len(db.Runs))
				}
				return
			case "finished after publication", "finished during the history write":
				if pub.Creates != 1 || !result.Created {
					t.Fatalf("publication before the review was finished was lost: creates=%d", pub.Creates)
				}
			default:
				if pub.Creates != 0 {
					t.Fatalf("locked-out publish published %d reviews", pub.Creates)
				}
			}
			if err == nil || len(db.Runs) != 0 || len(db.Attempts) != 0 {
				t.Fatalf("locked-out publish recorded history: err=%v runs=%d", err, len(db.Runs))
			}
			var failed *Error
			if !errors.As(err, &failed) || failed.Phase != "lifecycle" || !strings.Contains(err.Error(), "lifecycle registration refused this write") {
				t.Fatalf("refusal is not a diagnosable Publish task failure: %v", err)
			}
			if scenario == "writers paused" && !errors.Is(err, maintenance.ErrPaused) {
				t.Fatalf("closed writer gate lost its paused cause: %v", err)
			}
		})
	}
}

// retiredMidTransaction finishes the review's registration after the history
// statements ran and before the commit-time check, as an update can.
type retiredMidTransaction struct {
	*MemoryDB
	retire func() error
}

func (d retiredMidTransaction) Record(ctx context.Context, rec postgres.Record, beforeCommit func(context.Context) error) (postgres.RecordedPublication, error) {
	if err := d.retire(); err != nil {
		return postgres.RecordedPublication{}, err
	}
	return d.MemoryDB.Record(ctx, rec, beforeCommit)
}

// A passed lifecycle check must be followed directly by the write it allows:
// no timing upload or other I/O may run between them, before the GitHub POST
// or before the history COMMIT. The check's own timing is still recorded.
func TestPublishWritesRightAfterItsLifecycleCheck(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	log := func(call string) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, call)
	}
	ctx, _, err := telemetry.With(context.Background(), timingLog{memStore: &memStore{objects: map[string][]byte{}}, log: log}, "bucket", "runs/abcdefghijklmnop/finalize/timing")
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	publisher := &GitHubPublisher{Client: githubcli.Client{Run: func(ctx context.Context, name string, args []string, opts githubcli.RunOpts) ([]byte, error) {
		if opts.Before != nil {
			if err := opts.Before(ctx); err != nil {
				return nil, err
			}
			opts.Before = nil
		}
		if methodOf(args) == "POST" && !contains(args, "graphql") {
			log("POST")
		}
		return gh.run(ctx, name, args, opts)
	}}}
	fx := newFixture(t)
	db := NewMemoryDB()
	deps := Deps{Store: fx.store, DB: committingDB{MemoryDB: db, log: log}, Publisher: publisher, AuthorizeWrite: func(context.Context) error {
		log("check")
		return nil
	}}
	if _, err := Run(ctx, fx.request(true), deps); err != nil || gh.creates != 1 || len(db.Runs) != 1 {
		t.Fatalf("publish did not publish and record: err=%v creates=%d runs=%d", err, gh.creates, len(db.Runs))
	}
	var checks []string
	for i, call := range calls {
		if call != "check" {
			continue
		}
		next := "nothing"
		if i+1 < len(calls) {
			next = calls[i+1]
		}
		checks = append(checks, next)
	}
	if strings.Join(checks, ",") != "POST,COMMIT" {
		t.Fatalf("each passed check must be followed directly by its write; after each check came %v; calls %v", checks, calls)
	}
	if recorded := strings.Count(strings.Join(calls, ","), "upload lifecycle_write_check completed"); recorded != 2 {
		t.Fatalf("the check's timing was recorded %d times, want 2; calls %v", recorded, calls)
	}
}

// timingLog logs each stage-timing upload by event name and phase.
type timingLog struct {
	*memStore
	log func(string)
}

func (s timingLog) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sha256hex, contentType string) error {
	raw, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	var event struct{ Name, Phase string }
	if err := json.Unmarshal(raw, &event); err != nil {
		return err
	}
	s.log("upload " + event.Name + " " + event.Phase)
	return s.memStore.PutImmutable(ctx, bucket, key, bytes.NewReader(raw), size, sha256hex, contentType)
}

// committingDB logs COMMIT as soon as the commit-time check passes, as
// postgres.Record commits right after it.
type committingDB struct {
	*MemoryDB
	log func(string)
}

func (d committingDB) Record(ctx context.Context, rec postgres.Record, beforeCommit func(context.Context) error) (postgres.RecordedPublication, error) {
	return d.MemoryDB.Record(ctx, rec, func(ctx context.Context) error {
		if err := beforeCommit(ctx); err != nil {
			return err
		}
		d.log("COMMIT")
		return nil
	})
}

// Only the registration's answer that it may not write is reported as a
// refusal; any other failed check withholds the write and says so.
func TestOnlyARefusalIsReportedAsARefusal(t *testing.T) {
	refused, failed := "lifecycle registration refused this write", "lifecycle check failed, so this write was not made"
	for _, c := range []struct {
		name  string
		check error
		shown string
	}{
		{name: "writers paused", check: maintenance.ErrPaused, shown: refused},
		{name: "registration finished", check: fmt.Errorf("verify: %w", maintenance.ErrRefused), shown: refused},
		{name: "lifecycle table unreadable", check: &smithy.OperationError{ServiceID: "DynamoDB", OperationName: "GetItem", Err: errors.New("throttled")}, shown: failed},
		{name: "Lambda registration write failed", check: fmt.Errorf("register maintenance writer: %w", &smithy.OperationError{ServiceID: "DynamoDB", OperationName: "TransactWriteItems", Err: errors.New("throttled")}), shown: failed},
		{name: "empty response", check: errors.New("native task ownership response is empty"), shown: failed},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t)
			db := NewMemoryDB()
			pub := &FakePublisher{Login: "publisher"}
			_, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: db, Publisher: pub, AuthorizeWrite: func(context.Context) error { return c.check }})
			var stage *Error
			if pub.Creates != 0 || len(db.Runs) != 0 || !errors.As(err, &stage) || stage.Phase != "lifecycle" || !errors.Is(err, c.check) || !strings.Contains(err.Error(), c.shown) {
				t.Fatalf("creates=%d runs=%d err=%v, want %q", pub.Creates, len(db.Runs), err, c.shown)
			}
		})
	}
}

type refusalIgnoringPublisher struct{ *FakePublisher }

func (refusalIgnoringPublisher) Create(ctx context.Context, _, _ string, _ int, _ ReviewRequest, authorize func(context.Context) error) (*postgres.Publication, error) {
	_ = authorize(ctx)
	return nil, nil
}

type refusalIgnoringDB struct{ *MemoryDB }

func (refusalIgnoringDB) Record(ctx context.Context, _ postgres.Record, beforeCommit func(context.Context) error) (postgres.RecordedPublication, error) {
	_ = beforeCommit(ctx)
	return postgres.RecordedPublication{}, nil
}

func TestPublishLogsRefusedWriteAsFailed(t *testing.T) {
	for _, tc := range []struct {
		operation    string
		publishFirst bool
	}{
		{operation: "github_publication"},
		{operation: "database_history_write", publishFirst: true},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			logs := logbudgettest.Capture(t, "finalize")
			fx := newFixture(t)
			req := fx.request(true)
			ctx, trace := telemetry.Collect(t.Context(), "finalize", req.RunID)
			ctx = telemetry.WithPhaseLogging(ctx, logctx.PublishPhaseMessage)
			db := NewMemoryDB()
			pub := &FakePublisher{Login: "publisher"}
			deps := Deps{Store: fx.store, DB: db, Publisher: refusalIgnoringPublisher{pub}}
			if tc.publishFirst {
				deps.DB = refusalIgnoringDB{db}
				deps.Publisher = pub
			}
			checks := 0
			deps.AuthorizeWrite = func(context.Context) error {
				checks++
				if tc.publishFirst && checks == 1 {
					return nil
				}
				return maintenance.ErrRefused
			}
			result, err := Run(ctx, req, deps)
			if !errors.Is(err, maintenance.ErrRefused) || (result.Publication != nil) != tc.publishFirst ||
				result.HistoryRunID != "" || len(db.Runs) != 0 {
				t.Fatalf("publication=%+v history=%q runs=%v err=%v", result.Publication, result.HistoryRunID, db.Runs, err)
			}
			var timings, completions []string
			for _, event := range trace.Measurements(ctx).Events {
				if event.Name == tc.operation && event.Phase == "completed" {
					timings = append(timings, event.Outcome)
				}
			}
			for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
				var record struct{ Msg, Operation, Phase, Outcome string }
				if err := json.Unmarshal(line, &record); err != nil {
					t.Fatal(err)
				}
				if record.Msg == logctx.PublishPhaseMessage && record.Operation == tc.operation && record.Phase == "completed" {
					completions = append(completions, record.Outcome)
				}
			}
			if len(timings) != 1 || timings[0] != "failed" || len(completions) != 1 || completions[0] != "failed" {
				t.Fatalf("refused write timing outcomes=%v log outcomes=%v", timings, completions)
			}
		})
	}
}

// A refused GitHub publication is the lifecycle's refusal, unchanged: no POST
// was sent, so it is not a GitHub review-creation failure.
func TestRefusedPublicationIsNotAGitHubFailure(t *testing.T) {
	rendered, err := Render("abcdefghijklmnop", strings.Repeat("b", 40), findings.Review{OverallMarkdown: "Looks good.", Event: findings.EventComment})
	if err != nil {
		t.Fatal(err)
	}
	gh := newPublicationGitHub(t)
	refusal := errors.New("refused")
	created, err := gh.publisher().Create(context.Background(), "acme", "widget", 3, rendered, func(context.Context) error { return refusal })
	if err != refusal || created != nil || gh.creates != 0 {
		t.Fatalf("Create=%+v, %v; creates=%d", created, err, gh.creates)
	}
}

// A write whose owner can never write (its task registration does not exist,
// or the write has no registered owner) is refused, not reported as a check
// that might pass on retry; an empty DynamoDB response for the parent's
// registration is a failed check, not a refusal.
func TestPermanentDenialsAreRefusals(t *testing.T) {
	endpoint := os.Getenv("MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT")
	if endpoint == "" {
		t.Skip("set MAR_LIFECYCLE_TEST_DYNAMO_ENDPOINT to a disposable loopback DynamoDB service")
	}
	if !strings.HasPrefix(endpoint, "http://127.0.0.1:") {
		t.Fatal("lifecycle test endpoint must be loopback")
	}
	ctx := context.Background()
	api := dynamodb.NewFromConfig(aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")}, func(o *dynamodb.Options) { o.BaseEndpoint = aws.String(endpoint) })
	table := fmt.Sprintf("mar-finalize-denial-test-%d", time.Now().UnixNano())
	if _, e := api.CreateTable(ctx, &dynamodb.CreateTableInput{TableName: aws.String(table), BillingMode: dtypes.BillingModePayPerRequest, KeySchema: []dtypes.KeySchemaElement{{AttributeName: aws.String("pk"), KeyType: dtypes.KeyTypeHash}, {AttributeName: aws.String("sk"), KeyType: dtypes.KeyTypeRange}}, AttributeDefinitions: []dtypes.AttributeDefinition{{AttributeName: aws.String("pk"), AttributeType: dtypes.ScalarAttributeTypeS}, {AttributeName: aws.String("sk"), AttributeType: dtypes.ScalarAttributeTypeS}}}); e != nil {
		t.Fatal(e)
	}
	// Only this uniquely created disposable fixture table is retired.
	t.Cleanup(func() {
		if _, e := api.DeleteTable(context.Background(), &dynamodb.DeleteTableInput{TableName: aws.String(table)}); e != nil {
			t.Errorf("retire owned fixture %s: %v", table, e)
		}
	})
	control := lifecycle.Store{API: api, Table: table}
	if e := control.Initialize(ctx, lifecycle.Binding{OwnerLogin: "owner", Account: "111122223333", Region: "us-east-1", OwnerID: 1, AppID: 2, InstallationID: 3, AppStack: "app", AssetsStack: "assets", Origin: "https://lifecycle.test", Installed: strings.Repeat("c", 64), Version: "v1.0.0", Schema: "schema1"}); e != nil {
		t.Fatal(e)
	}
	for _, c := range []struct {
		name, parent, writer   string
		emptyResponse, refused bool
	}{
		{name: "task registration missing", writer: "ecs-missing", refused: true},
		{name: "no registered owner", refused: true},
		{name: "parent registration response empty", parent: "arn:aws:states:us-east-1:111122223333:execution:ReviewMachine49B6703C-local:abcdefghijklmnop", emptyResponse: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("MAR_LIFECYCLE_PARENT", c.parent)
			t.Setenv("MAR_LIFECYCLE_WRITER", c.writer)
			check := control.Barrier()
			if c.emptyResponse {
				check.API = emptyRegistrationAPI{check.API}
			}
			fx := newFixture(t)
			db := NewMemoryDB()
			pub := &FakePublisher{Login: "publisher"}
			_, err := Run(ctx, fx.request(true), Deps{Store: fx.store, DB: db, Publisher: pub, AuthorizeWrite: check.AuthorizeWrite})
			shown := map[bool]string{true: "lifecycle registration refused this write", false: "lifecycle check failed, so this write was not made"}[c.refused]
			if pub.Creates != 0 || len(db.Runs) != 0 || errors.Is(err, maintenance.ErrRefused) != c.refused || err == nil || !strings.Contains(err.Error(), shown) {
				t.Fatalf("creates=%d runs=%d err=%v", pub.Creates, len(db.Runs), err)
			}
		})
	}
}

// emptyRegistrationAPI answers a registration read with an empty response and
// no error.
type emptyRegistrationAPI struct{ maintenance.API }

func (a emptyRegistrationAPI) GetItem(ctx context.Context, in *dynamodb.GetItemInput, options ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if sk, ok := in.Key["sk"].(*dtypes.AttributeValueMemberS); ok && strings.HasPrefix(sk.Value, "writer/") {
		return nil, nil
	}
	return a.API.GetItem(ctx, in, options...)
}
