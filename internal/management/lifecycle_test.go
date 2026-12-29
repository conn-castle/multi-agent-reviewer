package management

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dt "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

type lifecycleRead struct {
	maintenance.API
	state lifecycle.State
}

func (s lifecycleRead) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if key, ok := in.Key["sk"].(*dt.AttributeValueMemberS); !ok || key.Value != maintenance.Control {
		return &dynamodb.GetItemOutput{}, nil
	}
	raw, _ := json.Marshal(s.state)
	return &dynamodb.GetItemOutput{Item: map[string]dt.AttributeValue{"data": maintenance.S(string(raw)), "admission_open": &dt.AttributeValueMemberBOOL{Value: s.state.AdmissionOpen}, "admission_epoch": maintenance.N(s.state.AdmissionEpoch)}}, nil
}
func TestAcceptedLifecycleDeliveryLaunchReceiptDoesNotExpireDuringLongRecovery(t *testing.T) {
	f, cloud, _, _, _, _ := liveStartFixture(t)
	state := lifecycle.State{AdmissionOpen: true, AdmissionEpoch: 7, Binding: lifecycle.Binding{InstallationID: 3, AppTable: "application"}}
	f.h.Lifecycle = &lifecycle.AWS{Store: lifecycle.Store{API: lifecycleRead{state: state}, Table: "lifecycle"}}
	result, e := f.h.ReplayIntent(context.Background(), lifecycle.Intent{RepositoryID: 42, Repository: "acme/widget", Pull: 7, SenderID: f.config.Owner.ID, InstallationID: 3, Delivery: "durable-owner-request", Kind: "manual"}, 7)
	if e != nil {
		t.Fatal(e)
	}
	if result.RunID == "" || len(cloud.starts) != 1 {
		t.Fatalf("no native attempt %+v", result)
	}
	receipts := 0
	for key, record := range f.store.records {
		if strings.HasPrefix(key, "lifecycle-review:") {
			receipts++
			wantMin := f.now.Add(29 * 24 * time.Hour).Unix()
			wantMax := f.now.Add(31 * 24 * time.Hour).Unix()
			if record.Expires < wantMin || record.Expires > wantMax || record.ReviewStart == nil {
				t.Fatalf("accepted delivery TTL or native identity wrong: %+v", record)
			}
		}
	}
	if receipts != 1 {
		t.Fatalf("durable per-delivery receipts=%d", receipts)
	}
}

func TestUnadmittedReplayRefreezesOnlyAfterEpochChanges(t *testing.T) {
	f, cloud, _, store, _, _ := liveStartFixture(t)
	ctx := t.Context()
	state := lifecycle.State{AdmissionOpen: true, AdmissionEpoch: 7, Binding: lifecycle.Binding{InstallationID: 3, AppTable: "application"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		_, _ = w.Write([]byte(`{"Item":{}}`))
	}))
	defer server.Close()
	f.h.Lifecycle = &lifecycle.AWS{Store: lifecycle.Store{API: lifecycleRead{state: state}, Table: "lifecycle"}, Dynamo: dynamodb.NewFromConfig(aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(server.URL), Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})}
	f.h.Reviews.Claims = &reviewprogress.DynamoStore{API: f.h.Lifecycle.Dynamo, Table: "application"}
	intent := lifecycle.Intent{RepositoryID: 42, Repository: "acme/widget", Pull: 7, InstallationID: 3, Delivery: "failed-unadmitted", Kind: "automatic"}
	if _, e := f.h.ReplayIntent(ctx, intent, state.AdmissionEpoch); e != nil {
		t.Fatal(e)
	}
	for _, execution := range cloud.executions {
		execution.Status = "FAILED"
	}
	for range 3 {
		if _, e := f.h.ReplayIntent(ctx, intent, state.AdmissionEpoch); e == nil || !strings.Contains(e.Error(), "stopped before it started reviewing") {
			t.Fatalf("missing saved blocker: %v", e)
		}
	}
	if len(cloud.starts) != 1 {
		t.Fatalf("failed request launched %d executions", len(cloud.starts))
	}

	loadFrozen := func(index int) cloudstage.PrepareRequest {
		t.Helper()
		input, err := cloudstage.DecodeExecutionInput([]byte(aws.ToString(cloud.starts[index].Input)))
		if err != nil {
			t.Fatal(err)
		}
		if input.StoredInput == nil {
			t.Fatal("replay did not pass an immutable input reference")
		}
		if err := cloudstage.HydrateExecution(ctx, store, &input); err != nil {
			t.Fatal(err)
		}
		if input.Settings == nil || input.Deployment == nil {
			t.Fatal("replay did not freeze settings and deployment")
		}
		return input
	}
	first := loadFrozen(0)
	doc, err := f.h.Settings.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	normalize := doc.Defaults.NormalizeSelection()
	normalize.Model = "updated-replay-model"
	doc.Defaults.Normalize = &normalize
	if err := f.h.Settings.Save(ctx, doc, doc.Revision); err != nil {
		t.Fatal(err)
	}
	snapshot, err := deployment.Load(ctx, store, first.Bucket, *first.Deployment)
	if err != nil {
		t.Fatal(err)
	}
	prepare := snapshot.Tasks["prepare"]
	prepare.Definition = "arn:aws:ecs:us-east-1:123456789012:task-definition/prepare:2"
	snapshot.Tasks["prepare"] = prepare
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	f.h.Reviews.Parameters = &connectionCloud{values: map[string]string{deployment.Parameter: string(raw)}}

	state.AdmissionEpoch++
	f.h.Lifecycle.Store.API = lifecycleRead{state: state}
	replayed, err := f.h.ReplayIntent(ctx, intent, state.AdmissionEpoch)
	if err != nil || replayed.RunID == first.RunID || len(cloud.starts) != 2 {
		t.Fatalf("reopening did not launch a new replay: %+v, %v, starts=%d", replayed, err, len(cloud.starts))
	}
	current := loadFrozen(1)
	if current.RunID != replayed.RunID || current.LifecycleEpoch != state.AdmissionEpoch ||
		current.Settings.Revision != doc.Revision+1 || current.Settings.Settings.NormalizeSelection() != normalize ||
		first.Settings.Settings.NormalizeSelection() == normalize || *current.Deployment == *first.Deployment {
		t.Fatalf("replay did not use the new epoch and configuration: %+v", current)
	}
	retained, err := deployment.Load(ctx, store, current.Bucket, *current.Deployment)
	if err != nil || retained.Tasks["prepare"] != prepare {
		t.Fatalf("replay retained the wrong deployment: %+v, %v", retained, err)
	}
}

