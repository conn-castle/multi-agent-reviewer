package reviewsettings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func ptr[T any](value T) *T { return &value }

func TestCustomizedBlocksPersistAllValuesAcrossDefaultsChanges(t *testing.T) {
	d := Empty()
	d.Repositories["42"] = Override{Name: "acme/widget", ReviewerFields: map[string]InstanceOverride{
		"codex":  {Provider: "codex", Enabled: ptr(false), SelectionOverride: SelectionOverride{Model: ptr(d.Defaults.Reviewers["codex"].Model)}},
		"claude": {Provider: "claude", SelectionOverride: SelectionOverride{ReviewIntensity: ptr("low")}},
	}, SynthesisFields: &SelectionOverride{Model: ptr(d.Defaults.Synthesis.Model)}, AutomaticFollowups: ptr(0)}
	store := DynamoStore{API: &database{}, Table: "settings"}
	if err := store.Save(context.Background(), d, 0); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	before, err := loaded.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	rows := loaded.Defaults.ReviewerInstances()
	for i := range rows {
		rows[i].Label = "Changed " + rows[i].ID
		rows[i].Reasoning = "medium"
		if rows[i].Provider == "antigravity" {
			rows[i].Model = "gemini-3.8-flash-medium"
		}
		if rows[i].Provider == "codex" {
			rows[i].Model = "future-codex"
		}
	}
	rows = append(rows, Instance{ID: "extra", Provider: "grok", Label: "Extra", Reviewer: Reviewer{Enabled: true, Selection: Selection{Model: "grok-future", Reasoning: "high"}}})
	if err := loaded.SetReviewerInstances(rows); err != nil {
		t.Fatal(err)
	}
	loaded.Defaults.Synthesis = Selection{Model: "new-synthesis", Reasoning: "high"}
	loaded.Defaults.AutomaticFollowups = ptr(4)
	if err := store.Save(context.Background(), loaded, loaded.Revision); err != nil {
		t.Fatal(err)
	}
	loaded, err = store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	after, err := loaded.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	codex, _ := after.Settings.FindInstance("codex")
	claude, _ := after.Settings.FindInstance("claude")
	if codex.Enabled || codex.Model != before.Settings.ReviewerInstances()[0].Model || codex.Reasoning != "low" || codex.Label != "codex" || claude.ReviewIntensity != "low" || claude.Reasoning != "high" || len(after.Settings.ReviewerInstances()) != 5 || after.Settings.FollowupLimit() != 0 || after.Settings.NormalizationSelection() != before.Settings.NormalizationSelection() || after.Settings.CombinationSelection() != before.Settings.CombinationSelection() {
		t.Fatalf("intent or inheritance lost: %+v", after)
	}
	if before.Settings.ReviewerInstances()[0].Reasoning != "low" || len(before.Settings.ReviewerInstances()) != 5 {
		t.Fatal("earlier snapshot mutated")
	}
	// Snapshots contain resolved settings only and strict historical decoders
	// still accept the Settings shape (no sparse override fields escape).
	raw, _ := json.Marshal(after)
	var snap Snapshot
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		t.Fatal(err)
	}
	if err := snap.Validate(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "reviewer_fields") || strings.Contains(string(raw), "synthesis_fields") || strings.Contains(string(raw), "reviewer_order") {
		t.Fatal("sparse state leaked into snapshot")
	}
	delete(loaded.Repositories, "42")
	reset, err := loaded.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	if !reset.Settings.Instances[0].Enabled || reset.Settings.Instances[0].Model != "future-codex" || reset.Settings.FollowupLimit() != 4 {
		t.Fatal("reset failed")
	}
}

func TestLegacySparseListFreezesCompleteSettingsOnSave(t *testing.T) {
	d := Empty()
	order := []string{"claude", "codex", "extra"}
	d.Repositories["42"] = Override{Name: "acme/widget", ReviewerOrder: &order, ReviewerFields: map[string]InstanceOverride{
		"extra":  {Provider: "antigravity", Label: ptr("Extra"), Enabled: ptr(false), SelectionOverride: SelectionOverride{Model: ptr("gemini-3.8-flash-high")}},
		"claude": {Provider: "claude", Label: ptr("Focused Claude")},
	}}
	store := DynamoStore{API: &database{}, Table: "settings"}
	if err := store.Save(context.Background(), d, 0); err != nil {
		t.Fatal(err)
	}
	d, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	claude := d.Defaults.Reviewers["claude"]
	claude.Model = "opus"
	d.Defaults.Reviewers["claude"] = claude
	s, err := d.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Settings.Instances) != 3 || s.Settings.Instances[0].Model != "sonnet" || s.Settings.Instances[0].Label != "Focused Claude" || s.Settings.Instances[2].Reasoning != "high" {
		t.Fatal(s)
	}
	empty := []string{}
	d.Repositories["42"] = Override{Name: "acme/widget", ReviewerOrder: &empty}
	if err := store.Save(context.Background(), d, d.Revision); err != nil {
		t.Fatal(err)
	}
	d, err = store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	s, err = d.Resolve(42)
	if err != nil || s.Settings.Instances == nil || len(s.Settings.Instances) != 0 {
		t.Fatal("empty customized list lost", s, err)
	}
}

