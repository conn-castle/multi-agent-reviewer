package cloudstage_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	. "github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/webhook"
)

// Exercise the public receiver/admission boundary with real S3, DynamoDB and
// settings. Compact explicit cases encode policy, not a copy of historical runs.
func TestWebhookAdmissionSequence(t *testing.T) {
	t.Helper()
	if os.Getenv("MAR_SERVICE_QUALIFICATION") != "1" {
		t.Skip("requires local service qualification")
	}
	endpoint := func(name string) string {
		e := os.Getenv("MAR_QUALIFICATION_" + name + "_ENDPOINT")
		u, err := url.Parse(e)
		if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" {
			t.Fatal("loopback service endpoint required")
		}
		return e
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	creds := credentials.NewStaticCredentialsProvider("test", "test", "")
	db := dynamodb.New(dynamodb.Options{Region: "us-east-1", BaseEndpoint: aws.String(endpoint("DYNAMODB")), Credentials: creds})
	s3api := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(endpoint("S3")), UsePathStyle: true, Credentials: creds})
	id, err := artifacts.NewID()
	if err != nil {
		t.Fatal(err)
	}
	table, bucket := "mar-connected-"+id, "mar-connected-"+id
	_, err = db.CreateTable(ctx, &dynamodb.CreateTableInput{TableName: &table, BillingMode: types.BillingModePayPerRequest, KeySchema: []types.KeySchemaElement{{AttributeName: aws.String("pk"), KeyType: types.KeyTypeHash}, {AttributeName: aws.String("sk"), KeyType: types.KeyTypeRange}}, AttributeDefinitions: []types.AttributeDefinition{{AttributeName: aws.String("pk"), AttributeType: types.ScalarAttributeTypeS}, {AttributeName: aws.String("sk"), AttributeType: types.ScalarAttributeTypeS}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := dynamodb.NewTableExistsWaiter(db).Wait(ctx, &dynamodb.DescribeTableInput{TableName: &table}, time.Minute); err != nil {
		t.Fatal(err)
	}
	// Admission begins at epoch zero in the fixture.
	control := maintenance.Key(maintenance.Control)
	control["admission_open"] = &types.AttributeValueMemberBOOL{Value: true}
	control["admission_epoch"] = maintenance.N(0)
	if _, err := db.PutItem(ctx, &dynamodb.PutItemInput{TableName: &table, Item: control}); err != nil {
		t.Fatal(err)
	}
	if _, err := s3api.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &bucket}); err != nil {
		t.Fatal(err)
	}
	store := &artifacts.S3{Client: s3api}
	settings := reviewsettings.Defaults()
	settings.Instances = []reviewsettings.Instance{
		{ID: "first", Label: "First", Provider: "codex", Reviewer: reviewsettings.Reviewer{Enabled: true, Selection: reviewsettings.Selection{Model: "gpt-5.6-sol", Reasoning: "high"}}},
		{ID: "second", Label: "Second", Provider: "codex", Reviewer: reviewsettings.Reviewer{Enabled: true, Selection: reviewsettings.Selection{Model: "gpt-5.6-sol", Reasoning: "medium"}}},
	}

	settings.Normalize = &reviewsettings.AgentSelection{Agent: "claude", Selection: reviewsettings.Selection{Model: "haiku", Reasoning: "medium"}}
	settings.Consolidate = &reviewsettings.AgentSelection{Agent: "codex", Selection: reviewsettings.Selection{Model: "luna", Reasoning: "high"}}
	document := reviewsettings.Document{Revision: 8, Defaults: settings, Repositories: map[string]reviewsettings.Override{}}
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.PutItem(ctx, &dynamodb.PutItemInput{TableName: &table, Item: map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: reviewsettings.Key}, "sk": &types.AttributeValueMemberS{Value: "value"}, "revision": &types.AttributeValueMemberN{Value: strconv.FormatInt(document.Revision, 10)}, "data": &types.AttributeValueMemberS{Value: string(data)}}})
	if err != nil {
		t.Fatal(err)
	}
	settingsStore := reviewsettings.DynamoStore{API: db, Table: table}
	intents := lifecycle.Store{API: db, Table: table}
	accepted := 0
	cases := []struct {
		name, event, action, head, decision string
		status                              int
		ordinal                             int64
	}{
		{"unrelated_check", "check_suite", "completed", "a", "", 200, 0},
		{"edited", "pull_request", "edited", "a", "", 200, 0},
		{"initial", "pull_request", "opened", "a", "accepted", 202, 1},
		{"duplicate", "pull_request", "synchronize", "a", "duplicate_head", 202, 0},
		{"followup_one", "pull_request", "synchronize", "b", "accepted", 202, 2},
		{"followup_two", "pull_request", "synchronize", "c", "accepted", 202, 3},
		{"limit", "pull_request", "synchronize", "d", "review_limit_reached", 202, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			payload := []byte(fmt.Sprintf(`{"action":%q,"number":7,"installation":{"id":123},"repository":{"id":42,"full_name":"acme/widget"},"pull_request":{"state":"open","head":{"sha":%q},"base":{"sha":%q}}}`, c.action, strings.Repeat(c.head, 40), strings.Repeat("f", 40)))
			h := webhook.Handler{Lifecycle: intents, Store: store, Secret: func(context.Context) ([]byte, error) { return []byte("synthetic-secret"), nil }, Bucket: bucket, InstallationID: 123}
			mac := hmac.New(sha256.New, []byte("synthetic-secret"))
			mac.Write(payload)
			req := events.LambdaFunctionURLRequest{Body: string(payload), Headers: map[string]string{"x-github-event": c.event, "x-github-delivery": c.name, "x-hub-signature-256": "sha256=" + hex.EncodeToString(mac.Sum(nil))}, RequestContext: events.LambdaFunctionURLRequestContext{HTTP: events.LambdaFunctionURLRequestContextHTTPDescription{Method: "POST"}}}
			response, err := h.Handle(ctx, req)
			if err != nil || response.StatusCode != c.status {
				t.Fatalf("routing status=%d err=%v expected=%d", response.StatusCode, err, c.status)
			}
			pending, err := intents.Pending(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if c.status != 202 {
				if len(pending) != 0 {
					t.Fatal("ignored event scheduled downstream work")
				}
				return
			}
			accepted++
			if len(pending) != 1 || pending[0].Delivery != c.name ||
				pending[0].RepositoryID != 42 || pending[0].Pull != 7 ||
				pending[0].InstallationID != 123 || pending[0].Kind != "automatic" {
				t.Fatalf("eligible delivery must retain its replay intent: %+v", pending)
			}
			intent := pending[0]
			// Model Replay encoding the request after the receiver commits the intent.
			savedSettings, err := settingsStore.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			resolved, err := savedSettings.Resolve(intent.RepositoryID)
			if err != nil {
				t.Fatal(err)
			}
			frozen, err := hosted.NewExecutionInput(hosted.StartOptions{Automatic: true, Repository: intent.Repository, PullNumber: intent.Pull, Bucket: bucket, Settings: &resolved})
			if err != nil {
				t.Fatal(err)
			}
			execution, err := hosted.EncodeExecution(ctx, frozen, store)
			if err != nil {
				t.Fatal(err)
			}
			input, err := DecodeExecutionInput(execution)
			if err != nil {
				t.Fatal(err)
			}
			if input.StoredInput == nil {
				t.Fatal("replay must persist the immutable execution input")
			}
			var event struct {
				Repository  struct{ ID int64 }
				PullRequest struct{ Head, Base struct{ SHA string } } `json:"pull_request"`
			}
			if err := json.Unmarshal(payload, &event); err != nil {
				t.Fatal(err)
			}
			host := Host{Store: store, Progress: reviewprogress.DynamoStore{API: db, Table: table, LifecycleTable: table}, Mint: func(context.Context, string, string, bool) (string, error) { return "synthetic", nil }, ResolveIdentity: func(context.Context, string, string, int) (prepare.PullIdentity, error) {
				return prepare.PullIdentity{RepositoryID: event.Repository.ID, Head: event.PullRequest.Head.SHA, Base: event.PullRequest.Base.SHA}, nil
			}}
			result, err := Admit(ctx, execution, host)
			expected := c.decision
			if err != nil || result.Decision != expected {
				t.Fatalf("expected initial plus two follow-ups: delivery=%s decision=%s err=%v", c.name, result.Decision, err)
			}
			var saved bytes.Buffer
			if err := store.GetVerified(ctx, bucket, "runs/"+input.RunID+"/execution-input.json", &saved, input.StoredInput.SizeBytes, input.StoredInput.SHA256); err != nil {
				t.Fatal(err)
			}
			// Decode into fresh canonical state: absent scheduling hints must not
			// survive from the compact envelope and alter the admission digest.
			input, err = DecodeExecutionInput(saved.Bytes())
			if err != nil {
				t.Fatal(err)
			}
			input.StoredInput = nil
			if input.Settings == nil || input.Settings.Revision != document.Revision || input.Settings.RepositoryID != 42 || !reflect.DeepEqual(input.Settings.Settings.Instances, document.Defaults.Instances) || input.Settings.Settings.NormalizeSelection() != document.Defaults.NormalizeSelection() {
				t.Fatalf("execution input did not freeze configured reviewers/models/revision: %+v", input.Settings)
			}
			if input.Settings.Settings.NormalizeSelection() != *settings.Normalize || input.Settings.Settings.ConsolidateSelection() != *settings.Consolidate {
				t.Fatal("admitted input lost independent stage selections")
			}
			if len(input.Providers) != 2 {
				t.Fatalf("configured two same-provider reviewer instances became %d", len(input.Providers))
			}
			for i, p := range input.Providers {
				if p.ReviewerID != document.Defaults.Instances[i].ID || p.Provider != document.Defaults.Instances[i].Provider {
					t.Fatalf("configured reviewer identity changed: %+v", p)
				}
			}
			boundInput, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			_, boundHash := artifacts.HashBytes(boundInput)
			input.Admission = &result.Handoff
			var admissionBody bytes.Buffer
			if err := store.GetVerified(ctx, bucket, "runs/"+input.RunID+"/admission.json", &admissionBody, result.Handoff.SizeBytes, result.Handoff.SHA256); err != nil {
				t.Fatal(err)
			}
			var handoff AdmissionHandoff
			err = json.Unmarshal(admissionBody.Bytes(), &handoff)
			if err != nil {
				t.Fatal(err)
			}
			if handoff.InputSHA256 != boundHash || handoff.RepositoryID != 42 || handoff.Admission.RunID != frozen.RunID || !handoff.Admission.Automatic {
				t.Fatalf("handoff not bound to exact delivery input: %+v", handoff)
			}
			if expected == "accepted" {
				if handoff.Admission.Ordinal != c.ordinal || handoff.Admission.Followups != int(c.ordinal)-1 || handoff.Admission.Checkpoint != nil || handoff.Admission.Head != event.PullRequest.Head.SHA || handoff.Admission.Base != event.PullRequest.Base.SHA {
					t.Fatalf("wrong preparation context: %+v", handoff)
				}
				body, _ := json.Marshal(handoff)
				t.Logf("connected_admission_handoff=%s", body)
			} else if handoff.Admission.Rejection != expected {
				t.Fatal("rejected admission must retain policy reason")
			}
			again, err := Admit(ctx, execution, host)
			if err != nil || again != result {
				t.Fatalf("retry changed decision or immutable handoff: %+v %v", again, err)
			}
			if err := intents.Replay(ctx, func(_ context.Context, saved lifecycle.Intent) error {
				if saved != intent {
					t.Fatalf("replayed a different intent: %+v", saved)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			response, err = h.Handle(ctx, req)
			if err != nil || response.StatusCode != 202 {
				t.Fatalf("redelivery was not acknowledged: %+v %v", response, err)
			}
			if pending, err := intents.Pending(ctx); err != nil || len(pending) != 0 {
				t.Fatalf("redelivery re-created completed intent: %+v %v", pending, err)
			}
			// The exported preparation boundary must reject handoff tampering before
			// attempting any GitHub checkout or provider work.
			t.Setenv("GH_TOKEN", "")
			input.Admission.SHA256 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			bad, _ := json.Marshal(input)
			if out, err := Prepare(ctx, bad, host); !errors.Is(err, artifacts.ErrIntegrity) || out.Phase != "verify_admission" || out.Message != "admission handoff failed integrity verification" {
				t.Fatalf("preparation must reject tampered handoff integrity: %+v %v", out, err)
			}
		})
	}
	if accepted != 5 {
		t.Fatalf("eligible deliveries=%d, want5", accepted)
	}
}
