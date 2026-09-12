package reviewsettings

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func TestRepositoryInheritanceAndImmutableSnapshot(t *testing.T) {
	d := Empty()
	d.Repositories["42"] = Override{Name: "acme/widget", Reviewers: map[string]Reviewer{"claude": {false, Selection{"custom-model", "high"}}}, Synthesis: &Selection{"synthesis-model", "medium"}}
	s, err := d.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Settings.Enabled()) != 3 || s.Settings.Reviewers["claude"].Enabled || s.Settings.Synthesis.Model != "synthesis-model" {
		t.Fatal(s)
	}
	d.Defaults.Reviewers["codex"] = Reviewer{true, Selection{"new-default", "high"}}
	next, err := d.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	if next.Settings.Reviewers["codex"].Model != "new-default" || s.Settings.Reviewers["codex"].Model == "new-default" || next.Settings.Reviewers["claude"].Model != "custom-model" {
		t.Fatal("inheritance or snapshot changed")
	}
	delete(d.Repositories, "42")
	reset, _ := d.Resolve(42)
	if !reset.Settings.Reviewers["claude"].Enabled || reset.Settings.Synthesis != d.Defaults.Synthesis {
		t.Fatal("reset did not inherit")
	}
	other, _ := d.Resolve(43)
	if other.Settings.Reviewers["claude"].Model == "custom-model" {
		t.Fatal("override leaked")
	}
}

func TestClaudeReviewEffortValidationPreservesStoredHistory(t *testing.T) {
	for _, level := range []string{"low", "medium", "high", "xhigh", "max"} {
		if err := (Selection{Model: "opus", Reasoning: level}).ValidateForProvider("claude"); err != nil {
			t.Fatalf("supported effort %s: %v", level, err)
		}
	}
	selection := Selection{Model: "opus", Reasoning: "minimal"}
	var field *SelectionError
	if err := selection.ValidateForProvider("claude"); !errors.As(err, &field) || field.Field != "reasoning" {
		t.Fatalf("unsupported native review effort must fail with actionable field: %v", err)
	}
	if err := selection.Validate(); err != nil {
		t.Fatalf("historical selection should remain readable: %v", err)
	}
}

func TestInvalidConfigurationFailsClosed(t *testing.T) {
	for _, edit := range []func(*Document){
		func(d *Document) { delete(d.Defaults.Reviewers, "grok") },
		func(d *Document) { d.Defaults.Synthesis.Model = "--unsafe" },
		func(d *Document) { d.Defaults.Synthesis.Reasoning = "" },
		func(d *Document) { d.Repositories["0"] = Override{Name: "acme/widget"} },
		func(d *Document) {
			d.Repositories["42"] = Override{Name: "acme/widget", Reviewers: map[string]Reviewer{"unknown": {}}}
		},
	} {
		d := Empty()
		edit(&d)
		if _, err := d.Resolve(42); err == nil {
			t.Fatal("invalid settings accepted")
		}
	}
	d := Empty()
	d.Repositories["42"] = Override{Name: "acme/widget", Reviewers: map[string]Reviewer{"unknown": {}}}
	if _, err := d.Resolve(42); err == nil || !strings.Contains(err.Error(), "unknown reviewer unknown") {
		t.Fatal(err)
	}
	d = Empty()
	d.Repositories["42"] = Override{Name: "acme/widget", Synthesis: &Selection{Model: "--unsafe", Reasoning: "low"}}
	if _, err := d.Resolve(42); err == nil || !strings.Contains(err.Error(), "synthesis:") {
		t.Fatal(err)
	}
}

type database struct {
	item  map[string]types.AttributeValue
	fail  bool
	reads int
}

func (d *database) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if !aws.ToBool(in.ConsistentRead) {
		return nil, errors.New("read must be consistent")
	}
	d.reads++
	if d.fail {
		return nil, errors.New("unavailable")
	}
	return &dynamodb.GetItemOutput{Item: d.item}, nil
}
func (d *database) PutItem(_ context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	if d.item != nil {
		v, ok := in.ExpressionAttributeValues[":revision"].(*types.AttributeValueMemberN)
		if !ok || v.Value != d.item["revision"].(*types.AttributeValueMemberN).Value {
			return nil, &types.ConditionalCheckFailedException{}
		}
	} else if aws.ToString(in.ConditionExpression) != "attribute_not_exists(pk)" {
		return nil, errors.New("missing creation guard")
	}
	d.item = in.Item
	return &dynamodb.PutItemOutput{}, nil
}
func TestStorageRoundTripConflictAndCorruption(t *testing.T) {
	ctx := context.Background()
	db := &database{}
	store := DynamoStore{API: db, Table: "settings"}
	d, err := store.Load(ctx)
	if err != nil || d.Revision != 0 {
		t.Fatal(d, err)
	}
	if err = store.Save(ctx, d, 0); err != nil {
		t.Fatal(err)
	}
	if err = store.Save(ctx, d, 0); !errors.Is(err, ErrConflict) {
		t.Fatal("stale creation accepted", err)
	}
	d, err = store.Load(ctx)
	if err != nil || d.Revision != 1 {
		t.Fatal(d, err)
	}
	d.Defaults.Synthesis = Selection{"custom-synthesis", "high"}
	// An explicitly saved older Claude effort survives the new medium default.
	d.Defaults.Reviewers["claude"] = Reviewer{true, Selection{"sonnet", "low"}}
	if err = store.Save(ctx, d, 1); err != nil {
		t.Fatal(err)
	}
	if err = store.Save(ctx, d, 1); !errors.Is(err, ErrConflict) {
		t.Fatal("stale update accepted", err)
	}
	loaded, err := store.Load(ctx)
	if err != nil || loaded.Defaults.Synthesis.Model != "custom-synthesis" || loaded.Revision != 2 {
		t.Fatal(loaded, err)
	}
	if loaded.Defaults.Reviewers["claude"].Reasoning != "low" {
		t.Fatal("saved Claude effort replaced by the new default")
	}
	db.item["data"] = &types.AttributeValueMemberS{Value: `{}`}
	if _, err = store.Load(ctx); err == nil {
		t.Fatal("corruption fell back to defaults")
	}
	db.fail = true
	if _, err = store.Load(ctx); err == nil {
		t.Fatal("outage fell back to defaults")
	}
}
