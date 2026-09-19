package cloudstage_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sfntypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	. "github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/webhook"
)

type historicalStarter struct{ inputs [][]byte }

func (s *historicalStarter) StartExecution(_ context.Context, in *sfn.StartExecutionInput, _ ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
	s.inputs = append(s.inputs, []byte(*in.Input))
	// Model redelivery after the recorded execution has closed. Standard SFN
	// returns success for the same name/input while running, but AlreadyExists
	// once closed. Both must reuse the immutable original input.
	if len(s.inputs) > 1 {
		return nil, &sfntypes.ExecutionAlreadyExists{}
	}
	return &sfn.StartExecutionOutput{}, nil
}

// This is a new current-code scenario using recorded deliveries, not a claim
// about historical pre-decision state. Start with empty progress and apply the
// documented default: initial review + two automatic follow-ups, no completion.
func TestRegeneratedHistoricalWebhookSequence(t *testing.T) {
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
	if _, err := s3api.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &bucket}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../webhook/testdata/pr28-deliveries.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			ID      string          `json:"id"`
			Event   string          `json:"event"`
			Payload json.RawMessage `json:"payload"`
			Status  int             `json:"status"`
		}
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	store := &artifacts.S3{Client: s3api}
	// Seed the effective six-reviewer configuration recorded for PR28 run
	// jgb09a615ucqwy91. This is explicit scenario configuration, not a claim
	// that every historical delivery saw that settings revision.
	settingsRaw, err := os.ReadFile("testdata/pr28-admission.json")
	if err != nil {
		t.Fatal(err)
	}
	var settingsFixture struct {
		Cases []struct {
			Input struct{ Settings reviewsettings.Snapshot }
		}
	}
	if err := json.Unmarshal(settingsRaw, &settingsFixture); err != nil {
		t.Fatal(err)
	}
	configured := settingsFixture.Cases[0].Input.Settings
	document := reviewsettings.Document{Revision: configured.Revision, Defaults: configured.Settings, Repositories: map[string]reviewsettings.Override{}}
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.PutItem(ctx, &dynamodb.PutItemInput{TableName: &table, Item: map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: reviewsettings.Key}, "sk": &types.AttributeValueMemberS{Value: "value"}, "revision": &types.AttributeValueMemberN{Value: strconv.FormatInt(document.Revision, 10)}, "data": &types.AttributeValueMemberS{Value: string(data)}}})
	if err != nil {
		t.Fatal(err)
	}
	settingsStore := reviewsettings.DynamoStore{API: db, Table: table}
	deploymentMemory := 128
	var firstDeploymentHash string
	accepted := 0
	for i := len(fixture.Cases) - 1; i >= 0; i-- {
		c := fixture.Cases[i]
		t.Run(c.ID, func(t *testing.T) {
			starter := &historicalStarter{}
			h := webhook.Handler{Store: store, Secret: func(context.Context) ([]byte, error) { return []byte("synthetic-secret"), nil }, SFN: starter, Machine: "local-recording-boundary", Bucket: bucket, InstallationID: 160204428}
			h.Settings = settingsStore
			h.Deployment = func(context.Context) (deployment.Snapshot, error) {
				return deployment.Snapshot{SchemaVersion: 1, ImageRepository: "local-replay", Images: map[string]string{"trusted": "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, Tasks: map[string]deployment.Task{"prepare": {Definition: "arn:aws:ecs:us-east-1:123456789012:task-definition/prepare:1", Image: "trusted", CPU: 256, MemoryMiB: 512, TimeoutSeconds: 900}}, Functions: map[string]deployment.Function{"webhook": {MemoryMiB: deploymentMemory, TimeoutSeconds: 8}}, Workflow: deployment.Workflow{TimeoutSeconds: 10800, ProviderConcurrency: 40, PlatformVersion: "LATEST"}}, nil
			}
			mac := hmac.New(sha256.New, []byte("synthetic-secret"))
			mac.Write(c.Payload)
			req := events.LambdaFunctionURLRequest{Body: string(c.Payload), Headers: map[string]string{"x-github-event": c.Event, "x-github-delivery": c.ID, "x-hub-signature-256": "sha256=" + hex.EncodeToString(mac.Sum(nil))}, RequestContext: events.LambdaFunctionURLRequestContext{HTTP: events.LambdaFunctionURLRequestContextHTTPDescription{Method: "POST"}}}
			response, err := h.Handle(ctx, req)
			if err != nil || response.StatusCode != c.Status {
				t.Fatalf("routing status=%d err=%v expected=%d", response.StatusCode, err, c.Status)
			}
			if c.Status != 202 {
				if len(starter.inputs) != 0 {
					t.Fatal("ignored event scheduled downstream work")
				}
				return
			}
			accepted++
			if len(starter.inputs) != 1 {
				t.Fatal("eligible delivery must schedule exactly once")
			}
			execution := starter.inputs[0]
			input, err := DecodeExecutionInput(execution)
			if err != nil {
				t.Fatal(err)
			}
			if input.StoredInput == nil {
				t.Fatal("webhook must persist immutable execution input")
			}
			var event struct {
				Repository  struct{ ID int64 }
				PullRequest struct{ Head, Base struct{ SHA string } } `json:"pull_request"`
			}
			if err := json.Unmarshal(c.Payload, &event); err != nil {
				t.Fatal(err)
			}
			host := Host{Store: store, Progress: reviewprogress.DynamoStore{API: db, Table: table}, Mint: func(context.Context, string, string, bool) (string, error) { return "synthetic", nil }, ResolveIdentity: func(context.Context, string, string, int) (prepare.PullIdentity, error) {
				return prepare.PullIdentity{RepositoryID: event.Repository.ID, Head: event.PullRequest.Head.SHA, Base: event.PullRequest.Base.SHA}, nil
			}}
			result, err := Admit(ctx, execution, host)
			expected := "accepted"
			if accepted > 3 {
				expected = "review_limit_reached"
			}
			if err != nil || result.Decision != expected {
				t.Fatalf("expected initial plus two follow-ups: delivery=%s decision=%s err=%v", c.ID, result.Decision, err)
			}
			var saved bytes.Buffer
			if err := store.GetVerified(ctx, bucket, "runs/"+input.RunID+"/execution-input.json", &saved, input.StoredInput.SizeBytes, input.StoredInput.SHA256); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(saved.Bytes(), &input); err != nil {
				t.Fatal(err)
			}
			input.StoredInput = nil
			if input.Deployment == nil {
				t.Fatal("execution input lost deployment configuration")
			}
			if input.Settings == nil || input.Settings.Revision != document.Revision || input.Settings.RepositoryID != 1355324347 || !reflect.DeepEqual(input.Settings.Settings.Instances, document.Defaults.Instances) || input.Settings.Settings.Synthesis != document.Defaults.Synthesis {
				t.Fatalf("execution input did not freeze configured reviewers/models/revision: %+v", input.Settings)
			}
			if len(input.Providers) != 6 {
				t.Fatalf("configured six reviewer instances became %d", len(input.Providers))
			}
			for i, p := range input.Providers {
				if p.ReviewerID != document.Defaults.Instances[i].ID || p.Provider != document.Defaults.Instances[i].Provider {
					t.Fatalf("configured reviewer identity changed: %+v", p)
				}
			}
			if accepted == 1 {
				firstDeploymentHash = input.Deployment.SHA256
			} else if input.Deployment.SHA256 == firstDeploymentHash {
				t.Fatal("new delivery did not capture updated deployment")
			}
			frozenDeployment, err := deployment.Load(ctx, store, bucket, *input.Deployment)
			if err != nil || frozenDeployment.Functions["webhook"].MemoryMiB != deploymentMemory {
				t.Fatalf("deployment did not freeze supplied configuration: %+v %v", frozenDeployment, err)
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
			runHash := sha256.Sum256([]byte(c.ID))
			if handoff.InputSHA256 != boundHash || handoff.RepositoryID != 1355324347 || handoff.Admission.RunID != hex.EncodeToString(runHash[:])[:16] || !handoff.Admission.Automatic {
				t.Fatalf("handoff not bound to exact delivery input: %+v", handoff)
			}
			if expected == "accepted" {
				if handoff.Admission.Ordinal != int64(accepted) || handoff.Admission.Followups != accepted-1 || handoff.Admission.Checkpoint != nil || handoff.Admission.Head != event.PullRequest.Head.SHA || handoff.Admission.Base != event.PullRequest.Base.SHA {
					t.Fatalf("wrong preparation context: %+v", handoff)
				}
				body, _ := json.Marshal(handoff)
				t.Logf("regenerated_admission_handoff=%s", body)
			} else if handoff.Admission.Rejection != expected {
				t.Fatal("rejected admission must retain policy reason")
			}
			again, err := Admit(ctx, execution, host)
			if err != nil || again != result {
				t.Fatalf("retry changed decision or immutable handoff: %+v %v", again, err)
			}
			if accepted == 1 {
				deploymentMemory = 256
				document.Defaults.Instances = append([]reviewsettings.Instance(nil), document.Defaults.Instances...)
				document.Defaults.Instances[0].Model = "gpt-5.6-luna"
				if err := settingsStore.Save(ctx, document, document.Revision); err != nil {
					t.Fatal(err)
				}
				document.Revision++
			}
			response, err = h.Handle(ctx, req)
			if err != nil || response.StatusCode != 200 || len(starter.inputs) != 2 || !bytes.Equal(execution, starter.inputs[1]) {
				t.Fatal("redelivery changed immutable workflow input")
			}
			// The exported preparation boundary must reject handoff tampering before
			// attempting any GitHub checkout or provider work.
			t.Setenv("GH_TOKEN", "")
			input.Admission.SHA256 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			bad, _ := json.Marshal(input)
			if _, err := Prepare(ctx, bad, host); err == nil || !strings.Contains(err.Error(), "S3 object runs/"+input.RunID+"/admission.json failed checksum or size verification") {
				t.Fatalf("preparation must reject tampered handoff integrity: %v", err)
			}
		})
	}
	if accepted != 6 {
		t.Fatalf("eligible deliveries=%d, want6", accepted)
	}
}
