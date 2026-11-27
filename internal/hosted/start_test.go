package hosted

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dt "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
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
	api := &fakeSFN{}
	if _, err := startWithAdmission(context.Background(), StartOptions{}, Clients{SFN: api}, Outputs{SettingsTable: "configured"}); err == nil || api.started != 0 {
		t.Fatal("missing snapshot accepted")
	}
}

// startWithAdmission supplies the same open control record to unit tests that
// focus on the requested execution rather than the DynamoDB transaction.
func startWithAdmission(ctx context.Context, opts StartOptions, clients Clients, outputs Outputs) (Started, error) {
	if outputs.LifecycleTable == "" {
		outputs.LifecycleTable = "lifecycle"
	}
	if clients.Barrier == nil {
		clients.Barrier = openAdmission{}
	}
	return Start(ctx, opts, clients, outputs)
}

type openAdmission struct{ maintenance.API }

func (openAdmission) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if key, _ := in.Key["sk"].(*dt.AttributeValueMemberS); key != nil && key.Value == maintenance.Control {
		return &dynamodb.GetItemOutput{Item: map[string]dt.AttributeValue{"admission_epoch": maintenance.N(0)}}, nil
	}
	return &dynamodb.GetItemOutput{}, nil
}

func (openAdmission) TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	return &dynamodb.TransactWriteItemsOutput{}, nil
}

type fakeSFN struct {
	running        int
	started        int
	input          string
	machine        string
	describeErr    error
	describeStatus types.ExecutionStatus
	startErr       error
}

func (f *fakeSFN) ListExecutions(_ context.Context, params *sfn.ListExecutionsInput, _ ...func(*sfn.Options)) (*sfn.ListExecutionsOutput, error) {
	if params == nil || params.StateMachineArn == nil || strings.TrimSpace(*params.StateMachineArn) == "" {
		return nil, errors.New("StateMachineArn is required")
	}
	out := &sfn.ListExecutionsOutput{}
	if f.running > 0 {
		out.Executions = []types.ExecutionListItem{{}}
	}
	return out, nil
}

func (f *fakeSFN) StartExecution(_ context.Context, params *sfn.StartExecutionInput, _ ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
	f.started++
	if f.startErr != nil {
		return nil, f.startErr
	}
	if params.StateMachineArn != nil {
		f.machine = *params.StateMachineArn
	}
	if params.Input != nil {
		f.input = *params.Input
	}
	machine := strings.Replace(f.machine, ":stateMachine:", ":execution:", 1)
	if machine == f.machine {
		machine = ""
	}
	arn := machine + ":" + *params.Name
	return &sfn.StartExecutionOutput{ExecutionArn: &arn}, nil
}

func (f *fakeSFN) DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	if f.describeErr != nil {
		return nil, f.describeErr
	}
	status := types.ExecutionStatusSucceeded
	if f.describeStatus != "" {
		status = f.describeStatus
	}
	return &sfn.DescribeExecutionOutput{Status: status}, nil
}

func TestStartAllowsOverlappingExecutions(t *testing.T) {
	sfnAPI := &fakeSFN{running: 1}
	_, err := startWithAdmission(context.Background(), StartOptions{Repository: "acme/widget", PullNumber: 3, Bucket: "mar-dev-bucket"}, liveStartClients(sfnAPI), Outputs{DeploymentParameter: deployment.Parameter, FixtureStateMachineArn: "arn:fixture", StateMachineArn: "arn:aws:states:us-east-1:1:stateMachine:review", Bucket: "mar-dev-bucket"})
	if err != nil {
		t.Fatalf("overlap error=%v", err)
	}
	if sfnAPI.started != 1 {
		t.Fatal("parallel execution was not started")
	}
}

