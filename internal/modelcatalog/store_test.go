package modelcatalog

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"strings"
	"testing"
	"time"
)

type database struct {
	rows        map[string]string
	beforeWrite func()
}

func value(v types.AttributeValue) string {
	if v == nil {
		return ""
	}
	return v.(*types.AttributeValueMemberS).Value
}
func (d *database) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	out := &dynamodb.GetItemOutput{}
	if raw, ok := d.rows[value(in.Key["pk"])]; ok {
		out.Item = map[string]types.AttributeValue{"data": &types.AttributeValueMemberS{Value: raw}}
	}
	return out, nil
}
func (d *database) TransactWriteItems(_ context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if d.beforeWrite != nil {
		f := d.beforeWrite
		d.beforeWrite = nil
		f()
	}
	for _, op := range in.TransactItems {
		valid := true
		if c := op.ConditionCheck; c != nil {
			valid = d.rows[value(c.Key["pk"])] == value(c.ExpressionAttributeValues[":connection"])
		}
		if p := op.Put; p != nil {
			raw, exists := d.rows[value(p.Item["pk"])]
			if aws.ToString(p.ConditionExpression) == "attribute_not_exists(pk)" {
				valid = !exists
			} else {
				valid = raw == value(p.ExpressionAttributeValues[":before"])
			}
		}
		if !valid {
			return nil, &types.TransactionCanceledException{CancellationReasons: []types.CancellationReason{{Code: aws.String("ConditionalCheckFailed")}}}
		}
	}
	for _, op := range in.TransactItems {
		if p := op.Put; p != nil {
			d.rows[value(p.Item["pk"])] = value(p.Item["data"])
		}
	}
	return &dynamodb.TransactWriteItemsOutput{}, nil
}
func fixture() (DynamoStore, *database, Job) {
	d := &database{rows: map[string]string{"connection:claude": "connected account one"}}
	j := Job{Provider: "claude", ID: strings.Repeat("a", 32), Image: "sha256:" + strings.Repeat("b", 64), Connection: ConnectionHash(d.rows["connection:claude"]), Started: 1000, Expires: 1600}
	return DynamoStore{API: d, Table: "auth"}, d, j
}
func TestCatalogRefreshRetainsSuccessAndRejectsStaleWriters(t *testing.T) {
	s, d, j := fixture()
	ctx := context.Background()
	original := Choices{Models: []string{"opus[1m]", "claude-haiku-5-5"}, Efforts: []string{"high"}, CLI: "2.1"}
	if _, _, err := s.Begin(ctx, j, d.rows["connection:claude"]); err != nil {
		t.Fatal(err)
	}
	if err := s.Complete(ctx, j, &original, "", time.Unix(1100, 0)); err != nil {
		t.Fatal(err)
	}
	retry := j
	retry.ID = strings.Repeat("c", 32)
	retry.Started = 1200
	retry.Expires = 1800
	if _, _, err := s.Begin(ctx, retry, d.rows["connection:claude"]); err != nil {
		t.Fatal(err)
	}
	if err := s.Complete(ctx, retry, nil, "discovery_failed", time.Unix(1300, 0)); err != nil {
		t.Fatal(err)
	}
	cached, err := s.Load(ctx, "claude")
	if err != nil || cached.Updated != 1100 || cached.Choices.Models[0] != "opus[1m]" || cached.Pending != nil || cached.Error != "discovery_failed" {
		t.Fatalf("last success lost: %+v %v", cached, err)
	}
	if err := s.Complete(ctx, j, &original, "", time.Unix(1400, 0)); !errors.Is(err, ErrConflict) {
		t.Fatalf("old job published: %v", err)
	}
}
func TestConcurrentReconnectCannotPublishDiscovery(t *testing.T) {
	s, d, j := fixture()
	ctx := context.Background()
	if _, _, err := s.Begin(ctx, j, d.rows["connection:claude"]); err != nil {
		t.Fatal(err)
	}
	d.beforeWrite = func() { d.rows["connection:claude"] = "connected account two" }
	choices := Choices{Models: []string{"haiku"}, Efforts: []string{"medium"}}
	if err := s.Complete(ctx, j, &choices, "", time.Unix(1100, 0)); !errors.Is(err, ErrConflict) {
		t.Fatalf("reconnect raced through publication: %v", err)
	}
	cached, _ := s.Load(ctx, "claude")
	if cached.Updated != 0 || cached.Pending != nil || cached.Error != "connection_changed" {
		t.Fatal("reconnect published choices or left the old claim active", cached)
	}
}

