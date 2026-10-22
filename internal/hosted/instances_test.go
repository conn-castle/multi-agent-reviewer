package hosted

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/ssm"

	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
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
	snapshot, err := d.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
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

// A hosted start whose stored settings enable more reviewers than the limit is
// refused with the MAR-authored limit message before the deployment snapshot
// is read or retained, before any input is stored and before any execution
// starts. An explicit --providers selection does not bypass the refusal.
func TestHostedStartRefusesMoreThanMaximumReviewersBeforeAnyWork(t *testing.T) {
	snapshot := identicalOpusRoster(t, reviewsettings.MaxEnabledReviewers+1)
	want := fmt.Sprintf("%d reviewers are enabled, but at most %d reviewers can be enabled per repository; disable or remove reviewers in review settings", reviewsettings.MaxEnabledReviewers+1, reviewsettings.MaxEnabledReviewers)
	for _, providers := range [][]string{nil, {"claude"}} {
		api := &fakeSFN{}
		store := &recordingStore{objects: map[string][]byte{}}
		ssm := &countingSSM{}
		_, err := Start(context.Background(), StartOptions{Settings: &snapshot, Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket", Providers: providers},
			Clients{SFN: api, SSM: ssm, Store: store},
			Outputs{DeploymentParameter: deployment.Parameter, StateMachineArn: "arn:live", FixtureStateMachineArn: "arn:fixture", Bucket: "mar-dev-bucket"})
		if !errors.Is(err, reviewsettings.ErrTooManyReviewers) || failure.Message(err) != want {
			t.Fatalf("providers=%v err=%v message=%q", providers, err, failure.Message(err))
		}
		if ssm.gets != 0 || store.puts != 0 || api.started != 0 {
			t.Fatalf("work started before refusal: ssm=%d puts=%d starts=%d", ssm.gets, store.puts, api.started)
		}
	}
}

type countingSSM struct {
	fakeSSM
	gets int
}

func (c *countingSSM) GetParameter(ctx context.Context, in *ssm.GetParameterInput, opts ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	c.gets++
	return c.fakeSSM.GetParameter(ctx, in, opts...)
}
