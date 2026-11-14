package install

import (
	"context"
	"errors"
	"fmt"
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
	stackErr error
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
	if n.stackErr != nil {
		return nil, n.stackErr
	}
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
			stack.ChangeSetId = aws.String(id)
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

func TestGuardedExecutionWaitsForNativeStackCompletion(t *testing.T) {
	status := types.StackStatusUpdateCompleteCleanupInProgress
	ctx := context.Background()
	n := newGuardedNative()
	p := prepareFixturePlan(t, n)
	if ready, err := InspectGuarded(ctx, n, &p); err != nil || !ready {
		t.Fatalf("inspect: ready=%v err=%v", ready, err)
	}
	for i, application := range []bool{false, true} {
		id := "assets"
		if application {
			id = "app"
		}
		// Busy stacks are still errors before execution of the saved plan.
		n.stacks[id].StackStatus = status
		var busy *Error
		if done, err := ExecuteGuarded(ctx, n, p, application); done || !errors.As(err, &busy) || busy.Reason != "stack_busy" {
			t.Fatalf("%s pre-execution: done=%v err=%v", id, done, err)
		}
		if len(n.executed) != i {
			t.Fatal("busy stack executed")
		}
		n.stacks[id].StackStatus = types.StackStatusUpdateComplete
		if done, err := ExecuteGuarded(ctx, n, p, application); err != nil || done {
			t.Fatalf("%s start: done=%v err=%v", id, done, err)
		}
		// The exact change set is EXECUTE_COMPLETE before stack cleanup ends.
		n.stacks[id].StackStatus = status
		for poll := 0; poll < 2; poll++ {
			if done, err := ExecuteGuarded(ctx, n, p, application); err != nil || done {
				t.Fatalf("%s pending: done=%v err=%v", id, done, err)
			}
		}
		n.stacks[id].StackStatus = types.StackStatusUpdateComplete
		if done, err := ExecuteGuarded(ctx, n, p, application); err != nil || !done {
			t.Fatalf("%s completion: done=%v err=%v", id, done, err)
		}
		if len(n.executed) != i+1 {
			t.Fatalf("duplicate native execution: %v", n.executed)
		}
	}
}

// Each read advances the native stack through the observed forward transition.
// Change-set execution is already complete; stack completion is independent.
type transitioningGuarded struct {
	GuardedAPI
	id               string
	statuses         []types.StackStatus
	reads            int
	sourceParameters []types.Parameter
}

func (n *transitioningGuarded) DescribeStacks(ctx context.Context, in *cloudformation.DescribeStacksInput, opts ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error) {
	out, err := n.GuardedAPI.DescribeStacks(ctx, in, opts...)
	if err == nil && aws.ToString(in.StackName) == n.id {
		if n.reads < len(n.statuses) {
			out.Stacks[0].StackStatus = n.statuses[n.reads]
			if out.Stacks[0].StackStatus == types.StackStatusUpdateInProgress {
				out.Stacks[0].Parameters = n.sourceParameters
			}
		}
		n.reads++
	}
	return out, err
}

func TestGuardedExecutionContinuesThroughNativeUpdateTransition(t *testing.T) {
	for _, application := range []bool{false, true} {
		t.Run(fmt.Sprintf("app=%t", application), func(t *testing.T) {
			ctx := context.Background()
			n := newGuardedNative()
			p := prepareFixturePlan(t, n)
			if ready, err := InspectGuarded(ctx, n, &p); err != nil || !ready {
				t.Fatalf("inspect: ready=%v err=%v", ready, err)
			}
			if application {
				if _, err := ExecuteGuarded(ctx, n, p, false); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := ExecuteGuarded(ctx, n, p, application); err != nil {
				t.Fatal(err)
			}
			id := "assets"
			if application {
				id = "app"
			}
			identity := p.Assets
			if application {
				identity = p.App
			}
			api := &transitioningGuarded{GuardedAPI: n, id: id, sourceParameters: identity.Parameters, statuses: []types.StackStatus{
				types.StackStatusUpdateInProgress,
				types.StackStatusUpdateCompleteCleanupInProgress,
				types.StackStatusUpdateComplete,
			}}
			executions := len(n.executed)
			for poll := 0; poll < 3; poll++ {
				done, err := ExecuteGuarded(ctx, api, p, application)
				if err != nil || done != (poll == 2) {
					t.Fatalf("poll %d: done=%v err=%v", poll, done, err)
				}
			}
			if len(n.executed) != executions {
				t.Fatalf("same plan executed again: %v", n.executed)
			}
		})
	}
}

// Native probe boundary-assets-0000/0001 (2026-11-14) observed a successful
// ExecuteChangeSet followed by AVAILABLE/CREATE_COMPLETE while the exact stack
// already had the accepted ChangeSetId, target ReleaseID and UPDATE_IN_PROGRESS.
func TestGuardedExecutionReconcilesStaleAvailableAfterNativeStart(t *testing.T) {
	for _, application := range []bool{false, true} {
		for _, terminalExecution := range []types.ExecutionStatus{types.ExecutionStatusAvailable, types.ExecutionStatusExecuteComplete} {
			t.Run(fmt.Sprintf("app=%t/terminal=%s", application, terminalExecution), func(t *testing.T) {
				ctx := context.Background()
				n := newGuardedNative()
				p := prepareFixturePlan(t, n)
				if ready, err := InspectGuarded(ctx, n, &p); err != nil || !ready {
					t.Fatalf("inspect: ready=%v err=%v", ready, err)
				}
				if application {
					if _, err := ExecuteGuarded(ctx, n, p, false); err != nil {
						t.Fatal(err)
					}
				}
				id, name, nativeID := "assets", p.AssetsChange, p.AssetsChangeID
				identity := p.Assets
				if application {
					id, name, nativeID = "app", p.AppChange, p.AppChangeID
					identity = p.App
				}
				// Poll 0: AVAILABLE and a stable source stack permit exactly one execution.
				if done, err := ExecuteGuarded(ctx, n, p, application); err != nil || done {
					t.Fatalf("start: done=%v err=%v", done, err)
				}
				if aws.ToString(n.stacks[id].ChangeSetId) != nativeID || releaseID(n.stacks[id]) != p.Release {
					t.Fatal("fixture did not apply accepted immutable ID and target release")
				}
				targetParameters := n.stacks[id].Parameters
				// Keep the change-set field stale independently of stack progression.
				execution := types.ExecutionStatusAvailable
				api := alteredGuarded{GuardedAPI: n, alter: func(_ *cloudformation.DescribeChangeSetInput, out *cloudformation.DescribeChangeSetOutput) {
					out.ExecutionStatus = execution
				}}
				for poll, status := range []types.StackStatus{
					types.StackStatusUpdateInProgress,
					types.StackStatusUpdateCompleteCleanupInProgress,
					types.StackStatusUpdateCompleteCleanupInProgress,
					types.StackStatusUpdateCompleteCleanupInProgress,
					types.StackStatusUpdateComplete,
					types.StackStatusUpdateComplete,
				} {
					if terminalExecution == types.ExecutionStatusExecuteComplete {
						if poll == 2 {
							execution = types.ExecutionStatusExecuteInProgress
						} else if poll >= 3 {
							execution = terminalExecution
						}
					}
					n.stacks[id].StackStatus = status
					n.stacks[id].Parameters = targetParameters
					if poll == 1 {
						// A forward native stack may still expose source parameters.
						n.stacks[id].Parameters = identity.Parameters
					}
					if done, err := ExecuteGuarded(ctx, api, p, application); err != nil || done != (poll >= 4) {
						t.Fatalf("poll %d (%s/%s): done=%v err=%v", poll+1, execution, status, done, err)
					}
					count := 0
					for _, executed := range n.executed {
						if executed == name {
							count++
						}
					}
					if count != 1 {
						t.Fatalf("expected one execution of accepted plan, got %d: %v", count, n.executed)
					}
				}
				// Even an owned terminal native operation must retain protected outputs.
				n.stacks[id].Outputs[0].OutputValue = aws.String("changed-protected-binding")
				if done, err := ExecuteGuarded(ctx, api, p, application); done || err == nil {
					t.Fatalf("terminal binding drift accepted: done=%v err=%v", done, err)
				}
			})
		}
	}
}

func TestGuardedPendingExecutionRejectsPlanDrift(t *testing.T) {
	for _, complete := range []bool{false, true} {
		for _, status := range []types.StackStatus{types.StackStatusUpdateInProgress, types.StackStatusUpdateCompleteCleanupInProgress} {
			for _, defect := range []string{"tags", "release", "invalid release", "duplicate release", "missing change set", "foreign change set", "invalid creation"} {
				t.Run(fmt.Sprintf("complete=%t/%s/%s", complete, status, defect), func(t *testing.T) {
					ctx := context.Background()
					n := newGuardedNative()
					p := prepareFixturePlan(t, n)
					if ready, err := InspectGuarded(ctx, n, &p); err != nil || !ready {
						t.Fatalf("inspect: ready=%v err=%v", ready, err)
					}
					if _, err := ExecuteGuarded(ctx, n, p, false); err != nil {
						t.Fatal(err)
					}
					n.complete[p.AssetsChange] = complete
					stack := n.stacks["assets"]
					stack.StackStatus = status
					switch defect {
					case "tags":
						stack.Tags = append(append([]types.Tag(nil), stack.Tags...), types.Tag{Key: aws.String("foreign"), Value: aws.String("tag")})
					case "release":
						stack.Parameters = []types.Parameter{releaseParameter(testOther)}
					case "invalid release":
						stack.Parameters = nil
					case "duplicate release":
						stack.Parameters = append(append([]types.Parameter(nil), stack.Parameters...), releaseParameter(p.Release))
					case "foreign change set":
						stack.ChangeSetId = aws.String("foreign-change-set")
					case "missing change set":
						stack.ChangeSetId = nil
					}
					api := alteredGuarded{GuardedAPI: n, alter: func(_ *cloudformation.DescribeChangeSetInput, out *cloudformation.DescribeChangeSetOutput) {
						if defect == "invalid creation" {
							out.Status = types.ChangeSetStatusDeleteComplete
						}
					}}
					if done, err := ExecuteGuarded(ctx, api, p, false); done || err == nil {
						t.Fatalf("invalid pending stack accepted: done=%v err=%v", done, err)
					}
					if len(n.executed) != 1 {
						t.Fatalf("invalid stack reexecuted: %v", n.executed)
					}
				})
			}
		}
	}
}

func TestGuardedCompletedExecutionPreservesErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		alter  func(*guardedNative)
		reason string
	}{
		{"rollback failed", func(n *guardedNative) {
			n.stacks["assets"].StackStatus = types.StackStatusUpdateRollbackFailed
		}, "stack_failed_state"},
		{"replaced stack", func(n *guardedNative) {
			n.stacks["assets"].StackStatus = types.StackStatusUpdateCompleteCleanupInProgress
			n.stacks["assets"].StackId = aws.String("foreign-stack")
		}, "stack_identity_changed"},
		{"unowned terminal stack", func(n *guardedNative) { n.stacks["assets"].Tags = nil }, "stack_not_owned"},
		{"foreign cleanup change set", func(n *guardedNative) {
			n.stacks["assets"].StackStatus = types.StackStatusUpdateCompleteCleanupInProgress
			n.stacks["assets"].ChangeSetId = aws.String("foreign-change-set")
		}, "stack_busy"},
		{"empty cleanup change set", func(n *guardedNative) {
			n.stacks["assets"].StackStatus = types.StackStatusUpdateCompleteCleanupInProgress
			n.stacks["assets"].ChangeSetId = aws.String("")
		}, "stack_busy"},
		{"missing cleanup change set", func(n *guardedNative) {
			n.stacks["assets"].StackStatus = types.StackStatusUpdateCompleteCleanupInProgress
			n.stacks["assets"].ChangeSetId = nil
		}, "stack_busy"},
		{"other update in progress", func(n *guardedNative) {
			n.stacks["assets"].StackStatus = types.StackStatusUpdateInProgress
			n.stacks["assets"].ChangeSetId = aws.String("foreign-change-set")
		}, "stack_busy"},
		{"unowned update", func(n *guardedNative) {
			n.stacks["assets"].StackStatus = types.StackStatusUpdateInProgress
			n.stacks["assets"].Tags = nil
		}, "stack_not_owned"},
		{"unowned cleanup", func(n *guardedNative) {
			n.stacks["assets"].StackStatus = types.StackStatusUpdateCompleteCleanupInProgress
			n.stacks["assets"].Tags = nil
		}, "stack_not_owned"},
		{"rollback in progress", func(n *guardedNative) {
			n.stacks["assets"].StackStatus = types.StackStatusUpdateRollbackInProgress
		}, "stack_busy"},
		{"rollback cleanup", func(n *guardedNative) {
			n.stacks["assets"].StackStatus = types.StackStatusUpdateRollbackCompleteCleanupInProgress
		}, "stack_busy"},
		{"API error with busy text", func(n *guardedNative) {
			n.stackErr = errors.New("stack_busy: stack has an unresolved update")
		}, "stack_inspect_failed"},
	} {
		for _, complete := range []bool{false, true} {
			for _, afterCleanup := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/complete=%t/after-cleanup=%t", tc.name, complete, afterCleanup), func(t *testing.T) {
					ctx := context.Background()
					n := newGuardedNative()
					p := prepareFixturePlan(t, n)
					if ready, err := InspectGuarded(ctx, n, &p); err != nil || !ready {
						t.Fatalf("inspect: ready=%v err=%v", ready, err)
					}
					if _, err := ExecuteGuarded(ctx, n, p, false); err != nil {
						t.Fatal(err)
					}
					n.complete[p.AssetsChange] = complete
					if afterCleanup {
						n.stacks["assets"].StackStatus = types.StackStatusUpdateCompleteCleanupInProgress
						if done, err := ExecuteGuarded(ctx, n, p, false); done || err != nil {
							t.Fatalf("cleanup: done=%v err=%v", done, err)
						}
					}
					n.stacks["assets"].StackStatus = types.StackStatusUpdateComplete
					tc.alter(n)
					var failure *Error
					if done, err := ExecuteGuarded(ctx, n, p, false); done || !errors.As(err, &failure) || failure.Reason != tc.reason {
						t.Fatalf("unsafe completion: done=%v err=%v", done, err)
					}
					if len(n.executed) != 1 {
						t.Fatal("failed reconciliation executed another native mutation")
					}
				})
			}
		}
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