func TestStartMintsAttemptIDsAndExposesFixtureInput(t *testing.T) {
	sfnAPI := &fakeSFN{}
	var buf strings.Builder
	started, err := startWithAdmission(context.Background(), StartOptions{
		Repository: "acme/widget",
		PullNumber: 9,
		Providers:  []string{reviewer.Codex, reviewer.Grok},
		Bucket:     "mar-dev-bucket",
		Fixture:    true,
		Stdout:     &buf,
	}, Clients{SFN: sfnAPI}, Outputs{FixtureStateMachineArn: "arn:fixture", StateMachineArn: "arn:aws:states:us-east-1:1:stateMachine:review", Bucket: "mar-dev-bucket"})
	if err != nil || started.ARN == "" {
		t.Fatalf("Start=%+v err=%v", started, err)
	}
	if !strings.Contains(buf.String(), "fixture execution input") {
		t.Fatalf("fixture input missing: %s", buf.String())
	}
	var input ExecutionInput
	if err := json.Unmarshal([]byte(sfnAPI.input), &input); err != nil {
		t.Fatal(err)
	}
	if input.StageAgents == nil || input.StageAgents.Normalize != reviewer.Codex || input.StageAgents.Consolidate != reviewer.Codex {
		t.Fatalf("fixture workflow did not receive explicit Codex stage agents: %+v", input.StageAgents)
	}
	if input.RunID == "" || len(input.Providers) != 2 {
		t.Fatalf("%+v", input)
	}
	if input.Providers[0].ProviderAttemptID == input.Providers[1].ProviderAttemptID {
		t.Fatal("attempt ids were reused")
	}
	if input.ConsolidationAttemptID == "" {
		t.Fatal("normalization attempt id was not minted")
	}
	if input.Providers[0].ProviderAttemptID == input.ConsolidationAttemptID {
		t.Fatal("normalization attempt id reused a provider attempt id")
	}
	// The caller verifies committed artifacts by the identities actually sent.
	if !started.Fixture || started.RunID != input.RunID || started.Bucket != input.Bucket || started.ConsolidationAttemptID != input.ConsolidationAttemptID ||
		len(started.Providers) != 2 || started.Providers[0] != input.Providers[0] || started.Providers[1] != input.Providers[1] {
		t.Fatalf("started=%+v input=%+v", started, input)
	}
}

func TestStartFixtureDoesNotListEmptyLiveStateMachine(t *testing.T) {
	sfnAPI := &fakeSFN{}
	fixture := "arn:aws:states:us-east-1:1:stateMachine:fixture"
	started, err := startWithAdmission(context.Background(), StartOptions{Bucket: "mar-dev-bucket", Fixture: true}, Clients{SFN: sfnAPI}, Outputs{
		FixtureStateMachineArn: fixture,
		Bucket:                 "mar-dev-bucket",
	})
	if err != nil || started.ARN == "" {
		t.Fatalf("Start=%+v err=%v", started, err)
	}
	if sfnAPI.machine != fixture {
		t.Fatalf("machine=%q want %q", sfnAPI.machine, fixture)
	}
}

