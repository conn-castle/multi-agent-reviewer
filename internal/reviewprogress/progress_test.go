package reviewprogress

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// This exercises real conditional transactions, not a mock of their semantics.
func TestDynamoAdmissionAndCoverage(t *testing.T) {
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
	request := func(pr, n int, auto bool) Request {
		return Request{RepositoryID: 1, PullNumber: pr, RunID: fmt.Sprintf("run%013d", n), Head: fmt.Sprintf("%040x", n), Base: fmt.Sprintf("%040x", 1000), Automatic: auto, Limit: 2}
	}
	first, err := s.Admit(ctx, request(1, 1, true))
	if err != nil || first.Followups != 0 || first.Ordinal != 1 {
		t.Fatalf("initial %+v %v", first, err)
	}
	// Preparation retry is frozen, even when GitHub's current head and limit change.
	retry := request(1, 9, true)
	retry.RunID = first.RunID
	retry.Limit = 0
	got, err := s.Admit(ctx, retry)
	if err != nil || got.Head != first.Head || got.Ordinal != first.Ordinal {
		t.Fatalf("retry %+v %v", got, err)
	}
	duplicate := request(1, 2, true)
	duplicate.Head = first.Head
	if _, err = s.Admit(ctx, duplicate); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("duplicate %v", err)
	}
	for n := 3; n <= 4; n++ {
		a, err := s.Admit(ctx, request(1, n, true))
		if err != nil || a.Followups != n-2 || len(a.Coverage) != 0 {
			t.Fatalf("failed attempts must count without coverage: %+v %v", a, err)
		}
	}
	limited := request(1, 5, true)
	if _, err = s.Admit(ctx, limited); !errors.Is(err, ErrLimit) {
		t.Fatalf("limit %v", err)
	}
	limited.Limit = 9
	limited.Head = fmt.Sprintf("%040x", 99)
	rejected, err := s.Admit(ctx, limited)
	if !errors.Is(err, ErrLimit) || rejected.Head != request(1, 5, true).Head {
		t.Fatalf("limit retry must stay frozen: %+v %v", rejected, err)
	}
	manual := request(1, 6, false)
	manual.Head = first.Head
	a, err := s.Admit(ctx, manual)
	if err != nil || a.Followups != 2 {
		t.Fatalf("manual %+v %v", a, err)
	}
	if _, err = s.Admit(ctx, request(1, 7, true)); !errors.Is(err, ErrLimit) {
		t.Fatalf("manual reset allowance: %v", err)
	}
	raised := request(1, 8, true)
	raised.Limit = 3
	if _, err = s.Admit(ctx, raised); err != nil {
		t.Fatalf("raised allowance %v", err)
	}
	// Concurrent triggers sharing one head must admit exactly one run.
	var wg sync.WaitGroup
	results := make(chan error, 12)
	for n := 20; n < 32; n++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			r := request(2, n, true)
			r.Head = first.Head
			_, err := s.Admit(ctx, r)
			results <- err
		}(n)
	}
	wg.Wait()
	close(results)
	admitted := 0
	for err := range results {
		if err == nil {
			admitted++
		} else if !errors.Is(err, ErrDuplicate) {
			t.Fatal(err)
		}
	}
	if admitted != 1 {
		t.Fatalf("same head admitted %d times", admitted)
	}
	// Distinct concurrent heads share the PR cap atomically.
	results = make(chan error, 12)
	for n := 40; n < 52; n++ {
		wg.Add(1)
		go func(n int) { defer wg.Done(); _, err := s.Admit(ctx, request(3, n, true)); results <- err }(n)
	}
	wg.Wait()
	close(results)
	admitted = 0
	for err := range results {
		if err == nil {
			admitted++
		} else if !errors.Is(err, ErrLimit) {
			t.Fatal(err)
		}
	}
	if admitted != 3 {
		t.Fatalf("allowance admitted %d runs", admitted)
	}
	// Failed siblings keep their older checkpoint; late older runs cannot regress newer coverage.
	older, err := s.Admit(ctx, request(4, 60, true))
	if err != nil {
		t.Fatal(err)
	}
	newer, err := s.Admit(ctx, request(4, 61, true))
	if err != nil {
		t.Fatal(err)
	}
	coverage := func(a Admission, p string) Coverage {
		return Coverage{Ordinal: a.Ordinal, Head: a.Head, Base: a.Base, Fingerprint: Fingerprint(nil, p)}
	}
	if err = s.Complete(ctx, 1, 4, newer, map[string]Coverage{"codex": coverage(newer, "codex")}); err != nil {
		t.Fatal(err)
	}
	if err = s.Complete(ctx, 1, 4, older, map[string]Coverage{"codex": coverage(older, "codex"), "claude": coverage(older, "claude")}); err != nil {
		t.Fatal(err)
	}
	next, err := s.Admit(ctx, request(4, 62, false))
	if err != nil {
		t.Fatal(err)
	}
	if next.Coverage["codex"].Head != newer.Head || next.Coverage["claude"].Head != older.Head || len(newer.Coverage) != 0 {
		t.Fatalf("coverage %+v; admitted ranges changed %+v", next.Coverage, newer.Coverage)
	}
	zero := request(5, 70, true)
	zero.Limit = 0
	if _, err = s.Admit(ctx, zero); err != nil {
		t.Fatal(err)
	}
	zero.RunID = "anotherzerorun00"
	zero.Head = first.Head
	if _, err = s.Admit(ctx, zero); !errors.Is(err, ErrLimit) {
		t.Fatalf("zero allows followup: %v", err)
	}
}

func TestFingerprintIgnoresUnrelatedSettings(t *testing.T) {
	s := reviewsettings.Snapshot{RepositoryID: 1, Revision: 1, Settings: reviewsettings.Defaults()}
	want := Fingerprint(&s, "codex")
	n := 7
	s.Revision++
	s.Settings.AutomaticFollowups = &n
	s.Settings.Synthesis.Reasoning = "high"
	claude := s.Settings.Reviewers["claude"]
	claude.Reasoning = "high"
	s.Settings.Reviewers["claude"] = claude
	if Fingerprint(&s, "codex") != want {
		t.Fatal("unrelated settings invalidate coverage")
	}
	codex := s.Settings.Reviewers["codex"]
	codex.Reasoning = "high"
	s.Settings.Reviewers["codex"] = codex
	if Fingerprint(&s, "codex") == want {
		t.Fatal("reviewer effort did not invalidate coverage")
	}
}