func TestSupersededConnectionRetiresOnlyItsOwnClaim(t *testing.T) {
	for _, replacementClaim := range []bool{false, true} {
		t.Run(map[bool]string{false: "old claim", true: "new claim"}[replacementClaim], func(t *testing.T) {
			s, d, job := fixture()
			ctx := context.Background()
			if _, _, err := s.Begin(ctx, job, d.rows["connection:claude"]); err != nil {
				t.Fatal(err)
			}
			d.rows["connection:claude"] = "reconnected account"
			if replacementClaim {
				newJob := job
				newJob.ID = strings.Repeat("e", 32)
				newJob.Connection = ConnectionHash(d.rows["connection:claude"])
				if _, _, err := s.Begin(ctx, newJob, d.rows["connection:claude"]); err != nil {
					t.Fatal(err)
				}
			}
			choices := Choices{Models: []string{"old-account-model"}, Efforts: []string{"high"}}
			if err := s.Complete(ctx, job, &choices, "", time.Unix(1100, 0)); !errors.Is(err, ErrConflict) {
				t.Fatal(err)
			}
			cached, err := s.Load(ctx, "claude")
			if err != nil || cached.Updated != 0 {
				t.Fatal(cached, err)
			}
			if replacementClaim {
				if cached.Pending == nil || cached.Pending.ID == job.ID {
					t.Fatal("replacement claim removed", cached)
				}
			} else if cached.Pending != nil || cached.Error != "connection_changed" {
				t.Fatal("superseded claim still active", cached)
			}
		})
	}
}

type unavailableDatabase struct {
	database
	readErr, writeErr error
}