func TestSparseResolutionRejectsMissingIdentityProviderConflictAndInvalidLists(t *testing.T) {
	for name, o := range map[string]Override{
		"missing":        {ReviewerFields: map[string]InstanceOverride{"gone": {Provider: "codex", Enabled: ptr(false)}}},
		"provider":       {ReviewerFields: map[string]InstanceOverride{"codex": {Provider: "grok", Enabled: ptr(false)}}},
		"duplicate":      {ReviewerOrder: ptr([]string{"codex", "codex"})},
		"incomplete":     {ReviewerOrder: ptr([]string{"extra"}), ReviewerFields: map[string]InstanceOverride{"extra": {Provider: "codex", Label: ptr("Extra")}}},
		"fixed-conflict": {ReviewerFields: map[string]InstanceOverride{"antigravity": {Provider: "antigravity", SelectionOverride: SelectionOverride{Model: ptr("gemini-3.8-flash-high"), Reasoning: ptr("low")}}}},
		"intensity":      {ReviewerFields: map[string]InstanceOverride{"grok": {Provider: "grok", SelectionOverride: SelectionOverride{ReviewIntensity: ptr("low")}}}},
	} {
		t.Run(name, func(t *testing.T) {
			d := Empty()
			o.Name = "acme/widget"
			d.Repositories["42"] = o
			if _, err := d.Resolve(42); err == nil {
				t.Fatal("invalid override resolved")
			}
			if err := d.Validate(); err == nil {
				t.Fatal("invalid override accepted for save")
			}
		})
	}
	d := Empty()
	d.Repositories["42"] = Override{Name: "acme/widget", ReviewerFields: map[string]InstanceOverride{"codex": {Provider: "codex", Enabled: ptr(false)}}}
	rows := d.Defaults.ReviewerInstances()[1:]
	if err := d.SetReviewerInstances(rows); err != nil {
		t.Fatal(err)
	}
	// Validate must also catch a stored document whose defaults were changed
	// outside the membership setter.
	d.Defaults.Instances, d.Defaults.Reviewers = rows, nil
	if err := d.Validate(); err == nil || !strings.Contains(err.Error(), "codex") || !strings.Contains(err.Error(), "acme/widget") {
		t.Fatal("missing identity was silently discarded", err)
	}
}

