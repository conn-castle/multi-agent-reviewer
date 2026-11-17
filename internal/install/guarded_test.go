package install

import (
	"context"
	"errors"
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
func findReleaseParameter(parameters []types.Parameter) int {
	for i, p := range parameters {
		if aws.ToString(p.ParameterKey) == "ReleaseID" {
			return i
		}
	}
	panic("fixture missing ReleaseID")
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