func (d *unavailableDatabase) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if d.readErr != nil {
		return nil, d.readErr
	}
	return d.database.GetItem(ctx, in, opts...)
}
func (d *unavailableDatabase) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if d.writeErr != nil {
		return nil, d.writeErr
	}
	return d.database.TransactWriteItems(ctx, in, opts...)
}
func TestCatalogStorageFailuresNeverReportAClaimOrPublication(t *testing.T) {
	_, db, job := fixture()
	failure := errors.New("storage unavailable")
	api := &unavailableDatabase{database: *db, readErr: failure}
	store := DynamoStore{API: api, Table: "auth"}
	ctx := context.Background()
	if _, _, err := store.Begin(ctx, job, db.rows["connection:claude"]); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	api.readErr, api.writeErr = nil, failure
	if _, _, err := store.Begin(ctx, job, db.rows["connection:claude"]); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	api.writeErr = nil
	if _, _, err := store.Begin(ctx, job, db.rows["connection:claude"]); err != nil {
		t.Fatal(err)
	}
	api.writeErr = failure
	choices := Choices{Models: []string{"haiku"}, Efforts: []string{"high"}}
	if err := store.Complete(ctx, job, &choices, "", time.Unix(1100, 0)); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	cached, err := store.Load(ctx, "claude")
	if err != nil || cached.Pending == nil || cached.Updated != 0 {
		t.Fatal(cached, err)
	}
	api.rows["model-catalog:claude"] = "corrupt JSON"
	if _, err := store.Load(ctx, "claude"); err == nil {
		t.Fatal("corrupt record accepted")
	}
}
func TestRefreshDeduplicatesAndExpiresWithoutAcceptingLateSuccess(t *testing.T) {
	s, d, j := fixture()
	ctx := context.Background()
	if _, new, err := s.Begin(ctx, j, d.rows["connection:claude"]); err != nil || !new {
		t.Fatal(new, err)
	}
	duplicate := j
	duplicate.ID = strings.Repeat("d", 32)
	duplicate.Started++
	duplicate.Expires++
	joined, new, err := s.Begin(ctx, duplicate, d.rows["connection:claude"])
	if err != nil || new || joined.Pending.ID != j.ID {
		t.Fatal(joined, new, err)
	}
	choices := Choices{Models: []string{"haiku"}, Efforts: []string{"medium"}}
	if err := s.Complete(ctx, j, &choices, "", time.Unix(j.Expires, 0)); err != nil {
		t.Fatal(err)
	}
	cached, _ := s.Load(ctx, "claude")
	if cached.Updated != 0 || cached.Pending != nil || cached.Error != "refresh_expired" || cached.AttemptConnection != j.Connection {
		t.Fatalf("late success accepted: %+v", cached)
	}
}
func TestDeferredClaimIsJoinedUntilItExpires(t *testing.T) {
	for _, expired := range []bool{false, true} {
		s, d, j := fixture()
		ctx, connection := context.Background(), d.rows["connection:claude"]
		if _, _, err := s.Begin(ctx, j, connection); err != nil {
			t.Fatal(err)
		}
		if err := s.Defer(ctx, j, connection); err != nil {
			t.Fatal(err)
		}
		next, window := j, j.Expires-j.Started
		next.ID = strings.Repeat("d", 32)
		if expired {
			next.Started, next.Expires = j.Expires, j.Expires+window
		}
		c, claimed, err := s.Begin(ctx, next, connection)
		if err != nil || claimed != expired || (c.Pending.ID == next.ID) != expired {
			t.Fatalf("expired=%v: claimed=%v %+v %v", expired, claimed, c.Pending, err)
		}
		// The workflow that holds the claim, first or replacement, saves its result.
		if err := s.Complete(ctx, *c.Pending, &Choices{Models: []string{"haiku"}, Efforts: []string{"high"}}, "", time.Unix(c.Pending.Started+1, 0)); err != nil {
			t.Fatal(err)
		}
		if c, err = s.Load(ctx, "claude"); err != nil || c.Error != "" || c.Updated == 0 {
			t.Fatalf("expired=%v: %+v %v", expired, c, err)
		}
	}
}
func TestMalformedCatalogAndIdentifiersFailExplicitly(t *testing.T) {
	for _, id := range []string{"gpt-6.1-sol", "claude-haiku-5-5", "opus[1m]", "Gemini Space"} {
		err := (Choices{Models: []string{id}, Efforts: []string{"xhigh"}}).Validate()
		if (err == nil) != (id != "Gemini Space") {
			t.Fatalf("identifier %q: %v", id, err)
		}
	}
	s, d, j := fixture()
	j.Provider = "grok"
	raw, _ := json.Marshal(Catalog{Pending: &j})
	d.rows["model-catalog:claude"] = string(raw)
	if _, err := s.Load(context.Background(), "claude"); err == nil {
		t.Fatal("foreign job accepted")
	}
}

type contendedDatabase struct {
	database
	conflicts int
}

func (d *contendedDatabase) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if d.conflicts > 0 {
		d.conflicts--
		return nil, &types.TransactionCanceledException{CancellationReasons: []types.CancellationReason{{Code: aws.String("TransactionConflict")}}}
	}
	return d.database.TransactWriteItems(ctx, in, opts...)
}
func TestTransientTransactionContentionDoesNotStrandRefresh(t *testing.T) {
	_, db, job := fixture()
	api := &contendedDatabase{database: *db, conflicts: 1}
	store := DynamoStore{API: api, Table: "auth"}
	if _, _, err := store.Begin(context.Background(), job, db.rows["connection:claude"]); err != nil {
		t.Fatal(err)
	}
	cached, err := store.Load(context.Background(), "claude")
	if err != nil || cached.Pending == nil || cached.Pending.ID != job.ID {
		t.Fatal(cached, err)
	}
}
