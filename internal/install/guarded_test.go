package install

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
)

type guardedNative struct {
	*updateCloud
	stacks   map[string]*types.Stack
	plans    map[string]*cloudformation.CreateChangeSetInput
	ids      map[string]string
	pages    map[string][][]types.Change
	executed []string
	complete map[string]bool
	noop     map[string]bool
}

func newGuardedNative() *guardedNative {
	base := newUpdateCloud()
	base.stack.Parameters[0] = releaseParameter(testOld)
	base.stack.Outputs = base.stack.Outputs[1:]
	assets := *base.stack
	assets.StackId = aws.String("assets")
	assets.StackName = aws.String("MarAssets")
	assets.Outputs = []types.Output{{OutputKey: aws.String("Bucket"), OutputValue: aws.String("bucket")}, {OutputKey: aws.String("RepositoryName"), OutputValue: aws.String("repo")}}
	assets.Parameters = []types.Parameter{releaseParameter(testOld)}
	assets.Outputs = append(assets.Outputs, types.Output{OutputKey: aws.String("ReleaseID"), OutputValue: aws.String(testOld)})
	app := *base.stack
	app.StackId = aws.String("app")
	app.Outputs = append(app.Outputs, types.Output{OutputKey: aws.String("ReleaseID"), OutputValue: aws.String(testOld)})
	app.Parameters = append(append([]types.Parameter(nil), app.Parameters...), types.Parameter{ParameterKey: aws.String("ArtifactsBucket"), ParameterValue: aws.String("bucket")}, types.Parameter{ParameterKey: aws.String("ImageRepositoryName"), ParameterValue: aws.String("repo")})
	return &guardedNative{updateCloud: base, stacks: map[string]*types.Stack{"assets": &assets, "app": &app}, plans: map[string]*cloudformation.CreateChangeSetInput{}, ids: map[string]string{}, pages: map[string][][]types.Change{}, complete: map[string]bool{}, noop: map[string]bool{}}
}
func (n *guardedNative) DescribeStacks(_ context.Context, in *cloudformation.DescribeStacksInput, _ ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error) {
	s := n.stacks[aws.ToString(in.StackName)]
	if s == nil {
		return nil, errors.New("missing exact stack")
	}
	return &cloudformation.DescribeStacksOutput{Stacks: []types.Stack{*s}}, nil
}
func (n *guardedNative) ListStackResources(context.Context, *cloudformation.ListStackResourcesInput, ...func(*cloudformation.Options)) (*cloudformation.ListStackResourcesOutput, error) {
	return &cloudformation.ListStackResourcesOutput{StackResourceSummaries: []types.StackResourceSummary{{LogicalResourceId: aws.String("History"), ResourceType: aws.String("AWS::DynamoDB::Table"), PhysicalResourceId: aws.String("same-history")}}}, nil
}
func (n *guardedNative) GetTemplate(context.Context, *cloudformation.GetTemplateInput, ...func(*cloudformation.Options)) (*cloudformation.GetTemplateOutput, error) {
	return &cloudformation.GetTemplateOutput{TemplateBody: aws.String(`{"Resources":{}}`)}, nil
}
func (n *guardedNative) CreateChangeSet(_ context.Context, in *cloudformation.CreateChangeSetInput, _ ...func(*cloudformation.Options)) (*cloudformation.CreateChangeSetOutput, error) {
	name := aws.ToString(in.ChangeSetName)
	n.plans[name] = in
	n.ids[name] = "immutable-" + name
	n.pages[name] = [][]types.Change{{resourceChange("Task", "AWS::ECS::TaskDefinition", types.ChangeActionModify, types.ReplacementTrue)}}
	return &cloudformation.CreateChangeSetOutput{Id: aws.String(n.ids[name])}, nil
}
func (n *guardedNative) DescribeChangeSet(_ context.Context, in *cloudformation.DescribeChangeSetInput, _ ...func(*cloudformation.Options)) (*cloudformation.DescribeChangeSetOutput, error) {
	name := aws.ToString(in.ChangeSetName)
	for key, id := range n.ids {
		if name == id {
			name = key
		}
	}
	plan := n.plans[name]
	if plan == nil {
		return nil, errors.New("native change set missing")
	}
	page := 0
	if aws.ToString(in.NextToken) != "" {
		page = 1
	}
	out := &cloudformation.DescribeChangeSetOutput{StackId: plan.StackName, ChangeSetId: aws.String(n.ids[name]), Tags: plan.Tags, Parameters: []types.Parameter{plan.Parameters[findReleaseParameter(plan.Parameters)]}, Status: types.ChangeSetStatusCreateComplete, ExecutionStatus: types.ExecutionStatusAvailable, Changes: n.pages[name][page]}
	if page == 0 && len(n.pages[name]) > 1 {
		out.NextToken = aws.String("next")
	}
	if n.noop[name] {
		out.Status = types.ChangeSetStatusFailed
		out.ExecutionStatus = types.ExecutionStatusUnavailable
		out.StatusReason = aws.String("The submitted information didn't contain changes.")
		out.Changes = nil
	}
	if n.complete[name] {
		out.ExecutionStatus = types.ExecutionStatusExecuteComplete
	}
	return out, nil
}
func (n *guardedNative) ExecuteChangeSet(_ context.Context, in *cloudformation.ExecuteChangeSetInput, _ ...func(*cloudformation.Options)) (*cloudformation.ExecuteChangeSetOutput, error) {
	for key, id := range n.ids {
		if aws.ToString(in.ChangeSetName) == id {
			n.executed = append(n.executed, key)
			n.complete[key] = true
			stack := n.stacks[aws.ToString(in.StackName)]
			stack.Tags = n.plans[key].Tags
			stack.Parameters = append([]types.Parameter(nil), stack.Parameters...)
			stack.Parameters[findReleaseParameter(stack.Parameters)] = n.plans[key].Parameters[findReleaseParameter(n.plans[key].Parameters)]
			stack.Outputs = append([]types.Output(nil), stack.Outputs...)
			for i, output := range stack.Outputs {
				if aws.ToString(output.OutputKey) == "ReleaseID" {
					stack.Outputs[i].OutputValue = stack.Parameters[findReleaseParameter(stack.Parameters)].ParameterValue
				}
			}
			stack.LastUpdatedTime = aws.Time(time.Unix(200+int64(len(n.executed)), 0))
			return &cloudformation.ExecuteChangeSetOutput{}, nil
		}
	}
	return nil, errors.New("execution did not use immutable ID")
}
func prepareFixturePlan(t *testing.T, n *guardedNative) GuardedPlan {
	t.Helper()
	assets, e := InspectIdentity(context.Background(), n, "assets")
	if e != nil {
		t.Fatal(e)
	}
	app, e := InspectIdentity(context.Background(), n, "app")
	if e != nil {
		t.Fatal(e)
	}
	p, e := PrepareGuarded(context.Background(), n, testBundle(), strings.Repeat("a", 64), assets, app, "https://independent-cache.test/assets", "https://independent-cache.test/app")
	if e != nil {
		t.Fatal(e)
	}
	return p
}
func TestGuardedPlanningReadsBothFullPlansBeforeEitherApply(t *testing.T) {
	ctx := context.Background()
	n := newGuardedNative()
	p := prepareFixturePlan(t, n)
	n.pages[p.AppChange] = append(n.pages[p.AppChange], []types.Change{resourceChange("History", "AWS::DynamoDB::Table", types.ChangeActionRemove, types.ReplacementFalse)})
	if ready, e := InspectGuarded(ctx, n, &p); e == nil || ready {
		t.Fatal("unsafe later-page app removal was accepted")
	}
	if len(n.executed) != 0 {
		t.Fatal("assets executed before complete application inspection")
	}
	if _, e := ExecuteGuarded(ctx, n, p, false); e == nil {
		t.Fatal("uninspected plan executed")
	}
}

