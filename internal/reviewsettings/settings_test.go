package reviewsettings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

func TestRepositoryInheritanceAndImmutableSnapshot(t *testing.T) {
	d := Empty()
	d.Repositories["42"] = Override{Name: "acme/widget", Reviewers: map[string]Reviewer{"claude": {false, Selection{Model: "custom-model", Reasoning: "high"}}}, Synthesis: &Selection{Model: "synthesis-model", Reasoning: "medium"}}
	s, err := d.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Settings.Enabled()) != 3 || s.Settings.Reviewers["claude"].Enabled || s.Settings.Synthesis.Model != "synthesis-model" {
		t.Fatal(s)
	}
	d.Defaults.Reviewers["codex"] = Reviewer{true, Selection{Model: "new-default", Reasoning: "high"}}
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

func TestIndependentClaudeControlsPersistAndInherit(t *testing.T) {
	d := Empty()
	if got := d.Defaults.Reviewers["claude"]; got.Reasoning != "high" || got.ReviewIntensity != "medium" {
		t.Fatalf("defaults: %+v", got)
	}
	claude := d.Defaults.Reviewers["claude"]
	claude.Model, claude.ReviewIntensity = "opus", "low"
	d.Repositories["42"] = Override{Name: "acme/widget", Reviewers: map[string]Reviewer{"claude": claude}}
	store := DynamoStore{API: &database{}, Table: "settings"}
	if err := store.Save(context.Background(), d, 0); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := loaded.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := snapshot.Settings.FindInstance("claude"); got.Model != "opus" || got.Reasoning != "high" || got.ReviewIntensity != "low" {
		t.Fatalf("override lost: %+v", got)
	}
	inherited, err := loaded.Resolve(43)
	if err != nil || inherited.Settings.Reviewers["claude"].ReviewIntensity != "medium" {
		t.Fatal("override leaked into defaults", err)
	}
	for _, reasoning := range []string{"low", "high"} {
		old := Selection{Model: "opus", Reasoning: reasoning}
		if old.EffectiveReviewIntensity() != "medium" {
			t.Fatal("old settings coupled to reasoning")
		}
	}
	if err := (Selection{Model: "opus", Reasoning: "high", ReviewIntensity: "max"}).ValidateForProvider("claude"); err == nil {
		t.Fatal("unsupported review level accepted")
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
	d.Defaults.Synthesis = Selection{Model: "custom-synthesis", Reasoning: "high"}
	// An explicitly saved older Claude effort survives the new high default.
	d.Defaults.Reviewers["claude"] = Reviewer{true, Selection{Model: "sonnet", Reasoning: "low"}}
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

func TestModernSettingsSaveNeedsOnlyConditionalWrite(t *testing.T) {
	ctx := context.Background()
	db := &database{}
	store := DynamoStore{API: db, Table: "settings"}
	if err := store.Save(ctx, Empty(), 0); err != nil {
		t.Fatal(err)
	}
	d, err := store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	limit := 0
	d.Repositories["42"] = Override{Name: "acme/widget", AutomaticFollowups: &limit}
	// A current complete document can save even if subsequent reads are down;
	// revision safety remains the conditional write's responsibility.
	db.fail = true
	if err := store.Save(ctx, d, 1); err != nil {
		t.Fatal("modern write depended on another read", err)
	}
	if err := store.Save(ctx, d, 1); !errors.Is(err, ErrConflict) {
		t.Fatal("write-only stale update lost its revision guard", err)
	}
}

// Callers log these errors as the specific cause, so every message must be
// MAR-authored and the SDK cause must stay classifiable but out of the text.
func TestFailuresAreAuthoredAndKeepCauses(t *testing.T) {
	d := Empty()
	d.Defaults.Synthesis.Model = "--unsafe"
	_, err := d.Resolve(42)
	var field *SelectionError
	if failure.Message(err) != "synthesis: model must be a provider model ID (1–128 characters, no spaces)" || !errors.As(err, &field) || field.Field != "model" {
		t.Fatalf("validation failure = %v, authored=%q", err, failure.Message(err))
	}
	outage := &smithy.GenericAPIError{Code: "ProvisionedThroughputExceededException", Message: "raw-service-text"}
	_, err = DynamoStore{API: failingDatabase{outage}, Table: "settings"}.Load(context.Background())
	var api smithy.APIError
	if failure.Message(err) != "review settings could not be read" || strings.Contains(err.Error(), "raw-service-text") || !errors.As(err, &api) || api.ErrorCode() != "ProvisionedThroughputExceededException" {
		t.Fatalf("storage failure = %v", err)
	}
	err = DynamoStore{API: failingDatabase{outage}, Table: "settings"}.Save(context.Background(), Empty(), 0)
	if failure.Message(err) != "review settings could not be saved" || strings.Contains(err.Error(), "raw-service-text") || !errors.As(err, &api) {
		t.Fatalf("save failure = %v", err)
	}
}

// A DynamoDB failure keeps the allowlisted service metadata (code, HTTP status,
// request ID) so hosted-start's stderr JSON and every consumer can tell
// AccessDenied from throttling, without copying the SDK message.
func TestStorageFailuresKeepServiceMetadata(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	denied := &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "raw-service-text"}
	store := DynamoStore{API: failingDatabase{denied}, Table: "mar-settings"}
	_, loadErr := store.Load(context.Background())
	saveErr := store.Save(context.Background(), Empty(), 0)
	for operation, err := range map[string]error{"GetItem": loadErr, "PutItem": saveErr} {
		details, ok := artifacts.ServiceDetails(err)
		if !ok || details.Service != "DynamoDB" || details.Operation != operation || details.Code != "AccessDeniedException" || strings.Contains(err.Error(), "raw-service-text") {
			t.Fatalf("%s: details=%+v ok=%v err=%v", operation, details, ok, err)
		}
	}
	seen := map[string]bool{}
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("log line is not JSON: %s", line)
		}
		if record["msg"] != "service_failure" || record["level"] != "ERROR" || record["service"] != "DynamoDB" || record["error_code"] != "AccessDeniedException" || record["key"] != "mar-settings" {
			t.Fatalf("record=%v", record)
		}
		seen[record["operation"].(string)] = true
	}
	if !seen["GetItem"] || !seen["PutItem"] || strings.Contains(logs.String(), "raw-service-text") {
		t.Fatalf("logs=%s", logs.String())
	}
}

