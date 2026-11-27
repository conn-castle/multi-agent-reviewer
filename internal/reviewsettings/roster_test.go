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
// a repository list, and a complete override that enables its own reviewer row.
func TestSaveRejectsRosterOverTheLimit(t *testing.T) {
	defaults := Empty()
	defaults.Defaults.Instances = roster(MaxEnabledReviewers+1, 0)

	repository := Empty()
	repository.Repositories["42"] = Override{Name: "acme/widget", Instances: roster(MaxEnabledReviewers+2, 3)}

	// The message names the invalid scope and where to fix it.
	for _, tc := range []struct {
		name, message string
		document      Document
	}{
		{"defaults", "installation defaults: 11 reviewers are enabled, but at most 10 reviewers can be enabled per repository; disable or remove reviewers in the installation defaults", defaults},
		{"repository list", "repository acme/widget (ID 42): 12 reviewers are enabled, but at most 10 reviewers can be enabled per repository; open the review settings for acme/widget and disable or remove reviewers there", repository},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &database{}
			err := DynamoStore{API: db, Table: "settings"}.Save(context.Background(), tc.document, 0)
			if !errors.Is(err, ErrInvalid) || !errors.Is(err, ErrTooManyReviewers) || errors.Is(err, ErrTooLarge) || failure.Message(err) != tc.message {
				t.Fatalf("err=%v message=%q", err, failure.Message(err))
			}
			if db.item != nil {
				t.Fatal("a roster over the limit was written")
			}
		})
	}
}

func TestSaveAcceptsRosterAtTheLimitWithDisabledRows(t *testing.T) {
	d := Empty()
	d.Defaults.Instances = roster(MaxEnabledReviewers, 5)
	d.Repositories["42"] = Override{Name: "acme/widget", Instances: roster(MaxEnabledReviewers, 10)}
	if err := (DynamoStore{API: &database{}, Table: "settings"}).Save(context.Background(), d, 0); err != nil {
		t.Fatal(err)
	}
}

func TestLoadRejectsRosterOverTheLimit(t *testing.T) {
	stored := Empty()
	stored.Revision = 3
	stored.Repositories["42"] = Override{Name: "acme/widget", Instances: roster(MaxEnabledReviewers+1, 0)}
	raw, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	db := &database{item: map[string]types.AttributeValue{"data": &types.AttributeValueMemberS{Value: string(raw)}, "revision": &types.AttributeValueMemberN{Value: "3"}}}
	store := DynamoStore{API: db, Table: "settings"}
	_, err = store.Load(context.Background())
	if !errors.Is(err, ErrTooManyReviewers) {
		t.Fatalf("stored over-limit roster: %v", err)
	}
}