func TestExistingSecretUpdatesPreserveCredentials(t *testing.T) {
	property := func(name string) types.ResourceChangeDetail {
		return types.ResourceChangeDetail{
			Target:     &types.ResourceTargetDefinition{Attribute: types.ResourceAttributeProperties, Name: aws.String(name), RequiresRecreation: types.RequiresRecreationNever},
			Evaluation: types.EvaluationTypeStatic, ChangeSource: types.ChangeSourceDirectModification,
		}
	}
	generated := property("GenerateSecretString")
	generated.Evaluation = types.EvaluationTypeDynamic
	generated.Target.Path = aws.String("/Properties/GenerateSecretString/PasswordLength")
	for _, tc := range []struct {
		name    string
		action  types.ChangeAction
		scope   []types.ResourceAttribute
		details []types.ResourceChangeDetail
		allowed bool
	}{
		{name: "explicit value", details: []types.ResourceChangeDetail{property("SecretString")}},
		{name: "generated value dependency", details: []types.ResourceChangeDetail{generated}},
		{name: "metadata alongside credential change", details: []types.ResourceChangeDetail{property("Description"), property("SecretString")}},
		{name: "properties without details", scope: []types.ResourceAttribute{types.ResourceAttributeProperties}},
		{name: "missing target", details: []types.ResourceChangeDetail{{}}},
		{name: "unnamed property", details: []types.ResourceChangeDetail{property("")}},
		{name: "unexplained properties scope", scope: []types.ResourceAttribute{types.ResourceAttributeProperties}, details: []types.ResourceChangeDetail{{Target: &types.ResourceTargetDefinition{Attribute: types.ResourceAttributeTags}}}},
		{name: "no scope or details"},
		{name: "tags scope", scope: []types.ResourceAttribute{types.ResourceAttributeTags}, allowed: true},
		{name: "description tags and policies", scope: []types.ResourceAttribute{types.ResourceAttributeProperties, types.ResourceAttributeTags, types.ResourceAttributeDeletionPolicy, types.ResourceAttributeUpdateReplacePolicy}, details: []types.ResourceChangeDetail{
			property("Description"),
			{Target: &types.ResourceTargetDefinition{Attribute: types.ResourceAttributeTags}},
			{Target: &types.ResourceTargetDefinition{Attribute: types.ResourceAttributeDeletionPolicy}},
			{Target: &types.ResourceTargetDefinition{Attribute: types.ResourceAttributeUpdateReplacePolicy}},
		}, allowed: true},
		{name: "initial explicit value", action: types.ChangeActionAdd, details: []types.ResourceChangeDetail{property("SecretString")}, allowed: true},
		{name: "initial generated value", action: types.ChangeActionAdd, details: []types.ResourceChangeDetail{generated}, allowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			action := tc.action
			if action == "" {
				action = types.ChangeActionModify
			}
			change := resourceChange("Credentials", "AWS::SecretsManager::Secret", action, types.ReplacementFalse)
			change.ResourceChange.Scope = tc.scope
			change.ResourceChange.Details = tc.details
			t.Run("bootstrap completion", func(t *testing.T) {
				f := newUpdateCloud()
				// Keep the secret on a later page to exercise complete plan admission.
				f.pages = append(f.pages, []types.Change{change})
				_, err := ensureStack(context.Background(), f.bootstrap(), updateInput(), testNew, true)
				if tc.allowed {
					if err != nil || f.executions != 1 || f.deletes != 0 {
						t.Fatalf("safe secret update refused: err=%v execute=%d delete=%d", err, f.executions, f.deletes)
					}
					return
				}
				var typed *Error
				if !errors.As(err, &typed) || typed.Reason != "change_set_unsafe" || f.executions != 0 || f.deletes != 1 {
					t.Fatalf("unsafe secret update not refused and cleared: err=%v execute=%d delete=%d", err, f.executions, f.deletes)
				}
			})
			t.Run("guarded update", func(t *testing.T) {
				n := newGuardedNative()
				p := prepareFixturePlan(t, n)
				n.pages[p.AppChange] = append(n.pages[p.AppChange], []types.Change{change})
				ready, err := InspectGuarded(context.Background(), n, &p)
				if tc.allowed {
					if err != nil || !ready {
						t.Fatalf("safe secret update refused: ready=%v err=%v", ready, err)
					}
					for _, app := range []bool{false, true} {
						if _, err := ExecuteGuarded(context.Background(), n, p, app); err != nil {
							t.Fatal(err)
						}
					}
					if len(n.executed) != 2 {
						t.Fatalf("safe update did not execute both stacks: %v", n.executed)
					}
					return
				}
				var typed *Error
				if ready || !errors.As(err, &typed) || typed.Reason != "change_set_unsafe" {
					t.Fatalf("unsafe secret update accepted: ready=%v err=%v", ready, err)
				}
				if _, err := ExecuteGuarded(context.Background(), n, p, false); err == nil || len(n.executed) != 0 {
					t.Fatalf("unsafe app plan allowed execution: err=%v executed=%v", err, n.executed)
				}
			})
		})
	}
}