func TestGuardedForwardFixAfterPartialAssetsApply(t *testing.T) {
	ctx := context.Background()
	n := newGuardedNative()
	old := prepareFixturePlan(t, n)
	if ready, err := InspectGuarded(ctx, n, &old); err != nil || !ready {
		t.Fatalf("inspect B: %v", err)
	}
	if _, err := ExecuteGuarded(ctx, n, old, false); err != nil {
		t.Fatal(err)
	}
	fix := testBundle()
	fix.Version = "v9.9.9"
	next, err := ReprepareGuarded(ctx, n, fix, old, strings.Repeat("c", 64), "https://cache.test/C-assets", "https://cache.test/C-app")
	if err != nil {
		t.Fatal(err)
	}
	if next.Assets.Release != old.Release || next.App.Release == old.Release || next.Release == old.Release {
		t.Fatal("forward plan did not bind current partial B and distinct C")
	}
	if _, err := ExecuteGuarded(ctx, n, next, false); err == nil || len(n.executed) != 1 {
		t.Fatal("C executed before both new plans were inspected")
	}
	if ready, err := InspectGuarded(ctx, n, &next); err != nil || !ready {
		t.Fatalf("inspect C: %v", err)
	}
	for _, app := range []bool{false, true} {
		if _, err := ExecuteGuarded(ctx, n, next, app); err != nil {
			t.Fatal(err)
		}
		if done, err := ExecuteGuarded(ctx, n, next, app); err != nil || !done {
			t.Fatalf("C completion: %v", err)
		}
	}
	assets, err := InspectIdentity(ctx, n, "assets")
	if err != nil {
		t.Fatal(err)
	}
	app, err := InspectIdentity(ctx, n, "app")
	if err != nil {
		t.Fatal(err)
	}
	if assets.Release != fix.ID() || app.Release != fix.ID() || !PreservesIdentity(old.Assets, assets) || !PreservesIdentity(old.App, app) {
		t.Fatal("C failed to preserve original protected stack identities")
	}
}
func TestGuardedExecutionRefusesSourceDriftAndChangedNativePlan(t *testing.T) {
	ctx := context.Background()
	n := newGuardedNative()
	p := prepareFixturePlan(t, n)
	ready, e := InspectGuarded(ctx, n, &p)
	if e != nil || !ready {
		t.Fatalf("inspect=%v %v", ready, e)
	}
	n.stacks["app"].LastUpdatedTime = aws.Time(time.Unix(999, 0))
	if _, e = ExecuteGuarded(ctx, n, p, false); e == nil || len(n.executed) != 0 {
		t.Fatal("application drift allowed assets to execute")
	}
	n = newGuardedNative()
	p = prepareFixturePlan(t, n)
	if _, e = InspectGuarded(ctx, n, &p); e != nil {
		t.Fatal(e)
	}
	n.ids[p.AssetsChange] = "replacement-native-id"
	if _, e = ExecuteGuarded(ctx, n, p, false); e == nil || len(n.executed) != 0 {
		t.Fatal("recreated change set was accepted under an old review")
	}
}
func TestGuardedPartialApplyResumesSameExactReleaseWithoutInterruption(t *testing.T) {
	ctx := context.Background()
	n := newGuardedNative()
	p := prepareFixturePlan(t, n)
	if _, e := InspectGuarded(ctx, n, &p); e != nil {
		t.Fatal(e)
	}
	if _, e := ExecuteGuarded(ctx, n, p, false); e != nil {
		t.Fatal(e)
	}
	if done, e := ExecuteGuarded(ctx, n, p, false); e != nil || !done {
		t.Fatalf("asset reconcile=%v %v", done, e)
	}
	if _, e := ExecuteGuarded(ctx, n, p, true); e != nil {
		t.Fatal(e)
	}
	if done, e := ExecuteGuarded(ctx, n, p, true); e != nil || !done {
		t.Fatalf("app reconcile=%v %v", done, e)
	}
	if len(n.executed) != 2 {
		t.Fatalf("partial resume started duplicate mutations or force-stopped work: executions=%v", n.executed)
	}
}