func TestHistoricalOverrideFormatsRemainExplicitAndReadable(t *testing.T) {
	d := Empty()
	items := d.Defaults.ReviewerInstances()
	d.Repositories["42"] = Override{Name: "acme/full", Instances: items, Synthesis: &d.Defaults.Synthesis}
	d.Repositories["43"] = Override{Name: "acme/legacy", Reviewers: map[string]Reviewer{"codex": d.Defaults.Reviewers["codex"]}}
	store := DynamoStore{API: &database{}, Table: "settings"}
	if err := store.Save(context.Background(), d, 0); err != nil {
		t.Fatal(err)
	}
	d, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rows := d.Defaults.ReviewerInstances()
	rows[0].Model = "future"
	rows[3].Model = "future-grok"
	if err := d.SetReviewerInstances(rows); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{42, 43} {
		s, err := d.Resolve(id)
		if err != nil {
			t.Fatal(err)
		}
		row, _ := s.Settings.FindInstance("codex")
		if row.Model == "future" {
			t.Fatal("legacy explicit model inherited")
		}
		grok, _ := s.Settings.FindInstance("grok")
		if grok.Model == "future-grok" {
			t.Fatal("historical formats lost original field intent", s)
		}
	}
	full := d.Repositories["42"].ExplicitFields("codex")
	if full.Label == nil || full.Enabled == nil || full.Model == nil || full.Reasoning == nil {
		t.Fatal("full override intent erased")
	}
	var old Snapshot
	dec := json.NewDecoder(strings.NewReader(`{"revision":1,"repository_id":42,"settings":{"reviewer_instances":null,"reviewers":{"codex":{"enabled":true,"model":"old","reasoning":"low"},"claude":{"enabled":true,"model":"sonnet","reasoning":"high"},"antigravity":{"enabled":false,"model":"gemini-old","reasoning":"low"},"grok":{"enabled":false,"model":"grok-old","reasoning":"low"}},"synthesis":{"model":"old","reasoning":"low"}}}`))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&old); err != nil {
		t.Fatal(err)
	}
	if err := old.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestSparseRosterAndStorageLimitsRemainEnforced(t *testing.T) {
	d := Empty()
	d.Defaults.Instances = []Instance{}
	d.Defaults.Reviewers = nil
	for i := 0; i <= MaxEnabledReviewers; i++ {
		d.Defaults.Instances = append(d.Defaults.Instances, Instance{ID: fmt.Sprintf("reviewer-%d", i), Provider: "codex", Label: "Reviewer", Reviewer: Reviewer{Enabled: i < MaxEnabledReviewers, Selection: Selection{Model: "gpt-example", Reasoning: "low"}}})
	}
	d.Repositories["42"] = Override{Name: "acme/widget", ReviewerFields: map[string]InstanceOverride{"reviewer-10": {Provider: "codex", Enabled: ptr(true)}}}
	if err := d.Validate(); !errors.Is(err, ErrTooManyReviewers) {
		t.Fatal("sparse enable bypassed roster limit", err)
	}
	d = Empty()
	for i := 1; i <= 1500; i++ {
		d.Repositories[strconv.Itoa(i)] = Override{Name: strings.Repeat("n", 250), ReviewerFields: map[string]InstanceOverride{"codex": {Provider: "codex", SelectionOverride: SelectionOverride{Model: ptr(strings.Repeat("m", 128))}}}}
	}
	if err := d.Validate(); !errors.Is(err, ErrTooLarge) {
		t.Fatal("sparse format bypassed size limit", err)
	}
}

// Seed the released sparse representation directly: Load must remain read-only,
// while a defaults write freezes its previously effective repository blocks.
func TestDefaultsWriteFreezesReleasedSparseBlocksAgainstPreviousDefaults(t *testing.T) {
	d := Empty()
	d.Revision = 7
	d.Repositories["42"] = Override{Name: "acme/widget", ReviewerOrder: ptr([]string{"claude", "codex"}), ReviewerFields: map[string]InstanceOverride{
		"claude": {Provider: "claude", SelectionOverride: SelectionOverride{Model: ptr("private-model")}},
	}, NormalizationFields: &AgentSelectionOverride{Agent: ptr("grok"), Model: ptr("private-stage")}, CombinationFields: &AgentSelectionOverride{Reasoning: ptr("xhigh")}}
	d.Repositories["43"] = Override{Name: "acme/other", AutomaticFollowups: ptr(0)}
	before, err := d.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	history, _ := json.Marshal(before)
	raw, _ := json.Marshal(d)
	db := &database{item: map[string]types.AttributeValue{"data": &types.AttributeValueMemberS{Value: string(raw)}, "revision": &types.AttributeValueMemberN{Value: "7"}}}
	store := DynamoStore{API: db, Table: "settings"}
	loaded, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if db.item["data"].(*types.AttributeValueMemberS).Value != string(raw) || loaded.Repositories["42"].Instances != nil {
		t.Fatal("read rewrote legacy settings")
	}
	loaded.Defaults.Instances, loaded.Defaults.Reviewers = []Instance{}, nil
	loaded.Defaults.Normalization = &AgentSelection{Agent: "claude", Selection: Selection{Model: "new-normalizer", Reasoning: "high"}}
	loaded.Defaults.Combination = &AgentSelection{Agent: "muse", Selection: Selection{Model: "new-combiner", Reasoning: "high"}}
	loaded.Defaults.AutomaticFollowups = ptr(4)
	reads := db.reads
	if err := store.Save(context.Background(), loaded, 7); err != nil {
		t.Fatal(err)
	}
	if db.reads != reads+1 {
		t.Fatal("legacy migration must read the saved defaults exactly once")
	}
	saved, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	after, err := saved.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before.Settings.ReviewerInstances(), after.Settings.ReviewerInstances()) || before.Settings.NormalizationSelection() != after.Settings.NormalizationSelection() || before.Settings.CombinationSelection() != after.Settings.CombinationSelection() || after.Settings.FollowupLimit() != 4 {
		t.Fatal("custom blocks changed or inherited block froze", after)
	}
	o := saved.Repositories["42"]
	if o.Instances == nil || o.ReviewerOrder != nil || o.ReviewerFields != nil || o.NormalizationFields.Agent == nil || o.NormalizationFields.Model == nil || o.NormalizationFields.Reasoning == nil || o.CombinationFields.Agent == nil || o.CombinationFields.Model == nil || o.CombinationFields.Reasoning == nil {
		t.Fatal("saved blocks are incomplete", o)
	}
	inherited, err := saved.Resolve(43)
	if err != nil || len(inherited.Settings.ReviewerInstances()) != 0 || inherited.Settings.NormalizationSelection() != saved.Defaults.NormalizationSelection() || inherited.Settings.CombinationSelection() != saved.Defaults.CombinationSelection() || inherited.Settings.FollowupLimit() != 0 {
		t.Fatal("migration customized unrelated blocks", inherited, err)
	}
	unchanged, _ := json.Marshal(before)
	if !bytes.Equal(history, unchanged) {
		t.Fatal("frozen run snapshot changed")
	}
}