func TestGuardedUpdatesRefuseIndirectSecretWriters(t *testing.T) {
	for _, kind := range []string{"AWS::SecretsManager::SecretTargetAttachment", "AWS::SecretsManager::RotationSchedule"} {
		for _, action := range []types.ChangeAction{types.ChangeActionAdd, types.ChangeActionModify, types.ChangeActionRemove} {
			t.Run(kind+"/"+string(action), func(t *testing.T) {
				n := newGuardedNative()
				p := prepareFixturePlan(t, n)
				// A simultaneous Secret Add does not prove this writer targets it.
				n.pages[p.AppChange] = append(n.pages[p.AppChange], []types.Change{
					resourceChange("UnrelatedNewSecret", "AWS::SecretsManager::Secret", types.ChangeActionAdd, ""),
					resourceChange("Writer", kind, action, types.ReplacementFalse),
				})
				ready, err := InspectGuarded(context.Background(), n, &p)
				var typed *Error
				if ready || !errors.As(err, &typed) || typed.Reason != "change_set_unsafe" {
					t.Fatalf("writer admitted: ready=%v err=%v", ready, err)
				}
				if _, err := ExecuteGuarded(context.Background(), n, p, false); err == nil || len(n.executed) != 0 {
					t.Fatalf("unsafe later-page writer allowed execution: err=%v executed=%v", err, n.executed)
				}
			})
		}
	}
}