func TestStartFixtureUsesFixtureStateMachine(t *testing.T) {
	sfnAPI := &fakeSFN{}
	live := "arn:aws:states:us-east-1:1:stateMachine:review"
	fixture := "arn:aws:states:us-east-1:1:stateMachine:fixture"
	started, err := startWithAdmission(context.Background(), StartOptions{Bucket: "mar-dev-bucket", Fixture: true}, Clients{SFN: sfnAPI}, Outputs{
		StateMachineArn:        live,
		FixtureStateMachineArn: fixture,
		Bucket:                 "mar-dev-bucket",
	})
	if err != nil || started.ARN == "" {
		t.Fatalf("Start=%+v err=%v", started, err)
	}
	if sfnAPI.machine != fixture {
		t.Fatalf("machine=%q want %q", sfnAPI.machine, fixture)
	}
	var input ExecutionInput
	if err := json.Unmarshal([]byte(sfnAPI.input), &input); err != nil {
		t.Fatal(err)
	}
	if input.Repository != "acme/widget" || input.PullNumber != 1 {
		t.Fatalf("%+v", input)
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

func TestWaitResultProvedUnreconciledFailure(t *testing.T) {
	ok := WaitResult{Status: string(types.ExecutionStatusFailed), Error: "provider_reconciliation_failed"}
	if !ok.ProvedUnreconciledFailure() {
		t.Fatal("expected unreconciled failure was not recognized")
	}
	for _, result := range []WaitResult{
		// A Publish failure does not prove provider reconciliation failed.
		{Status: string(types.ExecutionStatusFailed), Error: "finalizer_failed"},
		{Status: string(types.ExecutionStatusFailed), Error: "States.QueryEvaluationError", Cause: "provider_reconciliation_failed"},
		{Status: string(types.ExecutionStatusSucceeded), Error: "provider_reconciliation_failed"},
		{Status: string(types.ExecutionStatusSucceeded)},
	} {
		if result.ProvedUnreconciledFailure() {
			t.Fatalf("%+v was treated as unreconciled-failure proof", result)
		}
	}
}

func TestFailureFixtureRequiresGrokBeforeStarting(t *testing.T) {
	api := &fakeSFN{}
	_, err := startWithAdmission(context.Background(), StartOptions{
		Providers: []string{reviewer.Codex}, ExpectUnreconciledFailure: true, Fixture: true,
	}, Clients{SFN: api}, Outputs{
		StateMachineArn: "arn:live", FixtureStateMachineArn: "arn:fixture", Bucket: "mar-dev-bucket",
	})
	if err == nil || !strings.Contains(err.Error(), "requires grok") || api.started != 0 {
		t.Fatalf("err=%v started=%d", err, api.started)
	}
}

func TestStartUsesDiscardWriterWithoutPanic(t *testing.T) {
	_, err := startWithAdmission(context.Background(), StartOptions{Repository: "acme/widget", PullNumber: 1, Bucket: "mar-dev-bucket", Fixture: true, Stdout: io.Discard}, Clients{SFN: &fakeSFN{}}, Outputs{FixtureStateMachineArn: "arn:fixture", StateMachineArn: "arn:state", Bucket: "mar-dev-bucket"})
	if err != nil {
		t.Fatal(err)
	}
}

func TestWaitReturnsSuccessResult(t *testing.T) {
	api := &fakeSFN{describeStatus: types.ExecutionStatusSucceeded}
	res, err := Wait(context.Background(), api, "arn:execution")
	if err != nil {
		t.Fatalf("Wait err=%v", err)
	}
	if res.Status != string(types.ExecutionStatusSucceeded) {
		t.Fatalf("Status=%q", res.Status)
	}
}

func TestWaitWrapsDescribeExecutionError(t *testing.T) {
	cause := &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "sensitive SDK text"}
	api := &fakeSFN{describeErr: cause}
	_, err := Wait(context.Background(), api, "arn:execution")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, cause) {
		t.Fatalf("error=%v does not wrap cause=%v", err, cause)
	}
	detail, ok := artifacts.ServiceDetails(err)
	if !ok || detail.Service != "StepFunctions" || detail.Operation != "DescribeExecution" || detail.Code != "AccessDeniedException" {
		t.Fatalf("detail=%+v", detail)
	}
	if !strings.HasPrefix(err.Error(), "hosted execution could not be described: ") || strings.Contains(err.Error(), "sensitive SDK text") {
		t.Fatalf("unexpected message: %v", err)
	}
}

func TestStartExecutionFailureExposesCodeNotSDKText(t *testing.T) {
	for _, code := range []string{"ExecutionAlreadyExists", "StateMachineDoesNotExist", "AccessDeniedException", "ThrottlingException"} {
		cause := &smithy.GenericAPIError{Code: code, Message: "sensitive SDK text"}
		_, err := startWithAdmission(context.Background(), StartOptions{Bucket: "mar-dev-bucket", Fixture: true}, Clients{SFN: &fakeSFN{startErr: cause}}, Outputs{FixtureStateMachineArn: "arn:fixture", Bucket: "mar-dev-bucket"})
		detail, ok := artifacts.ServiceDetails(err)
		if !ok || detail.Operation != "StartExecution" || detail.Code != code || !errors.Is(err, cause) {
			t.Fatalf("%s: detail=%+v err=%v", code, detail, err)
		}
		if !strings.HasPrefix(err.Error(), "hosted execution could not be started: ") || !strings.Contains(err.Error(), "code="+code) || strings.Contains(err.Error(), "sensitive SDK text") {
			t.Fatalf("%s: err=%v", code, err)
		}
	}
}