func TestEmptySynthesisFieldsKeepInheritanceThroughUnrelatedAndDefaultsWrites(t *testing.T) {
	for _, migrateSibling := range []bool{false, true} {
		t.Run(strconv.FormatBool(migrateSibling), func(t *testing.T) {
			d := Empty()
			d.Revision = 7
			d.Defaults.Normalization = &AgentSelection{Agent: "claude", Selection: Selection{Model: "sonnet", Reasoning: "high"}}
			d.Defaults.Combination = &AgentSelection{Agent: "muse", Selection: Selection{Model: "muse-spark-1.3", Reasoning: "high"}}
			d.Repositories["42"] = Override{Name: "acme/widget", SynthesisFields: &SelectionOverride{}, AutomaticFollowups: ptr(0)}
			other := Override{Name: "acme/other"}
			if migrateSibling {
				other.ReviewerFields = map[string]InstanceOverride{"codex": {Provider: "codex", SelectionOverride: SelectionOverride{Model: ptr("private-model")}}}
			}
			d.Repositories["43"] = other
			raw, _ := json.Marshal(d)
			db := &database{item: map[string]types.AttributeValue{"data": &types.AttributeValueMemberS{Value: string(raw)}, "revision": &types.AttributeValueMemberN{Value: "7"}}}
			store := DynamoStore{API: db, Table: "settings"}
			loaded, err := store.Load(context.Background())
			if err != nil || db.item["data"].(*types.AttributeValueMemberS).Value != string(raw) {
				t.Fatal("read changed the released document", err)
			}
			before, err := loaded.Resolve(42)
			if err != nil || before.Settings.NormalizationSelection() != d.Defaults.NormalizationSelection() || before.Settings.CombinationSelection() != d.Defaults.CombinationSelection() {
				t.Fatal("empty shared fields replaced inherited stage agents", before, err)
			}
			other.AutomaticFollowups = ptr(2)
			loaded.Repositories["43"] = other
			if err := store.Save(context.Background(), loaded, 7); err != nil {
				t.Fatal(err)
			}
			loaded, err = store.Load(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if o := loaded.Repositories["42"]; o.NormalizationFields != nil || o.CombinationFields != nil {
				t.Fatal("unrelated save froze empty stage overrides", o)
			}
			loaded.Defaults.Normalization = &AgentSelection{Agent: "grok", Selection: Selection{Model: "grok-4.7", Reasoning: "low"}}
			loaded.Defaults.Combination = &AgentSelection{Agent: "claude", Selection: Selection{Model: "opus", Reasoning: "max"}}
			if err := store.Save(context.Background(), loaded, 8); err != nil {
				t.Fatal(err)
			}
			saved, err := store.Load(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			after, err := saved.Resolve(42)
			if err != nil || after.Settings.NormalizationSelection() != loaded.Defaults.NormalizationSelection() || after.Settings.CombinationSelection() != loaded.Defaults.CombinationSelection() || after.Settings.FollowupLimit() != 0 {
				t.Fatal("empty override stopped following defaults or changed its sibling block", after, err)
			}
			if before.Settings.NormalizationSelection() != d.Defaults.NormalizationSelection() || before.Settings.CombinationSelection() != d.Defaults.CombinationSelection() {
				t.Fatal("prior snapshot was rewritten")
			}
		})
	}
}