func TestGuardedPreparationRejectsStaleReviewBeforeCreatingPlans(t *testing.T) {
	n := newGuardedNative()
	ctx := context.Background()
	assets, e := InspectIdentity(ctx, n, "assets")
	if e != nil {
		t.Fatal(e)
	}
	app, e := InspectIdentity(ctx, n, "app")
	if e != nil {
		t.Fatal(e)
	}
	n.stacks["app"].LastUpdatedTime = aws.Time(time.Unix(999, 0))
	if _, e = PrepareGuarded(ctx, n, testBundle(), strings.Repeat("a", 64), assets, app, "https://cache.test/assets", "https://cache.test/app"); e == nil || len(n.plans) != 0 {
		t.Fatal("stale confirmation silently rebased onto current stacks")
	}
}

func TestGuardedUnchangedAssetsDoNotBlockApplicationUpdate(t *testing.T) {
	n := newGuardedNative()
	n.stacks["assets"].Parameters[0] = releaseParameter(testBundle().ID())
	for i, o := range n.stacks["assets"].Outputs {
		if aws.ToString(o.OutputKey) == "ReleaseID" {
			n.stacks["assets"].Outputs[i].OutputValue = aws.String(testBundle().ID())
		}
	}
	ctx := context.Background()
	assets, e := InspectIdentity(ctx, n, "assets")
	if e != nil {
		t.Fatal(e)
	}
	app, e := InspectIdentity(ctx, n, "app")
	if e != nil {
		t.Fatal(e)
	}
	p, e := PrepareGuarded(ctx, n, testBundle(), strings.Repeat("e", 64), assets, app, "https://cache/assets", "https://cache/app")
	if e != nil {
		t.Fatal(e)
	}
	n.noop[p.AssetsChange] = true
	ready, e := InspectGuarded(ctx, n, &p)
	if e != nil || !ready {
		t.Fatalf("unchanged assets planning: %v %v", ready, e)
	}
	if !p.AssetsNoop || p.ChangesHash == "" {
		t.Fatal("no-op/evidence missing")
	}
	if done, e := ExecuteGuarded(ctx, n, p, false); e != nil || !done {
		t.Fatalf("unchanged assets: %v %v", done, e)
	}
	if _, e := ExecuteGuarded(ctx, n, p, true); e != nil {
		t.Fatal(e)
	}
	if len(n.executed) != 1 || n.executed[0] != p.AppChange {
		t.Fatalf("wrong stack executions: %v", n.executed)
	}
}
func TestResumeReplansExactTargetAfterAutomaticRollbackAndBlocksUnsupportedState(t *testing.T) {
	n := newGuardedNative()
	ctx := context.Background()
	assets, _ := InspectIdentity(ctx, n, "assets")
	app, _ := InspectIdentity(ctx, n, "app")
	p, e := PrepareGuarded(ctx, n, testBundle(), strings.Repeat("e", 64), assets, app, "https://cache/assets", "https://cache/app")
	if e != nil {
		t.Fatal(e)
	}
	n.stacks["app"].StackStatus = types.StackStatusUpdateRollbackComplete
	n.stacks["app"].LastUpdatedTime = aws.Time(time.Now())
	resumed, e := ReprepareGuarded(ctx, n, testBundle(), p, strings.Repeat("f", 64), "https://pinned/assets?versionId=1", "https://pinned/app?versionId=2")
	if e != nil {
		t.Fatal(e)
	}
	if resumed.Release != p.Release || resumed.App.Revision == p.App.Revision || resumed.AppChange == p.AppChange {
		t.Fatal("resume reused consumed revision/change set or changed target")
	}
	if ready, e := InspectGuarded(ctx, n, &resumed); e != nil || !ready {
		t.Fatalf("resumed plan: %v %v", ready, e)
	}
	n.stacks["app"].StackStatus = types.StackStatusUpdateRollbackFailed
	_, e = ReprepareGuarded(ctx, n, testBundle(), p, strings.Repeat("a", 64), "https://pinned/assets?versionId=1", "https://pinned/app?versionId=2")
	var blocked *Error
	if !errors.As(e, &blocked) || blocked.Reason != "stack_recovery_required" || !strings.Contains(blocked.Message, "UPDATE_ROLLBACK_FAILED") {
		t.Fatalf("missing actionable native blocker: %v", e)
	}
	if len(n.executed) != 0 {
		t.Fatal("unsupported native state executed a stack")
	}
}

func TestReprepareRejectsChangedAcceptedBodyBeforeNativeCalls(t *testing.T) {
	n := newGuardedNative()
	old := prepareFixturePlan(t, n)
	if ready, err := InspectGuarded(context.Background(), n, &old); err != nil || !ready {
		t.Fatal(err)
	}
	for _, field := range []string{"role", "template", "hash"} {
		t.Run(field, func(t *testing.T) {
			changed := old
			switch field {
			case "role":
				changed.Role = "other-role"
			case "template":
				changed.AppTemplate += "/changed"
			case "hash":
				changed.Hash = ""
			}
			// A nil native API makes any read or create an immediate test failure.
			if _, err := ReprepareGuarded(context.Background(), nil, testBundle(), changed, strings.Repeat("b", 64), "https://pinned/assets", "https://pinned/app"); err == nil || !strings.Contains(err.Error(), "fingerprint mismatch") {
				t.Fatalf("altered accepted body: %v", err)
			}
		})
	}
}

func findReleaseParameter(parameters []types.Parameter) int {
	for i, p := range parameters {
		if aws.ToString(p.ParameterKey) == "ReleaseID" {
			return i
		}
	}
	panic("fixture missing ReleaseID")
}