func TestStartLiveUsesLiveMachineWithoutProductOutcomes(t *testing.T) {
	sfnAPI := &fakeSFN{}
	live := "arn:aws:states:us-east-1:1:stateMachine:review"
	fixture := "arn:aws:states:us-east-1:1:stateMachine:fixture"
	var buf strings.Builder
	started, err := startWithAdmission(context.Background(), StartOptions{
		Repository: "conn-castle/example-service",
		PullNumber: 79,
		Providers:  []string{reviewer.Codex, reviewer.Grok},
		Bucket:     "mar-dev-bucket",
		Stdout:     &buf,
	}, liveStartClients(sfnAPI), Outputs{
		DeploymentParameter:    deployment.Parameter,
		StateMachineArn:        live,
		FixtureStateMachineArn: fixture,
		Bucket:                 "mar-dev-bucket",
	})
	if err != nil || started.ARN == "" || started.Fixture {
		t.Fatalf("Start=%+v err=%v", started, err)
	}
	if sfnAPI.machine != live {
		t.Fatalf("machine=%q want %q", sfnAPI.machine, live)
	}
	if strings.Contains(buf.String(), "fixture execution input") {
		t.Fatalf("live start printed fixture input: %s", buf.String())
	}
	var input ExecutionInput
	if err := json.Unmarshal([]byte(sfnAPI.input), &input); err != nil {
		t.Fatal(err)
	}
	if input.Repository != "conn-castle/example-service" || input.PullNumber != 79 {
		t.Fatalf("%+v", input)
	}
	for _, item := range input.Providers {
		if item.ProductOutcome != "" {
			t.Fatalf("live input contained product_outcome: %+v", item)
		}
	}
}

