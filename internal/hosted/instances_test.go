package hosted

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// identicalOpusRoster resolves settings that enable count identical Claude
// reviewer instances.
func identicalOpusRoster(t *testing.T, count int) reviewsettings.Snapshot {
	t.Helper()
	d := reviewsettings.Empty()
	d.Defaults.Instances = []reviewsettings.Instance{}
	for i := 0; i < count; i++ {
		d.Defaults.Instances = append(d.Defaults.Instances, reviewsettings.Instance{ID: fmt.Sprintf("opus-%d", i), Label: "Opus", Provider: "claude", Reviewer: reviewsettings.Reviewer{Enabled: true, Selection: reviewsettings.Selection{Model: "opus", Reasoning: "high", ReviewIntensity: "medium"}}})
	}
	return reviewsettings.Snapshot{RepositoryID: 42, Settings: d.Defaults}
}

func TestHostedMaximumIdenticalReviewersHaveIndependentAttempts(t *testing.T) {
	max := reviewsettings.MaxEnabledReviewers
	snapshot := identicalOpusRoster(t, max)
	input, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket", Settings: &snapshot})
	if err != nil {
		t.Fatal(err)
	}
	if len(input.Providers) != max {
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
	if err != nil || len(prepared.Providers) != max {
		t.Fatal("hosted preparation rejected repeated providers", err)
	}
}
