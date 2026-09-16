package hosted

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func TestHostedTwentyIdenticalReviewersHaveIndependentAttempts(t *testing.T) {
	d := reviewsettings.Empty()
	d.Defaults.Reviewers = nil
	for i := 0; i < 20; i++ {
		d.Defaults.Instances = append(d.Defaults.Instances, reviewsettings.Instance{ID: fmt.Sprintf("opus-%d", i), Label: "Opus", Provider: "claude", Reviewer: reviewsettings.Reviewer{Enabled: true, Selection: reviewsettings.Selection{Model: "opus", Reasoning: "high", ReviewIntensity: "medium"}}})
	}
	snapshot, err := d.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	input, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket", Settings: &snapshot})
	if err != nil {
		t.Fatal(err)
	}
	if len(input.Providers) != 20 {
		t.Fatalf("only %d reviewers scheduled", len(input.Providers))
	}
	seen := map[string]bool{}
	for i, item := range input.Providers {
		if item.ReviewerID != fmt.Sprintf("opus-%d", i) || seen[item.ProviderAttemptID] {
			t.Fatal("identity lost or shared", item)
		}
		seen[item.ProviderAttemptID] = true
	}
	raw, _ := json.Marshal(input)
	prepared, err := cloudstage.DecodePrepare(raw)
	if err != nil || len(prepared.Providers) != 20 {
		t.Fatal("hosted preparation rejected repeated providers", err)
	}
}