func TestHostedStartRetainsIndependentStageSelections(t *testing.T) {
	ctx := context.Background()
	settings := reviewsettings.Defaults()
	settings.Normalize = &reviewsettings.AgentSelection{Agent: reviewer.Claude, Selection: reviewsettings.Selection{Model: "haiku", Reasoning: "medium"}}
	settings.Consolidate = &reviewsettings.AgentSelection{Agent: reviewer.Muse, Selection: reviewsettings.Selection{Model: "muse-spark-1.3", Reasoning: "high"}}
	snapshot := reviewsettings.Snapshot{Revision: 7, RepositoryID: 42, Settings: settings}
	api := &fakeSFN{}
	clients := liveStartClients(api)
	started, err := startWithAdmission(ctx, StartOptions{Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket", Providers: []string{reviewer.Grok}, Settings: &snapshot}, clients,
		Outputs{DeploymentParameter: deployment.Parameter, SettingsTable: "settings", StateMachineArn: "arn:live", Bucket: "mar-dev-bucket"})
	if err != nil || api.started != 1 || api.machine != "arn:live" || started.Fixture {
		t.Fatalf("hosted start failed: %+v %v", started, err)
	}
	var wire ExecutionInput
	if err := json.Unmarshal([]byte(api.input), &wire); err != nil {
		t.Fatal(err)
	}
	if wire.StageAgents == nil || wire.StageAgents.Normalize != reviewer.Claude || wire.StageAgents.Consolidate != reviewer.Muse || wire.Settings != nil || wire.StoredInput == nil || len(wire.Providers) != 1 || wire.Providers[0].Provider != reviewer.Grok || wire.Providers[0].ProductOutcome != "" {
		t.Fatalf("hosted scheduling lost independent live selections: %+v", wire)
	}
	// A later caller edit cannot change the settings already retained for this run.
	snapshot.Settings.Normalize.Model = "edited-later"
	snapshot.Settings.Consolidate.Agent = reviewer.Grok
	key, err := artifacts.RunKey(started.RunID, "execution-input.json")
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	if err := clients.Store.GetVerified(ctx, started.Bucket, key, &body, wire.StoredInput.SizeBytes, wire.StoredInput.SHA256); err != nil {
		t.Fatal(err)
	}
	var retained ExecutionInput
	if err := json.Unmarshal(body.Bytes(), &retained); err != nil || retained.Settings == nil {
		t.Fatal("hosted settings snapshot missing", err)
	}
	n, c := retained.Settings.Settings.NormalizeSelection(), retained.Settings.Settings.ConsolidateSelection()
	if retained.Settings.Revision != 7 || n.Agent != reviewer.Claude || n.Model != "haiku" || n.Reasoning != "medium" || c.Agent != reviewer.Muse || c.Model != "muse-spark-1.3" || c.Reasoning != "high" {
		t.Fatalf("retained stage settings changed: %+v %+v", n, c)
	}
}

func liveStartClients(api *fakeSFN) Clients {
	snapshot := deployment.Snapshot{
		SchemaVersion: 1, ImageRepository: "123456789012.dkr.ecr.us-east-1.amazonaws.com/reviewer",
		Images:    map[string]string{"trusted": "sha256:" + strings.Repeat("a", 64)},
		Tasks:     map[string]deployment.Task{"prepare": {Definition: "arn:aws:ecs:us-east-1:123456789012:task-definition/prepare:1", Image: "trusted", CPU: 256, MemoryMiB: 512, TimeoutSeconds: 900}},
		Functions: map[string]deployment.Function{"webhook": {MemoryMiB: 128, TimeoutSeconds: 8}},
		Workflow:  deployment.Workflow{TimeoutSeconds: 10800, ProviderConcurrency: 40, PlatformVersion: "LATEST"},
	}
	body, _ := json.Marshal(snapshot)
	value := string(body)
	return Clients{SFN: api, SSM: &fakeSSM{val: &value}, Store: &recordingStore{objects: map[string][]byte{}}}
}

func TestStartLiveRequiresDeploymentSnapshot(t *testing.T) {
	api := &fakeSFN{}
	_, err := startWithAdmission(context.Background(), StartOptions{Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket"}, Clients{SFN: api}, Outputs{StateMachineArn: "arn:live", Bucket: "mar-dev-bucket"})
	if err == nil || !strings.Contains(err.Error(), "deployment snapshot parameter is missing") || api.started != 0 {
		t.Fatalf("missing configuration accepted: %v starts=%d", err, api.started)
	}
}

func TestStartLiveRequiresPullRequest(t *testing.T) {
	api := &fakeSFN{}
	_, err := startWithAdmission(context.Background(), StartOptions{
		Repository: "conn-castle/example-service",
		Bucket:     "mar-dev-bucket",
	}, Clients{SFN: api}, Outputs{
		StateMachineArn: "arn:live", FixtureStateMachineArn: "arn:fixture", Bucket: "mar-dev-bucket",
	})
	if err == nil || !strings.Contains(err.Error(), "pull request number is required") || api.started != 0 {
		t.Fatalf("err=%v started=%d", err, api.started)
	}
}

func TestWaitHonorsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	api := &fakeSFN{describeErr: errors.New("network error")}
	_, err := Wait(ctx, api, "arn:execution")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v want context.Canceled", err)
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

// Configuration and start rejections must retain their specific MAR-authored
// message at the developer runner error boundary.
func TestHostedConfigurationAndStartRejectionsAreAuthored(t *testing.T) {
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

	live := StartOptions{Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket"}
	outputs := Outputs{StateMachineArn: "arn:live", FixtureStateMachineArn: "arn:fixture", Bucket: "mar-dev-bucket"}
	for _, test := range []struct {
		want    string
		opts    StartOptions
		outputs Outputs
	}{
		{"resolve repository settings before starting a hosted review", live, Outputs{StateMachineArn: "arn:live", Bucket: "mar-dev-bucket", SettingsTable: "settings"}},
		{"hosted deployment snapshot parameter is missing", live, outputs},
		{"pull request number is required", StartOptions{Repository: "acme/widget", Bucket: "mar-dev-bucket"}, outputs},
		{"S3 bucket name is invalid", StartOptions{Repository: "acme/widget", PullNumber: 7, Bucket: "Invalid_Bucket"}, outputs},
		{"live state machine is not configured", live, Outputs{Bucket: "mar-dev-bucket"}},
		{"fixture state machine is not configured", StartOptions{Fixture: true}, Outputs{Bucket: "mar-dev-bucket"}},
	} {
		api := &fakeSFN{}
		_, err := startWithAdmission(context.Background(), test.opts, Clients{SFN: api}, test.outputs)
		if got := reviewer.FailureMessage(err); got != test.want || api.started != 0 {
			t.Errorf("Start FailureMessage = %q, want %q (starts=%d)", got, test.want, api.started)
		}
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

// The resume canary starts only its deployment's canary workflow, only for the
// configured repository, from an operator start with repository settings. Its
// original attempt injects the Codex usage limit that makes it recoverable.
func TestResumeCanaryStartIsConfinedToItsWorkflowAndRepository(t *testing.T) {
	snapshot, err := reviewsettings.Empty().Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	outputs := Outputs{DeploymentParameter: deployment.Parameter, StateMachineArn: "arn:aws:states:us-east-1:1:stateMachine:review", FixtureStateMachineArn: "arn:aws:states:us-east-1:1:stateMachine:fixture",
		ResumeCanaryStateMachineArn: "arn:aws:states:us-east-1:1:stateMachine:canary", ResumeCanaryRepository: "acme/canary", Bucket: "mar-dev-bucket"}
	opts := StartOptions{Settings: &snapshot, Repository: "Acme/Canary", PullNumber: 5, Providers: []string{reviewer.Codex, reviewer.Grok}, ResumeCanary: true}
	api := &fakeSFN{}
	started, err := startWithAdmission(context.Background(), opts, liveStartClients(api), outputs)
	if err != nil || api.machine != outputs.ResumeCanaryStateMachineArn || !started.Fixture {
		t.Fatalf("started=%+v machine=%q err=%v", started, api.machine, err)
	}
	var input ExecutionInput
	if err := json.Unmarshal([]byte(api.input), &input); err != nil {
		t.Fatal(err)
	}
	outcomes := map[string]string{}
	for _, p := range input.Providers {
		outcomes[p.Provider] = p.ProductOutcome
	}
	if input.Automatic || input.StoredInput == nil || outcomes[reviewer.Codex] != "usage_limit" || outcomes[reviewer.Grok] != "extraction_usage_limit" {
		t.Fatalf("input=%+v", input)
	}
	for name, change := range map[string]func(*StartOptions, *Outputs){
		"other repository": func(o *StartOptions, _ *Outputs) { o.Repository = "acme/widget" },
		"no canary deployed": func(_ *StartOptions, out *Outputs) {
			out.ResumeCanaryStateMachineArn, out.ResumeCanaryRepository = "", ""
		},
		"automatic":             func(o *StartOptions, _ *Outputs) { o.Automatic = true },
		"without Codex":         func(o *StartOptions, _ *Outputs) { o.Providers = []string{reviewer.Grok} },
		"Codex without sibling": func(o *StartOptions, _ *Outputs) { o.Providers = []string{reviewer.Codex} },
		"without settings":      func(o *StartOptions, _ *Outputs) { o.Settings = nil },
		"with fixture":          func(o *StartOptions, _ *Outputs) { o.Fixture = true },
	} {
		o, out := opts, outputs
		change(&o, &out)
		api := &fakeSFN{}
		if _, err := startWithAdmission(context.Background(), o, liveStartClients(api), out); err == nil || api.started != 0 {
			t.Errorf("%s: started=%d err=%v", name, api.started, err)
		}
	}
	// An ordinary live start never carries injected outcomes.
	live := opts
	live.ResumeCanary = false
	live.Repository = "acme/canary"
	api = &fakeSFN{}
	if _, err := startWithAdmission(context.Background(), live, liveStartClients(api), outputs); err != nil || api.machine != outputs.StateMachineArn || strings.Contains(api.input, "product_outcome") {
		t.Fatalf("live start machine=%q err=%v input=%s", api.machine, err, api.input)
	}
}
