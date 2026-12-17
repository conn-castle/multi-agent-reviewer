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
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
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
	// Admission begins at epoch zero in the fixture.
	control := maintenance.Key(maintenance.Control)
	control["admission_open"] = &types.AttributeValueMemberBOOL{Value: true}
	control["admission_epoch"] = maintenance.N(0)
	if _, err := api.PutItem(ctx, &dynamodb.PutItemInput{TableName: &table, Item: control}); err != nil {
		t.Fatal(err)
	}
	s := DynamoStore{API: api, Table: table, LifecycleTable: table}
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
		if err != nil || a.Followups != n-2 || a.Checkpoint != nil {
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
	// Late older runs cannot regress the common checkpoint.
	older, err := s.Admit(ctx, request(4, 60, true))
	if err != nil {
		t.Fatal(err)
	}
	newer, err := s.Admit(ctx, request(4, 61, true))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Complete(ctx, 1, 4, newer); err != nil {
		t.Fatal(err)
	}
	if err = s.Complete(ctx, 1, 4, older); err != nil {
		t.Fatal(err)
	}
	next, err := s.Admit(ctx, request(4, 62, false))
	if err != nil {
		t.Fatal(err)
	}
	if next.Checkpoint == nil || next.Checkpoint.Head != newer.Head || newer.Checkpoint != nil {
		t.Fatalf("coverage %+v; admitted ranges changed %+v", next.Checkpoint, newer.Checkpoint)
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
	// An empty automatic follow-up is recorded for replay but consumes neither
	// a review ordinal nor the follow-up allowance, even when the cap is zero.
	initial := request(6, 80, true)
	initial.Limit = 0
	covered, err := s.Admit(ctx, initial)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Complete(ctx, 1, 6, covered); err != nil {
		t.Fatal(err)
	}
	noChange := request(6, 81, true)
	noChange.Limit = 0
	noChange.NoChanges = func(_ context.Context, previous, head string) (bool, error) {
		if previous != initial.Head || head != noChange.Head {
			t.Fatalf("compared %s to %s", previous, head)
		}
		return true, nil
	}
	skipped, err := s.Admit(ctx, noChange)
	if !errors.Is(err, ErrNoChanges) || skipped.Ordinal != covered.Ordinal || skipped.Followups != 0 || skipped.Checkpoint == nil || skipped.Checkpoint.Head != covered.Head {
		t.Fatalf("no-change admission=%+v err=%v", skipped, err)
	}
	noChange.NoChanges = func(context.Context, string, string) (bool, error) {
		t.Fatal("saved no-change decision was recomputed")
		return false, nil
	}
	replay, err := s.Admit(ctx, noChange)
	if !errors.Is(err, ErrNoChanges) || replay.Rejection != skipped.Rejection {
		t.Fatalf("no-change replay=%+v err=%v", replay, err)
	}
	changed := request(6, 82, true)
	changed.Limit = 1
	changed.NoChanges = func(context.Context, string, string) (bool, error) { return false, nil }
	accepted, err := s.Admit(ctx, changed)
	if err != nil || accepted.Ordinal != covered.Ordinal+1 || accepted.Followups != 1 {
		t.Fatalf("first changed follow-up=%+v err=%v", accepted, err)
	}
	manualEmpty := request(6, 83, false)
	manualEmpty.NoChanges = func(context.Context, string, string) (bool, error) {
		t.Fatal("manual review was compared")
		return true, nil
	}
	if _, err := s.Admit(ctx, manualEmpty); err != nil {
		t.Fatal(err)
	}

	// Releasing a paused follow-up preserves the initial review, and locking a
	// started run prevents a late competing release. Replaying each transition
	// leaves the allowance unchanged.
	for range 2 {
		if err := s.ReleaseAllowance(ctx, 1, 6, accepted.RunID); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.LockAllowance(ctx, 1, 6, accepted.RunID); !errors.Is(err, ErrAllowanceReleased) {
		t.Fatalf("lock after release=%v, want ErrAllowanceReleased", err)
	}
	replacement := request(6, 84, true)
	replacement.Limit = 1
	nextReview, err := s.Admit(ctx, replacement)
	if err != nil || nextReview.Followups != 1 {
		t.Fatalf("replacement follow-up=%+v err=%v", nextReview, err)
	}
	for range 2 {
		if err := s.LockAllowance(ctx, 1, 6, nextReview.RunID); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ReleaseAllowance(ctx, 1, 6, nextReview.RunID); !errors.Is(err, ErrAllowanceLocked) {
		t.Fatalf("late release after lock=%v, want ErrAllowanceLocked", err)
	}
	for range 2 {
		if err := s.ReclaimAllowance(ctx, 1, 6, accepted.RunID); err != nil {
			t.Fatal(err)
		}
	}
	if check, err := s.Admit(ctx, request(6, 85, false)); err != nil || check.Followups != 2 {
		t.Fatalf("after resume=%+v err=%v", check, err)
	}
}

func TestDynamoAdmissionRequiresLifecycleTable(t *testing.T) {
	store := DynamoStore{Table: "review-history"}
	request := Request{RepositoryID: 42, PullNumber: 7, RunID: "abcdefghijklmnop"}
	if _, err := store.Admit(t.Context(), request); err == nil || err.Error() != "review admission requires the lifecycle table" {
		t.Fatalf("unfenced admission error: %v", err)
	}
}