func TestBootstrapCompletionProvisionsNewSecretsAndWritersOnlyWithExactInventory(t *testing.T) {
	for _, kind := range []string{"AWS::SecretsManager::SecretTargetAttachment", "AWS::SecretsManager::RotationSchedule"} {
		for _, scenario := range []string{"fresh", "existing secret in inventory", "foreign release", "completed installation", "modify writer", "credential change"} {
			t.Run(kind+"/"+scenario, func(t *testing.T) {
				f := newUpdateCloud()
				writer := resourceChange("NewWriter", kind, types.ChangeActionAdd, "")
				f.pages = append(f.pages, []types.Change{
					resourceChange("NewDatabase", "AWS::RDS::DBCluster", types.ChangeActionAdd, ""),
					resourceChange("NewSecret", "AWS::SecretsManager::Secret", types.ChangeActionAdd, ""), writer,
				})
				setup := f.bootstrap()
				inventoryChecks := 0
				f.inventory = func(context.Context) error { inventoryChecks++; return nil }
				switch scenario {
				case "existing secret in inventory":
					resources := setup.resources.(*bootstrapResources)
					resources.resources = append(resources.resources, types.StackResourceSummary{LogicalResourceId: aws.String("ExistingSecret"), ResourceType: aws.String("AWS::SecretsManager::Secret")})
				case "foreign release":
					f.stack.Parameters[0] = releaseParameter(testOther)
				case "completed installation":
					f.stack.Outputs = f.stack.Outputs[1:]
				case "modify writer":
					writer.ResourceChange.Action = types.ChangeActionModify
					writer.ResourceChange.Replacement = types.ReplacementFalse
				case "credential change":
					change := resourceChange("ExistingSecret", "AWS::SecretsManager::Secret", types.ChangeActionModify, types.ReplacementFalse)
					change.ResourceChange.Details = []types.ResourceChangeDetail{{Target: &types.ResourceTargetDefinition{Attribute: types.ResourceAttributeProperties, Name: aws.String("SecretString")}}}
					f.pages[1] = append(f.pages[1], change)
				}
				_, err := ensureStack(context.Background(), setup, updateInput(), testNew, true)
				if scenario == "fresh" && kind == "AWS::SecretsManager::SecretTargetAttachment" {
					if err != nil || f.executions != 1 || f.deletes != 0 || inventoryChecks != 1 || isBootstrap(f.stack) {
						t.Fatalf("initial provisioning failed or bypassed inventory: err=%v execute=%d delete=%d inventory=%d", err, f.executions, f.deletes, inventoryChecks)
					}
					return
				}
				if scenario == "completed installation" {
					if err != nil || f.executions != 0 || f.plan != nil {
						t.Fatalf("completed same-release installation was mutated: err=%v execute=%d", err, f.executions)
					}
					return
				}
				if err == nil || f.executions != 0 {
					t.Fatalf("unsafe setup executed: err=%v execute=%d", err, f.executions)
				}
				if scenario == "fresh" && kind == "AWS::SecretsManager::RotationSchedule" {
					var typed *Error
					if !errors.As(err, &typed) || typed.Reason != "change_set_unsafe" {
						t.Fatalf("rotation was not refused by writer admission: %v", err)
					}
				}
				// Foreign-release stacks are refused before planning.
				if scenario != "foreign release" && f.deletes != 1 {
					t.Fatalf("rejected executable setup plan retained: deletes=%d err=%v", f.deletes, err)
				}
			})
		}
	}
}
