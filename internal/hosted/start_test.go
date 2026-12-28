package hosted

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"testing"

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

func TestFixtureExecutionKeepsMintedAttemptsAndDefaultStageAgents(t *testing.T) {
	input, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 9, Providers: []string{reviewer.Codex, reviewer.Grok}, Bucket: "mar-dev-bucket", Fixture: true})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := EncodeExecution(t.Context(), input, nil)
	if err != nil {
		t.Fatal(err)
	}
	var wire ExecutionInput
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.StageAgents == nil || wire.StageAgents.Normalize != reviewer.Codex || wire.StageAgents.Consolidate != reviewer.Codex {
		t.Fatalf("fixture workflow did not receive explicit Codex stage agents: %+v", wire.StageAgents)
	}
	if wire.RunID == "" || len(wire.Providers) != 2 || !slices.Equal(wire.Providers, input.Providers) {
		t.Fatalf("encoded fixture lost its schedule: %+v", wire)
	}
	ids := []string{wire.Providers[0].ProviderAttemptID, wire.Providers[1].ProviderAttemptID, wire.ConsolidationAttemptID}
	if slices.Contains(ids, "") || ids[0] == ids[1] || ids[0] == ids[2] || ids[1] == ids[2] {
		t.Fatalf("attempt ids missing or reused: %q", ids)
	}
}

func TestNewExecutionInputFixtureOutcomes(t *testing.T) {
	input, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 1, Bucket: "mar-dev-bucket", Fixture: true})
	if err != nil {
		t.Fatal(err)
	}
	foundFail := false
	foundUncommitted := false
	for _, item := range input.Providers {
		if item.Provider == reviewer.Claude && item.ProductOutcome == "native_failed" {
			foundFail = true
		}
		if item.ProductOutcome == "uncommitted" {
			foundUncommitted = true
		}
		if item.Provider != reviewer.Claude && item.ProductOutcome != "success" {
			t.Fatalf("default fixture provider %s outcome=%s", item.Provider, item.ProductOutcome)
		}
	}
	if !foundFail {
		t.Fatalf("default fixture omitted committed provider failure: %+v", input.Providers)
	}
	if foundUncommitted {
		t.Fatal("default fixture injected an uncommitted branch")
	}

	failInput, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 1, ExpectUnreconciledFailure: true, Bucket: "mar-dev-bucket", Fixture: true})
	if err != nil {
		t.Fatal(err)
	}
	foundUncommitted = false
	for _, item := range failInput.Providers {
		if item.Provider == reviewer.Grok && item.ProductOutcome == "uncommitted" {
			foundUncommitted = true
		}
	}
	if !foundUncommitted {
		t.Fatalf("unreconciled-failure fixture omitted uncommitted grok: %+v", failInput.Providers)
	}
	if _, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 1, ExpectUnreconciledFailure: true, Bucket: "mar-dev-bucket"}); err == nil {
		t.Fatal("unreconciled-failure proof was accepted for a live execution")
	}
}

