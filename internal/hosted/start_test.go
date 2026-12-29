package hosted

import (
	"bytes"
	"context"
	"slices"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func TestSettingsBoundProviderSelection(t *testing.T) {
	snapshot, err := reviewsettings.Empty().Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	v := snapshot.Settings.Instances[providerIndex("claude")].Reviewer
	v.Enabled = false
	snapshot.Settings.Instances[providerIndex("claude")].Reviewer = v
	for _, providers := range [][]string{nil, {}, {"codex"}} {
		input, err := NewExecutionInput(StartOptions{Settings: &snapshot, Providers: providers})
		if err != nil {
			t.Fatal(err)
		}
		if input.Automatic {
			t.Fatal("operator start consumed automatic admission")
		}
		want := 3
		if len(providers) > 0 {
			want = 1
		}
		if len(input.Providers) != want {
			t.Fatal(input.Providers)
		}
		for _, p := range input.Providers {
			if p.Provider == "claude" {
				t.Fatal("disabled reviewer selected")
			}
		}
	}
	if _, err := NewExecutionInput(StartOptions{Settings: &snapshot, Providers: []string{"claude"}}); err == nil {
		t.Fatal("explicit selection bypassed settings")
	}
	input, err := NewExecutionInput(StartOptions{Settings: &snapshot, Providers: []string{"codex", " grok"}})
	if err != nil || len(input.Providers) != 2 || input.Providers[1].Provider != "grok" {
		t.Fatal("spaced provider list rejected", err, input.Providers)
	}
	if _, err := NewExecutionInput(StartOptions{Settings: &snapshot, Providers: []string{" claude"}}); err == nil {
		t.Fatal("trimmed disabled reviewer accepted")
	}
	for _, fixtureReviewer := range snapshot.Settings.ReviewerInstances() {
		p, v := fixtureReviewer.Provider, fixtureReviewer.Reviewer
		v.Enabled = false
		snapshot.Settings.Instances[providerIndex(p)].Reviewer = v
	}
	if _, err := NewExecutionInput(StartOptions{Settings: &snapshot}); err == nil {
		t.Fatal("all-disabled started")
	}
}

func TestLiveExecutionSchedule(t *testing.T) {
	start, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 1, Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex, reviewer.Antigravity}})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := EncodeExecution(t.Context(), start, nil)
	if err != nil {
		t.Fatal(err)
	}
	input, err := cloudstage.DecodeExecutionInput(raw)
	if err != nil || input.RunID != start.RunID || len(input.Providers) != 2 || !slices.Equal(input.Providers, start.Providers) {
		t.Fatalf("invalid live schedule: %+v %v", input, err)
	}
	if input.StageAgents == nil || input.StageAgents.Normalize != reviewer.Codex || input.StageAgents.Consolidate != reviewer.Codex {
		t.Fatalf("default stage agents: %+v", input.StageAgents)
	}
	for _, p := range input.Providers {
		if p.ProviderAttemptID == input.ConsolidationAttemptID {
			t.Fatal("normalization reused a provider attempt")
		}
	}
	if bytes.Contains(raw, []byte(`"product_outcome"`)) {
		t.Fatalf("live schedule included product_outcome: %s", raw)
	}
}

func TestNewExecutionInputRejectionsAreAuthored(t *testing.T) {
	snapshot, err := reviewsettings.Empty().Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	claude := snapshot.Settings.Instances[providerIndex("claude")].Reviewer
	claude.Enabled = false
	snapshot.Settings.Instances[providerIndex("claude")].Reviewer = claude
	disabled, err := reviewsettings.Empty().Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	for _, fixtureReviewer := range disabled.Settings.ReviewerInstances() {
		p, v := fixtureReviewer.Provider, fixtureReviewer.Reviewer
		v.Enabled = false
		disabled.Settings.Instances[providerIndex(p)].Reviewer = v
	}
	for want, opts := range map[string]StartOptions{
		"all reviewers are disabled for this repository": {Settings: &disabled},
		"claude is disabled in repository settings":      {Settings: &snapshot, Providers: []string{"claude"}},
	} {
		_, err := NewExecutionInput(opts)
		if got := reviewer.FailureMessage(err); got != want {
			t.Errorf("FailureMessage = %q, want %q", got, want)
		}
	}
}

// Configuration rejections must retain their specific MAR-authored message.
func TestHostedConfigurationRejectionsAreAuthored(t *testing.T) {
	valid := `{"lifecycleTable":"mar-lifecycle","stateMachineArn":"arn:live","fixtureStateMachineArn":"arn:fixture","bucket":"mar-dev-bucket"}`
	for value, want := range map[string]string{
		"":         "hosted operational configuration could not be read",
		`not json`: "hosted operational configuration is invalid",
		`{"lifecycleTable":"mar-lifecycle","stateMachineArn":"arn:live","fixtureStateMachineArn":"arn:fixture","bucket":"mar-dev-bucket","githubAppId":"x"}`: "hosted operational configuration is invalid",
	} {
		api := &fakeSSM{}
		if value != "" {
			api.val = &value
		}
		_, err := LoadOutputs(context.Background(), api)
		if got := reviewer.FailureMessage(err); got != want {
			t.Errorf("LoadOutputs(%q) FailureMessage = %q, want %q", value, got, want)
		}
	}
	if _, err := LoadOutputs(context.Background(), &fakeSSM{val: &valid}); err != nil {
		t.Fatal(err)
	}
}
