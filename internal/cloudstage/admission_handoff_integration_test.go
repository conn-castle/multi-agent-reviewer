package cloudstage

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"strings"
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

// Saved decisions must survive retries unchanged and produce an integrity-bound
// handoff. Each case represents a distinct behavior, not a historical run census.
func TestSavedAdmissionHandoff(t *testing.T) {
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
	cases := []struct {
		name, decision string
		checkpoint     bool
	}{
		{"accepted_full", "accepted", false},
		{"accepted_incremental", "accepted", true},
		{"duplicate_head", "duplicate_head", false},
		{"review_limit_reached", "review_limit_reached", false},
		{"no_changes", "no_changes", false},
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
	for i, scenario := range cases {
		t.Run(scenario.name, func(t *testing.T) {
			c := struct {
				ID           string
				Input        PrepareRequest
				RepositoryID int64
				Admission    reviewprogress.Admission
				Expected     string
			}{Input: admissionRequest(), RepositoryID: 42, Expected: scenario.decision}
			c.ID = fmt.Sprintf("case%012d", i)
			c.Input.RunID, c.Input.Automatic = c.ID, true
			c.Admission = reviewprogress.Admission{RunID: c.ID, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40), Automatic: true, Ordinal: 2, Followups: 1}
			if scenario.decision != "accepted" {
				c.Admission.Rejection = scenario.decision
				c.Admission.Ordinal = 0
			}
			if scenario.checkpoint {
				c.Admission.Checkpoint = &reviewprogress.Checkpoint{Ordinal: 1, Head: strings.Repeat("c", 40), Base: c.Admission.Base}
			}
			admission := c.Admission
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
			host := Host{Store: store, Progress: reviewprogress.DynamoStore{API: db, Table: table, LifecycleTable: table}, Mint: func(context.Context, string, string, bool) (string, error) { return "synthetic", nil }, ResolveIdentity: func(context.Context, string, string, int) (prepare.PullIdentity, error) {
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
			t.Logf("saved_admission_handoff=%s", handoffRaw)
			retry, err := Admit(ctx, inputRaw, host)
			if err != nil || retry != first {
				t.Fatalf("repeat changed immutable handoff: %+v %v", retry, err)
			}
		})
	}
}
