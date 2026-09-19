package cloudstage

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
)

// Replay recorded saved decisions through real DynamoDB/S3 adapters. Historical
// pre-decision state is unavailable: this does not recreate initial admission.
func TestHistoricalAdmissionHandoff(t *testing.T) {
	if os.Getenv("MAR_SERVICE_QUALIFICATION") != "1" {
		t.Skip("requires local service qualification")
	}
	endpoints := map[string]string{}
	for _, name := range []string{"DYNAMODB", "S3"} {
		e := os.Getenv("MAR_QUALIFICATION_" + name + "_ENDPOINT")
		u, err := url.Parse(e)
		if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" {
			t.Fatal("loopback service endpoint required")
		}
		endpoints[name] = e
	}
	raw, err := os.ReadFile("testdata/historical-admissions.v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var dataset struct {
		Cases []struct {
			ID           string              `json:"id"`
			Input        PrepareRequest      `json:"input"`
			RepositoryID int64               `json:"repository_id"`
			Admission    historicalAdmission `json:"admission"`
			Expected     string              `json:"expected_decision"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &dataset); err != nil {
		t.Fatal(err)
	}
	if len(dataset.Cases) < 18 {
		t.Fatal("reassess historical admission coverage")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	creds := credentials.NewStaticCredentialsProvider("test", "test", "")
	db := dynamodb.New(dynamodb.Options{Region: "us-east-1", BaseEndpoint: aws.String(endpoints["DYNAMODB"]), Credentials: creds})
	s3api := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(endpoints["S3"]), UsePathStyle: true, Credentials: creds})
	id, err := artifacts.NewID()
	if err != nil {
		t.Fatal(err)
	}
	table, bucket := "mar-history-"+id, "mar-history-"+id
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
	for _, c := range dataset.Cases {
		t.Run(c.ID, func(t *testing.T) {
			// Convert the recorded reviewer coverage to the explicitly chosen common
			// checkpoint contract. This is a replay adaptation, not a data migration.
			admission := c.Admission.common(t)
			admissionRaw, err := json.Marshal(admission)
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.PutItem(ctx, &dynamodb.PutItemInput{TableName: &table, Item: map[string]types.AttributeValue{
				"pk":   &types.AttributeValueMemberS{Value: reviewprogress.Key},
				"sk":   &types.AttributeValueMemberS{Value: fmt.Sprintf("%d/%d/run/%s", c.RepositoryID, c.Input.PullNumber, c.ID)},
				"data": &types.AttributeValueMemberS{Value: string(admissionRaw)},
			}})
			if err != nil {
				t.Fatal(err)
			}
			c.Input.Bucket = bucket
			inputRaw, err := json.Marshal(c.Input)
			if err != nil {
				t.Fatal(err)
			}
			store := &artifacts.S3{Client: s3api}
			host := Host{Store: store, Progress: reviewprogress.DynamoStore{API: db, Table: table}, Mint: func(context.Context, string, string, bool) (string, error) { return "synthetic", nil }, ResolveIdentity: func(context.Context, string, string, int) (prepare.PullIdentity, error) {
				return prepare.PullIdentity{RepositoryID: c.RepositoryID, Head: c.Admission.Head, Base: c.Admission.Base}, nil
			}}
			first, err := Admit(ctx, inputRaw, host)
			if err != nil || first.Decision != c.Expected {
				t.Fatalf("admission=%+v err=%v", first, err)
			}
			c.Input.Admission = &first.Handoff
			got, err := loadAdmission(ctx, store, c.Input)
			if c.Expected != "accepted" {
				if err == nil {
					t.Fatal("rejected decision was accepted by preparation")
				}
				retry, err := Admit(ctx, inputRaw, host)
				if err != nil || retry != first {
					t.Fatalf("rejected retry changed decision: %+v %v", retry, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Admission, admission) || got.RepositoryID != c.RepositoryID {
				t.Fatalf("adapted saved decision changed: %+v", got)
			}
			handoffRaw, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("replayed_admission_handoff=%s", handoffRaw)
			retry, err := Admit(ctx, inputRaw, host)
			if err != nil || retry != first {
				t.Fatalf("repeat changed immutable handoff: %+v %v", retry, err)
			}
		})
	}
}

type historicalAdmission struct {
	reviewprogress.Admission
	Coverage map[string]reviewprogress.Checkpoint `json:"coverage"`
}

func (h historicalAdmission) common(t *testing.T) reviewprogress.Admission {
	t.Helper()
	a := h.Admission
	for _, c := range h.Coverage {
		if a.Checkpoint == nil || c.Ordinal > a.Checkpoint.Ordinal {
			checkpoint := c
			a.Checkpoint = &checkpoint
		} else if c.Ordinal == a.Checkpoint.Ordinal && (c.Head != a.Checkpoint.Head || c.Base != a.Checkpoint.Base) {
			t.Fatal("historical reviewers disagree on the same ordinal")
		}
	}
	return a
}