func TestLaunchFailedFixtureIsExplicitAndControlled(t *testing.T) {
	input, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 1, Fixture: true, Providers: []string{reviewer.Codex, reviewer.Antigravity}, LaunchFailedProvider: reviewer.Antigravity})
	if err != nil {
		t.Fatal(err)
	}
	if input.Providers[0].ProductOutcome != "success" || input.Providers[1].ProductOutcome != "launch_failed" {
		t.Fatalf("unexpected fixture outcomes: %+v", input.Providers)
	}
	if _, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 1, Fixture: true, Providers: []string{reviewer.Codex}, LaunchFailedProvider: reviewer.Antigravity}); err == nil {
		t.Fatal("unselected launch-failed provider was accepted")
	}
	if _, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 1, Fixture: true, Providers: []string{reviewer.Grok}, LaunchFailedProvider: reviewer.Grok, ExpectUnreconciledFailure: true}); err == nil {
		t.Fatal("conflicting failure fixtures were accepted")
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
	fixture := StartOptions{Repository: "acme/widget", PullNumber: 1, Bucket: "mar-dev-bucket", Fixture: true}
	with := func(change func(*StartOptions)) StartOptions {
		opts := fixture
		change(&opts)
		return opts
	}
	for want, opts := range map[string]StartOptions{
		"launch-failed and unreconciled-failure fixtures are mutually exclusive": with(func(o *StartOptions) {
			o.ExpectUnreconciledFailure, o.LaunchFailedProvider = true, reviewer.Grok
		}),
		"fixture execution cannot use live review settings": with(func(o *StartOptions) { o.Settings = &snapshot }),
		"all reviewers are disabled for this repository":    {Settings: &disabled},
		"claude is disabled in repository settings":         {Settings: &snapshot, Providers: []string{"claude"}},
		"unreconciled-failure proof requires a fixture execution": with(func(o *StartOptions) {
			o.Fixture, o.ExpectUnreconciledFailure = false, true
		}),
		"unreconciled-failure fixture requires grok in the selected providers": with(func(o *StartOptions) {
			o.ExpectUnreconciledFailure, o.Providers = true, []string{reviewer.Codex}
		}),
		"launch-failed fixture provider must be selected": with(func(o *StartOptions) {
			o.Providers, o.LaunchFailedProvider = []string{reviewer.Codex}, reviewer.Antigravity
		}),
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

func TestUsageLimitFixturePreservesSelectedNativeSuccesses(t *testing.T) {
	input, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 1, Bucket: "test-artifacts", Providers: []string{"codex", "claude", "grok"}, Fixture: true, UsageLimitFixture: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range input.Providers {
		want := "extraction_usage_limit"
		if p.Provider == "codex" {
			want = "usage_limit"
		}
		if p.ProductOutcome != want {
			t.Fatalf("provider=%+v", p)
		}
	}
	if _, err := NewExecutionInput(StartOptions{Repository: "acme/widget", PullNumber: 1, Bucket: "test-artifacts", Providers: []string{"codex"}, UsageLimitFixture: true}); err == nil {
		t.Fatal("failure injection accepted for live workflow")
	}
}

// Resume canary input requires a manual start with repository settings that
// leave a sibling to reuse. The deployed workflow confines it to its repository.
func TestResumeCanaryInputInjectsARecoverableFailure(t *testing.T) {
	snapshot, err := reviewsettings.Empty().Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	opts := StartOptions{Settings: &snapshot, Repository: "acme/canary", PullNumber: 5, Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex, reviewer.Grok}}
	for _, canary := range []bool{true, false} {
		opts.ResumeCanary = canary
		input, err := NewExecutionInput(opts)
		if err != nil {
			t.Fatal(err)
		}
		// An ordinary live input never carries injected outcomes.
		want := map[string]string{reviewer.Codex: "", reviewer.Grok: ""}
		if canary {
			want = map[string]string{reviewer.Codex: "usage_limit", reviewer.Grok: "extraction_usage_limit"}
		}
		outcomes := map[string]string{}
		for _, p := range input.Providers {
			outcomes[p.Provider] = p.ProductOutcome
		}
		if input.Automatic || !maps.Equal(outcomes, want) {
			t.Fatalf("canary=%t input=%+v", canary, input)
		}
	}
	opts.ResumeCanary = true
	for name, change := range map[string]func(*StartOptions){
		"automatic":             func(o *StartOptions) { o.Automatic = true },
		"without Codex":         func(o *StartOptions) { o.Providers = []string{reviewer.Grok} },
		"Codex without sibling": func(o *StartOptions) { o.Providers = []string{reviewer.Codex} },
		"without settings":      func(o *StartOptions) { o.Settings = nil },
		"with fixture":          func(o *StartOptions) { o.Fixture = true },
	} {
		o := opts
		change(&o)
		if _, err := NewExecutionInput(o); err == nil {
			t.Errorf("%s: canary input accepted", name)
		}
	}
}
