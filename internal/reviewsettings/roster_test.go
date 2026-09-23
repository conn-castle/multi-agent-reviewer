package reviewsettings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

func roster(enabled, disabled int) []Instance {
	items := []Instance{}
	for i := 0; i < enabled+disabled; i++ {
		items = append(items, Instance{ID: fmt.Sprintf("codex-%02d", i), Label: fmt.Sprintf("Codex %d", i), Provider: "codex", Reviewer: Reviewer{Enabled: i < enabled, Selection: Selection{Model: "gpt-5.6-luna", Reasoning: "low"}}})
	}
	return items
}

// More than MaxEnabledReviewers enabled reviewers is an invalid setting: Save
// refuses it as invalid input naming the limit, for the installation defaults,
// a repository list, and a legacy override that enables a default row.
func TestSaveRejectsRosterOverTheLimit(t *testing.T) {
	defaults := Empty()
	defaults.Defaults.Reviewers, defaults.Defaults.Instances = nil, roster(MaxEnabledReviewers+1, 0)

	repository := Empty()
	repository.Repositories["42"] = Override{Name: "acme/widget", Instances: roster(MaxEnabledReviewers+2, 3)}

	// The defaults hold the limit plus a disabled "codex" row; a legacy
	// provider override enabling that row takes the repository past it.
	legacy := Empty()
	legacy.Defaults.Reviewers = nil
	legacy.Defaults.Instances = append(roster(MaxEnabledReviewers, 0), Instance{ID: "codex", Label: "codex", Provider: "codex", Reviewer: Reviewer{Enabled: false, Selection: Selection{Model: "gpt-5.6-luna", Reasoning: "low"}}})
	legacy.Repositories["42"] = Override{Name: "acme/widget", Reviewers: map[string]Reviewer{"codex": {Enabled: true, Selection: Selection{Model: "gpt-5.6-luna", Reasoning: "low"}}}}

	// The message names the scope that exceeds the limit and where to fix
	// it; RosterError tells a caller editing another scope which one it is.
	for _, tc := range []struct {
		name, message string
		document      Document
		repositoryID  int64
		repository    string
	}{
		{"defaults", "installation defaults: 11 reviewers are enabled, but at most 10 reviewers can be enabled per repository; disable or remove reviewers in the installation defaults", defaults, 0, ""},
		{"repository list", "repository acme/widget (ID 42): 12 reviewers are enabled, but at most 10 reviewers can be enabled per repository; open the review settings for acme/widget and disable or remove reviewers there", repository, 42, "acme/widget"},
		{"legacy override", "repository acme/widget (ID 42): 11 reviewers are enabled, but at most 10 reviewers can be enabled per repository; open the review settings for acme/widget and disable or remove reviewers there", legacy, 42, "acme/widget"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &database{}
			err := DynamoStore{API: db, Table: "settings"}.Save(context.Background(), tc.document, 0)
			if !errors.Is(err, ErrInvalid) || !errors.Is(err, ErrTooManyReviewers) || errors.Is(err, ErrTooLarge) || failure.Message(err) != tc.message {
				t.Fatalf("err=%v message=%q", err, failure.Message(err))
			}
			var scope *RosterError
			if !errors.As(err, &scope) || scope.RepositoryID != tc.repositoryID || scope.Name != tc.repository {
				t.Fatalf("roster scope = %+v", scope)
			}
			if db.item != nil {
				t.Fatal("a roster over the limit was written")
			}
		})
	}
}

func TestSaveAcceptsRosterAtTheLimitWithDisabledRows(t *testing.T) {
	d := Empty()
	d.Defaults.Reviewers, d.Defaults.Instances = nil, roster(MaxEnabledReviewers, 5)
	d.Repositories["42"] = Override{Name: "acme/widget", Instances: roster(MaxEnabledReviewers, 10)}
	if err := (DynamoStore{API: &database{}, Table: "settings"}).Save(context.Background(), d, 0); err != nil {
		t.Fatal(err)
	}
}

// A document saved before the limit existed still loads and resolves, so the
// settings page can show and fix it; the resolved settings then fail the
// roster check execution applies before any work starts.
func TestPreviouslySavedRosterOverTheLimitLoadsAndIsRefusedForExecution(t *testing.T) {
	stored := Empty()
	stored.Revision = 3
	stored.Repositories["42"] = Override{Name: "acme/widget", Instances: roster(MaxEnabledReviewers+1, 0)}
	raw, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	db := &database{item: map[string]types.AttributeValue{"data": &types.AttributeValueMemberS{Value: string(raw)}, "revision": &types.AttributeValueMemberN{Value: "3"}}}
	store := DynamoStore{API: db, Table: "settings"}
	loaded, err := store.Load(context.Background())
	if err != nil {
		t.Fatalf("an over-limit document saved before the limit no longer loads: %v", err)
	}
	snapshot, err := loaded.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	err = snapshot.Settings.ValidateRoster()
	if !errors.Is(err, ErrTooManyReviewers) || failure.Message(err) != "11 reviewers are enabled, but at most 10 reviewers can be enabled per repository; disable or remove reviewers in review settings" {
		t.Fatalf("err=%v", err)
	}
	if other, err := loaded.Resolve(7); err != nil || other.Settings.ValidateRoster() != nil {
		t.Fatalf("an inheriting repository was refused: %v", err)
	}
	// Fixing the repository makes the document saveable again.
	fixed := loaded
	fixed.Repositories = map[string]Override{"42": {Name: "acme/widget", Instances: roster(MaxEnabledReviewers, 1)}}
	if err := store.Save(context.Background(), fixed, 3); err != nil {
		t.Fatal(err)
	}
}