type failingDatabase struct{ err error }

func (f failingDatabase) GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return nil, f.err
}
func (f failingDatabase) PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	return nil, f.err
}

// A document that fails validation is a permanent input problem: Save must
// say so distinctly (and never write), so callers do not report it as an
// outage to retry.
func TestSaveRejectsInvalidDocumentsDistinctlyFromOutages(t *testing.T) {
	oversized := Empty()
	for i := 1; i <= 1500; i++ {
		oversized.Repositories[strconv.Itoa(i)] = Override{Name: strings.Repeat("r", 256)}
	}
	negative := Empty()
	followups := -1
	negative.Repositories["42"] = Override{Name: "acme/widget", AutomaticFollowups: &followups}
	for _, tc := range []struct {
		name, message string
		document      Document
		tooLarge      bool
	}{
		{"oversized", "configuration exceeds storage limit; remove unused repository overrides", oversized, true},
		{"invalid override", "automatic follow-ups must be a non-negative whole number", negative, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &database{}
			err := DynamoStore{API: db, Table: "settings"}.Save(context.Background(), tc.document, 0)
			if !errors.Is(err, ErrInvalid) || errors.Is(err, ErrTooLarge) != tc.tooLarge || failure.Message(err) != tc.message {
				t.Fatalf("err=%v invalid=%v tooLarge=%v", err, errors.Is(err, ErrInvalid), errors.Is(err, ErrTooLarge))
			}
			if db.item != nil {
				t.Fatal("invalid settings were written")
			}
		})
	}
	outage := DynamoStore{API: failingDatabase{&smithy.GenericAPIError{Code: "InternalServerError"}}, Table: "settings"}.Save(context.Background(), Empty(), 0)
	if outage == nil || errors.Is(outage, ErrInvalid) {
		t.Fatalf("outage classified as invalid settings: %v", outage)
	}
}

func TestReviewerMapSizeValidation(t *testing.T) {
	const message = "settings must include the codex, claude, antigravity, and grok reviewer configurations, and may include muse"
	for _, tc := range []struct {
		name    string
		remove  []string
		add     string
		wantErr string
	}{
		{name: "three configurations", remove: []string{"muse", "grok"}, wantErr: message},
		{name: "four required configurations", remove: []string{"muse"}},
		{name: "five configurations including optional muse"},
		{name: "six configurations", add: "unknown", wantErr: message},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := Defaults()
			for _, provider := range tc.remove {
				delete(settings.Reviewers, provider)
			}
			if tc.add != "" {
				settings.Reviewers[tc.add] = settings.Reviewers["codex"]
			}
			err := settings.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("valid reviewer map rejected: %v", err)
				}
			} else if err == nil || failure.Message(err) != tc.wantErr {
				t.Fatalf("validation error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestMuseIsOptInAndHistoricalFourProviderMapsRemainValid(t *testing.T) {
	settings := Defaults()
	if settings.Reviewers["muse"].Enabled {
		t.Fatal("Muse was enabled without connection or selection")
	}
	delete(settings.Reviewers, "muse")
	if err := settings.Validate(); err != nil {
		t.Fatalf("historical settings invalid: %v", err)
	}
	if len(settings.ReviewerInstances()) != 4 {
		t.Fatal("historical reviewer list changed")
	}
	settings.Instances = []Instance{{ID: "muse-one", Label: "Muse", Provider: "muse", Reviewer: Reviewer{Enabled: true, Selection: Selection{Model: "muse-spark-1.3", Reasoning: "high"}}}}
	settings.Reviewers = nil
	if err := settings.Validate(); err != nil {
		t.Fatal(err)
	}
}
