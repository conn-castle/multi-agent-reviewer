package reviewprogress

import (
	"context"
	"fmt"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDynamoRecoveryClaims(t *testing.T) {
	if os.Getenv("MAR_SERVICE_QUALIFICATION") != "1" {
		t.Skip("requires local service qualification")
	}
	endpoint := os.Getenv("MAR_QUALIFICATION_DYNAMODB_ENDPOINT")
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" {
		t.Fatal("local DynamoDB endpoint required")
	}
	api := dynamodb.New(dynamodb.Options{Region: "us-east-1", BaseEndpoint: aws.String(endpoint), Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
	table := fmt.Sprintf("mar-progress-%d", time.Now().UnixNano())
	ctx := context.Background()
	_, err = api.CreateTable(ctx, &dynamodb.CreateTableInput{TableName: aws.String(table), BillingMode: types.BillingModePayPerRequest, KeySchema: []types.KeySchemaElement{{AttributeName: aws.String("pk"), KeyType: types.KeyTypeHash}, {AttributeName: aws.String("sk"), KeyType: types.KeyTypeRange}}, AttributeDefinitions: []types.AttributeDefinition{{AttributeName: aws.String("pk"), AttributeType: types.ScalarAttributeTypeS}, {AttributeName: aws.String("sk"), AttributeType: types.ScalarAttributeTypeS}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = dynamodb.NewTableExistsWaiter(api).Wait(ctx, &dynamodb.DescribeTableInput{TableName: aws.String(table)}, time.Minute); err != nil {
		t.Fatal(err)
	}
	s := DynamoStore{API: api, Table: table}

	root := Recovery{RunID: "resumetest000001", OriginalExecution: "original", Execution: "original", Input: manifests.ObjectIdentity{Path: "execution-input.json", SizeBytes: 1, SHA256: strings.Repeat("a", 64)}}
	if err := s.RegisterRecovery(ctx, root); err != nil {
		t.Fatal(err)
	}
	next := root
	next.Generation = 1
	next.Execution = "resume-1"
	next.Input.Path = "recovery/1/execution-input.json"
	var won atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ok, err := s.ClaimRecovery(ctx, next, fmt.Sprintf("%064x", i+1))
			if err != nil {
				t.Error(err)
			}
			if ok {
				won.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if won.Load() != 1 {
		t.Fatalf("claims=%d", won.Load())
	}
	if err := s.RecordRecoveryCheck(ctx, root.RunID, 1, 81); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordRecoveryCheck(ctx, root.RunID, 1, 81); err != nil {
		t.Fatal("idempotent Check readback:", err)
	}
	if err := s.RecordRecoveryCheck(ctx, root.RunID, 1, 82); err == nil {
		t.Fatal("replaced the canonical Check ID")
	}
	recorded, err := s.Recovery(ctx, root.RunID)
	if err != nil || recorded.LatestCheckID != 81 {
		t.Fatalf("recorded=%+v err=%v", recorded, err)
	}
	receipt := strings.Repeat("f", 64)
	if err := s.RememberRecoveryDelivery(ctx, next, receipt); err != nil {
		t.Fatal(err)
	}
	later := next
	later.Generation = 2
	later.Execution = "resume-2"
	if ok, err := s.ClaimRecovery(ctx, later, receipt); err != nil || ok {
		t.Fatalf("old joined delivery spent again: %v %v", ok, err)
	}
	if ok, err := s.ClaimRecovery(ctx, later, strings.Repeat("e", 64)); err != nil || !ok {
		t.Fatalf("fresh click refused: %v %v", ok, err)
	}
	if err := s.RecordRecoveryCheck(ctx, root.RunID, 1, 81); err == nil {
		t.Fatal("late Check assignment overwrote a newer generation")
	}
	got, err := s.Recovery(ctx, root.RunID)
	if err != nil || got.Generation != 2 || got.OriginalExecution != "original" {
		t.Fatalf("lineage=%+v err=%v", got, err)
	}
}