func TestOpenLifecycleKeepsSynchronousValidatedManualStart(t *testing.T) {
	f, cloud, _, _, form, post := liveStartFixture(t)
	_, retained, _ := nativeReentryClient(t, false, false)
	f.h.Lifecycle = retained
	code, original, body := post(form("22345678-1234-4234-8234-123456789abc"))
	if summary := original; code != 200 || summary.ID == "" || strings.Contains(body, `"queued"`) || len(cloud.starts) != 1 {
		t.Fatalf("open admission did not start normal review: %d %s", code, body)
	}
	f.h.InstallationComplete = func(context.Context) (bool, string, error) { return false, "Finish installation first.", nil }
	if code, _, body := post(form("32345678-1234-4234-8234-123456789abc")); code != 409 || !strings.Contains(body, "review_not_ready") || len(cloud.starts) != 1 {
		t.Fatalf("unready request acknowledged: %d %s", code, body)
	}
	before, err := retained.Store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	paused := before
	paused.AdmissionOpen = false
	if err := retained.Store.Save(context.Background(), before, paused); err != nil {
		t.Fatal(err)
	}
	if code, _, body := post(form("42345678-1234-4234-8234-123456789abc")); code != 202 || !strings.Contains(body, `"queued":true`) || len(cloud.starts) != 1 {
		t.Fatalf("paused request was not retained: %d %s", code, body)
	}
	if pending, err := retained.Store.Pending(context.Background()); err != nil || len(pending) != 1 || pending[0].Pull != 7 {
		t.Fatalf("accepted request was not durable: %+v %v", pending, err)
	}
	if code, summary, body := post(form("22345678-1234-4234-8234-123456789abc")); code != 200 || summary.ID != original.ID || strings.Contains(body, `"queued"`) {
		t.Fatalf("frozen request became a duplicate maintenance intent: %d %s", code, body)
	}
	if pending, err := retained.Store.Pending(context.Background()); err != nil || len(pending) != 1 {
		t.Fatal("confirming frozen review created another intent")
	}
}

type countedLifecycleRead struct {
	lifecycleRead
	t                   *testing.T
	reads, queries      int
	readErr, pendingErr error
}

