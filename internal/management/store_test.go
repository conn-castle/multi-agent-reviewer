package management

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

type fakeDynamo struct {
	t          *testing.T
	item       map[string]dbtypes.AttributeValue
	queryCalls int
	conflict   bool
}

func (d *fakeDynamo) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if !aws.ToBool(in.ConsistentRead) {
		d.t.Error("revocation read is eventual")
	}
	return &dynamodb.GetItemOutput{Item: d.item}, nil
}
func (d *fakeDynamo) PutItem(_ context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	if aws.ToString(in.ConditionExpression) != "attribute_not_exists(pk)" {
		d.t.Error("create can overwrite")
	}
	if d.conflict {
		return nil, &dbtypes.ConditionalCheckFailedException{}
	}
	d.item = in.Item
	return &dynamodb.PutItemOutput{}, nil
}
func (d *fakeDynamo) DeleteItem(_ context.Context, in *dynamodb.DeleteItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	if in.ReturnValues != dbtypes.ReturnValueAllOld {
		d.t.Error("consume does not atomically return old value")
	}
	old := d.item
	d.item = nil
	return &dynamodb.DeleteItemOutput{Attributes: old}, nil
}
func (d *fakeDynamo) Query(_ context.Context, in *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	if !aws.ToBool(in.ConsistentRead) || aws.ToString(in.KeyConditionExpression) != "pk = :pk" {
		d.t.Error("invalid grant query")
	}
	d.queryCalls++
	out := &dynamodb.QueryOutput{Items: []map[string]dbtypes.AttributeValue{d.item}}
	if d.queryCalls == 1 {
		out.LastEvaluatedKey = key("grants:test", "1")
	} else if len(in.ExclusiveStartKey) == 0 {
		d.t.Error("pagination omitted")
	}
	return out, nil
}

func TestDynamoConditionalWritesConsumeAndPagination(t *testing.T) {
	d := &fakeDynamo{t: t}
	s := DynamoStore{API: d, Table: "auth"}
	ctx := context.Background()
	r := Record{Verifier: "pkce", Expires: 123}
	if err := s.Create(ctx, "flow:hash", "value", r); err != nil {
		t.Fatal(err)
	}
	if ttl, ok := d.item["expires"].(*dbtypes.AttributeValueMemberN); !ok || ttl.Value != "123" {
		t.Fatal("TTL not numerical epoch seconds")
	}
	if got, err := s.Get(ctx, "flow:hash", "value"); err != nil || got.Verifier != "pkce" {
		t.Fatal("get failed")
	}
	if records, err := s.List(ctx, "grants:test"); err != nil || len(records) != 2 {
		t.Fatal("query pagination failed")
	}
	if got, err := s.Take(ctx, "flow:hash", "value"); err != nil || got.Verifier != "pkce" {
		t.Fatal("consume failed")
	}
	if _, err := s.Take(ctx, "flow:hash", "value"); !errors.Is(err, ErrMissing) {
		t.Fatal("consumed record replayed")
	}
	d.conflict = true
	if err := s.Create(ctx, "x", "y", r); !errors.Is(err, ErrExists) {
		t.Fatal("conflict lost")
	}
	d.item = map[string]dbtypes.AttributeValue{"data": &dbtypes.AttributeValueMemberS{Value: "not-json"}}
	if _, err := s.Get(ctx, "x", "y"); err == nil {
		t.Fatal("corrupt record accepted")
	}
}

type fakeParameters struct {
	value  string
	put    *ssm.PutParameterInput
	absent bool
}

func (p *fakeParameters) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	if aws.ToString(in.Name) == OutputsParameter {
		return &ssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{Value: aws.String(`{"url":"https://workspace.example/"}`)}}, nil
	}
	if p.absent {
		return nil, &ssmtypes.ParameterNotFound{}
	}
	return &ssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{Value: aws.String(p.value)}}, nil
}
func (p *fakeParameters) PutParameter(_ context.Context, in *ssm.PutParameterInput, _ ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	p.put = in
	if p.value != "" && !aws.ToBool(in.Overwrite) {
		return nil, &ssmtypes.ParameterAlreadyExists{}
	}
	p.value = aws.ToString(in.Value)
	return &ssm.PutParameterOutput{}, nil
}

func TestConfigureOwnerSecureStorageAndExplicitRecovery(t *testing.T) {
	f := newFixture(t)
	p := &fakeParameters{}
	ctx := context.Background()
	setup, err := Configure(ctx, p, f.h.GitHub, "owner", "client", "secret", false)
	if err != nil || setup.Origin != "https://workspace.example" || setup.Owner.ID != 10 || setup.Owner.Login != "owner" {
		t.Fatalf("configure: %+v %v", setup, err)
	}
	if aws.ToString(p.put.Name) != ConfigParameter || p.put.Type != ssmtypes.ParameterTypeSecureString || aws.ToBool(p.put.Overwrite) {
		t.Fatal("unsafe config write")
	}
	c, err := LoadConfig(ctx, p)
	if err != nil || c.Owner.ID != 10 {
		t.Fatal("owner not bound to stable ID")
	}
	if _, err = Configure(ctx, p, f.h.GitHub, "alice", "client", "secret", false); err == nil {
		t.Fatal("owner silently replaced")
	}
	if _, err = Configure(ctx, p, f.h.GitHub, "alice", "client", "secret", true); err != nil {
		t.Fatal(err)
	}
	next, err := LoadConfig(ctx, p)
	if err != nil || next.Generation == c.Generation || next.Owner.ID != 20 {
		t.Fatal("recovery did not reset generation/owner")
	}
	for _, origin := range []string{"http://localhost", "https://host/path", "https://host?x=1", "https://user:pass@host"} {
		next.Origin = origin
		if next.Valid() {
			t.Fatalf("accepted unsafe origin %s", origin)
		}
	}
	var stored map[string]any
	if json.Unmarshal([]byte(p.value), &stored) != nil {
		t.Fatal("invalid stored config")
	}
	if _, exists := stored["origin"]; exists {
		t.Fatal("deployment origin duplicated in secret")
	}
	p.absent = true
	if _, err := LoadConfig(ctx, p); !errors.Is(err, ErrMissing) {
		t.Fatal("missing config not distinguished")
	}
}