func (s *countedLifecycleRead) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	s.reads++
	if d, ok := ctx.Deadline(); !ok || time.Until(d) > 2*time.Second {
		s.t.Fatal("lifecycle read escaped display budget")
	}
	if s.readErr != nil {
		return nil, s.readErr
	}
	return s.lifecycleRead.GetItem(ctx, in, opts...)
}
func (s *countedLifecycleRead) Query(ctx context.Context, _ *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	s.queries++
	if d, ok := ctx.Deadline(); !ok || time.Until(d) > 2*time.Second {
		s.t.Fatal("lifecycle count escaped display budget")
	}
	return &dynamodb.QueryOutput{Count: 3}, s.pendingErr
}
func TestWorkspaceUsesOneBoundedLifecycleSummary(t *testing.T) {
	f, _, _, _, _, _ := liveStartFixture(t)
	api := &countedLifecycleRead{t: t}
	f.h.Lifecycle = &lifecycle.AWS{Store: lifecycle.Store{API: api, Table: "fixture"}}
	f.h.Licensing.Client = licensing.NewClient()
	cookie := f.login(t)
	read := func(version string, op *lifecycle.Operation, readErr, pendingErr error) lifecycle.Summary {
		api.state = lifecycle.State{Binding: lifecycle.Binding{Version: version, Origin: "https://syntheticupdate.lambda-url.us-east-1.on.aws"}, Operation: op}
		api.reads, api.queries, api.readErr, api.pendingErr = 0, 0, readErr, pendingErr
		var view workspaceView
		if res := f.request("GET", "/api/workspace", nil, cookie); res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &view) != nil || view.Update == nil {
			t.Fatalf("workspace summary unavailable: %d %s", res.Code, res.Body.String())
		}
		return *view.Update
	}
	if u := read("v1.0.0", &lifecycle.Operation{Phase: "running", Step: "backup", Target: lifecycle.Candidate{Version: "v1.2.3"}}, nil, nil); u.Installed != "v1.0.0" || u.Available != "v1.2.3" || u.Phase != "backup" || u.Pending != 3 || u.Blocker != "" || api.reads != 1 || api.queries != 1 {
		t.Fatalf("unexpected running summary: %+v (%d/%d)", u, api.reads, api.queries)
	}
	if u := read("v1.2.3", &lifecycle.Operation{Phase: "complete"}, nil, errors.New("count failed")); u.Installed != "v1.2.3" || u.Blocker == "" || api.reads != 1 || api.queries != 1 {
		t.Fatalf("upgrade version lost on status error: %+v", u)
	}
	if u := read("", nil, lifecycle.ErrMissing, nil); u.Installed != "" || u.Blocker == "" || api.reads != 1 || api.queries != 0 {
		t.Fatalf("missing state did not report unavailable version: %+v", u)
	}
}

func TestManualIntentReplaysSavedRepoSettingsOnlyForAuthorizedSender(t *testing.T) {
	f, cloud, _, store, _, _ := liveStartFixture(t)
	ctx := t.Context()
	state := lifecycle.State{AdmissionOpen: true, AdmissionEpoch: 7, Binding: lifecycle.Binding{InstallationID: 3, AppTable: "application"}}
	f.h.Lifecycle = &lifecycle.AWS{Store: lifecycle.Store{API: lifecycleRead{state: state}, Table: "lifecycle"}}

	intent := lifecycle.Intent{RepositoryID: 42, Repository: "acme/widget", Pull: 7, SenderID: 88, InstallationID: 3, Delivery: "comment", Kind: "manual"}
	if res, err := f.h.ReplayIntent(ctx, intent, state.AdmissionEpoch); err != nil || !res.Skipped || len(cloud.starts) != 0 {
		t.Fatalf("ungranted sender: %+v, err=%v starts=%d", res, err, len(cloud.starts))
	}
	admin := User{ID: intent.SenderID, Login: "admin"}
	if err := f.store.Create(ctx, grantsKey(f.config), userKey(admin.ID), Record{User: admin, Grant: strings.Repeat("a", 43)}); err != nil {
		t.Fatal(err)
	}
	doc, err := f.h.Settings.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	normalize := doc.Defaults.NormalizeSelection()
	normalize.Model = "repo-saved-normalize-model"
	doc.Repositories = map[string]reviewsettings.Override{
		"42": {Name: "acme/widget", NormalizeFields: &reviewsettings.AgentSelectionOverride{Agent: &normalize.Agent, Model: &normalize.Model, Reasoning: &normalize.Reasoning}},
	}
	if err := f.h.Settings.Save(ctx, doc, doc.Revision); err != nil {
		t.Fatal(err)
	}
	settings, checks := trackReviewChecks(&f.h)
	res, err := f.h.ReplayIntent(ctx, intent, state.AdmissionEpoch)
	if err != nil || res.Skipped || res.RunID == "" || len(cloud.starts) != 1 {
		t.Fatalf("granted administrator: %+v, err=%v starts=%d", res, err, len(cloud.starts))
	}
	input, err := cloudstage.DecodeExecutionInput([]byte(aws.ToString(cloud.starts[0].Input)))
	if err != nil {
		t.Fatal(err)
	}
	if err := cloudstage.HydrateExecution(ctx, store, &input); err != nil {
		t.Fatal(err)
	}
	if *checks != 1 || settings.loads != 1 {
		t.Fatalf("replay checked GitHub %d times and loaded settings %d times", *checks, settings.loads)
	}
	if input.Automatic || input.Settings == nil || input.Settings.Revision != doc.Revision+1 || input.Settings.Settings.NormalizeSelection() != normalize {
		t.Fatalf("expected manual review with saved repository settings: automatic=%t settings=%+v", input.Automatic, input.Settings)
	}
}
