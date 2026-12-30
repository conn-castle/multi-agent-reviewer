package install

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
)

var testNew = strings.Repeat("a", 64)
var testOld = strings.Repeat("c", 64)
var testOther = strings.Repeat("d", 64)

type updateCloud struct {
	fakeCFN
	plan                             *cloudformation.CreateChangeSetInput
	pages                            [][]types.Change
	executions                       int
	createErr, executeErr, deleteErr error
	rollback, stale, pending         bool
	staleAfterInventory              bool
	planStatus                       types.ChangeSetStatus
	executionStatus                  types.ExecutionStatus
	reason                           string
	deletes                          int
	afterExecute                     []types.Stack
	inspectStack                     func(context.Context) error
	inventory                        func(context.Context) error
	inspectCleanup                   func(context.Context)
	pageErr                          error
}

func (f *updateCloud) DescribeStacks(ctx context.Context, in *cloudformation.DescribeStacksInput, opts ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error) {
	if f.plan != nil && f.executions == 0 && f.inspectStack != nil {
		if err := f.inspectStack(ctx); err != nil {
			return nil, err
		}
	}
	if f.executions > 0 && len(f.afterExecute) > 0 {
		next := f.afterExecute[0]
		f.afterExecute = f.afterExecute[1:]
		f.stack = &next
	}
	return f.fakeCFN.DescribeStacks(ctx, in, opts...)
}

func (f *updateCloud) DeleteChangeSet(ctx context.Context, in *cloudformation.DeleteChangeSetInput, _ ...func(*cloudformation.Options)) (*cloudformation.DeleteChangeSetOutput, error) {
	if f.inspectCleanup != nil {
		f.inspectCleanup(ctx)
	}
	if aws.ToString(in.ChangeSetName) != "plan-identity" || f.executions != 0 {
		return nil, errors.New("wrong plan deletion")
	}
	f.deletes++
	if f.deleteErr != nil {
		return nil, f.deleteErr
	}
	f.planStatus = ""
	f.executionStatus = ""
	f.createErr = nil
	return &cloudformation.DeleteChangeSetOutput{}, nil
}

func newUpdateCloud() *updateCloud {
	return &updateCloud{fakeCFN: fakeCFN{stack: &types.Stack{
		StackName: aws.String("MultiAgentReviewer"), StackId: aws.String("stack-identity"),
		StackStatus: types.StackStatusUpdateComplete, LastUpdatedTime: aws.Time(time.Unix(100, 0)),
		Tags:       []types.Tag{{Key: aws.String("mar:managed-by"), Value: aws.String("mar")}, {Key: aws.String("mar:qualification"), Value: aws.String("retained-qualification")}, {Key: aws.String("customer"), Value: aws.String("retained")}},
		Parameters: []types.Parameter{releaseParameter(testNew), {ParameterKey: aws.String("GitHubAppId"), ParameterValue: aws.String("123")}, {ParameterKey: aws.String("GitHubInstallationId"), ParameterValue: aws.String("456")}, {ParameterKey: aws.String("ClaudeDigest"), ParameterValue: aws.String("old-digest")}},
		Outputs:    []types.Output{{OutputKey: aws.String("InstallPhase"), OutputValue: aws.String("bootstrap")}, {OutputKey: aws.String("ManagementUrl"), OutputValue: aws.String("https://unchanged.example")}},
	}}, pages: [][]types.Change{{resourceChange("Task", "AWS::ECS::TaskDefinition", types.ChangeActionModify, types.ReplacementTrue)}}}
}

func resourceChange(id, kind string, action types.ChangeAction, replacement types.Replacement) types.Change {
	return types.Change{ResourceChange: &types.ResourceChange{LogicalResourceId: aws.String(id), ResourceType: aws.String(kind), Action: action, Replacement: replacement}}
}

func (f *updateCloud) CreateChangeSet(_ context.Context, in *cloudformation.CreateChangeSetInput, _ ...func(*cloudformation.Options)) (*cloudformation.CreateChangeSetOutput, error) {
	f.plan = in
	return &cloudformation.CreateChangeSetOutput{Id: aws.String("plan-identity")}, f.createErr
}

func (f *updateCloud) DescribeChangeSet(_ context.Context, in *cloudformation.DescribeChangeSetInput, _ ...func(*cloudformation.Options)) (*cloudformation.DescribeChangeSetOutput, error) {
	page := 0
	if in.NextToken != nil {
		if f.pageErr != nil {
			return nil, f.pageErr
		}
		page = 1
	}
	result := &cloudformation.DescribeChangeSetOutput{ChangeSetId: aws.String("plan-identity"), StackId: f.stack.StackId, Tags: f.plan.Tags, Parameters: f.plan.Parameters, Status: types.ChangeSetStatusCreateComplete, ExecutionStatus: types.ExecutionStatusAvailable, Changes: f.pages[page]}
	if page == 0 && len(f.pages) > 1 {
		result.NextToken = aws.String("next")
	}
	if f.pending {
		result.Status = types.ChangeSetStatusCreateInProgress
	}
	if f.planStatus != "" {
		result.Status = f.planStatus
		result.StatusReason = aws.String(f.reason)
	}
	if f.executionStatus != "" {
		result.ExecutionStatus = f.executionStatus
	}
	if f.stale {
		f.stack.LastUpdatedTime = aws.Time(time.Unix(200, 0))
	}
	return result, nil
}

func (f *updateCloud) ExecuteChangeSet(_ context.Context, in *cloudformation.ExecuteChangeSetInput, _ ...func(*cloudformation.Options)) (*cloudformation.ExecuteChangeSetOutput, error) {
	f.executions++
	if aws.ToBool(in.DisableRollback) || aws.ToString(in.ClientRequestToken) == "" || aws.ToString(in.ChangeSetName) != "plan-identity" {
		return nil, errors.New("unsafe execute request")
	}
	if f.rollback {
		f.stack.StackStatus = types.StackStatusUpdateRollbackComplete
		return &cloudformation.ExecuteChangeSetOutput{}, nil
	}
	if f.executeErr != nil {
		return nil, f.executeErr
	}
	f.stack.Tags = f.plan.Tags
	f.stack.Parameters = append([]types.Parameter(nil), f.stack.Parameters...)
	f.stack.Parameters[findReleaseParameter(f.stack.Parameters)] = releaseParameter(testNew)
	f.stack.Outputs = f.stack.Outputs[1:]
	f.stack.LastUpdatedTime = aws.Time(time.Unix(200, 0))
	f.stack.StackStatus = types.StackStatusUpdateComplete
	return &cloudformation.ExecuteChangeSetOutput{}, nil
}

func updateInput() *cloudformation.CreateStackInput {
	return &cloudformation.CreateStackInput{StackName: aws.String("MultiAgentReviewer"), TemplateBody: aws.String(`{"Resources":{}}`), Parameters: []types.Parameter{{ParameterKey: aws.String("ClaudeDigest"), ParameterValue: aws.String("new-digest")}}, Capabilities: []types.Capability{types.CapabilityCapabilityIam}}
}

func TestBootstrapCompletionPreservesConfigurationAndRepeatsWithoutMutation(t *testing.T) {
	f := newUpdateCloud()
	outputs, err := ensureStack(context.Background(), f.bootstrap(), updateInput(), testNew, true)
	if err != nil || outputs["ManagementUrl"] != "https://unchanged.example" {
		t.Fatalf("update: %v %v", outputs, err)
	}
	if f.executions != 1 || f.creates != 0 || releaseID(f.stack) != testNew {
		t.Fatal("update recreated stack or did not advance release")
	}
	if f.plan.ChangeSetType != types.ChangeSetTypeUpdate {
		t.Fatal("not an UPDATE change set")
	}
	for _, p := range f.plan.Parameters {
		switch aws.ToString(p.ParameterKey) {
		case "GitHubAppId", "GitHubInstallationId":
			if !aws.ToBool(p.UsePreviousValue) || p.ParameterValue != nil {
				t.Fatal("configuration was reset or copied instead of preserved")
			}
		case "ClaudeDigest":
			if aws.ToString(p.ParameterValue) != "new-digest" {
				t.Fatal("release image not updated")
			}
		}
	}
	if len(f.plan.Parameters) != 4 || len(f.plan.Tags) != 3 || aws.ToString(f.plan.Tags[2].Value) != "retained" {
		t.Fatal("existing parameters/tags lost")
	}
	if _, err = ensureStack(context.Background(), f.bootstrap(), updateInput(), testNew, true); err != nil || f.executions != 1 {
		t.Fatalf("repeat: %v", err)
	}
}

func TestUpdateRejectsUnsafePlansIncludingLaterPages(t *testing.T) {
	for _, bad := range []types.Change{
		resourceChange("Queue", "AWS::SQS::Queue", types.ChangeActionModify, types.ReplacementTrue),
		resourceChange("Queue", "AWS::SQS::Queue", types.ChangeActionModify, types.ReplacementConditional),
		resourceChange("Queue", "AWS::SQS::Queue", types.ChangeActionRemove, types.ReplacementFalse),
		resourceChange("History", "AWS::RDS::DBCluster", types.ChangeActionRemove, types.ReplacementFalse),
		resourceChange("Credentials", "AWS::EFS::FileSystem", types.ChangeActionModify, types.ReplacementTrue),
		resourceChange("Access", "AWS::DynamoDB::Table", types.ChangeActionModify, types.ReplacementConditional),
		resourceChange("OAuth", "AWS::SSM::Parameter", types.ChangeActionModify, ""),
		resourceChange("URL", "AWS::Lambda::Url", types.ChangeActionModify, types.ReplacementTrue),
		resourceChange("Workflow", "AWS::StepFunctions::StateMachine", types.ChangeActionModify, types.ReplacementConditional),
		resourceChange("Unknown", "AWS::ECS::TaskDefinition", types.ChangeActionDynamic, ""),
		resourceChange("Nested", "AWS::CloudFormation::Stack", types.ChangeActionAdd, ""),
		{},
	} {
		f := newUpdateCloud()
		f.pages = append(f.pages, []types.Change{bad})
		if _, err := ensureStack(context.Background(), f.bootstrap(), updateInput(), testNew, true); err == nil || f.executions != 0 || releaseID(f.stack) != testNew {
			t.Fatalf("unsafe update executed: %+v, err=%v", bad, err)
		}
		if f.deletes != 1 {
			t.Fatal("rejected executable plan was left behind")
		}
	}
}

func TestMaintenanceConcurrencyChangesAreRefusedAndTheirPlansDeleted(t *testing.T) {
	for _, id := range []string{"Webhook1234ABCD", "Management1234ABCD"} {
		for _, property := range []string{"ReservedConcurrentExecutions", "Code"} {
			t.Run(id+"/"+property, func(t *testing.T) {
				f := newUpdateCloud()
				change := resourceChange(id, "AWS::Lambda::Function", types.ChangeActionModify, types.ReplacementFalse)
				change.ResourceChange.Details = []types.ResourceChangeDetail{{Target: &types.ResourceTargetDefinition{Attribute: types.ResourceAttributeProperties, Name: aws.String(property)}}}
				f.pages = [][]types.Change{{change}}
				_, err := ensureStack(context.Background(), f.bootstrap(), updateInput(), testNew, true)
				if property == "ReservedConcurrentExecutions" {
					var typed *Error
					if !errors.As(err, &typed) || typed.Reason != "change_set_unsafe" || f.executions != 0 || f.deletes != 1 {
						t.Fatalf("maintenance pause was not protected: %v execute=%d delete=%d", err, f.executions, f.deletes)
					}
				} else if err != nil || f.executions != 1 || f.deletes != 0 {
					t.Fatalf("ordinary code update was blocked: %v", err)
				}
			})
		}
	}
}

func TestRejectedPlanDeletionFailureRemainsActionable(t *testing.T) {
	f := newUpdateCloud()
	f.pages = [][]types.Change{{resourceChange("History", "AWS::RDS::DBCluster", types.ChangeActionRemove, types.ReplacementFalse)}}
	f.deleteErr = errors.New("private service response")
	_, err := ensureStack(context.Background(), f.bootstrap(), updateInput(), testNew, true)
	var typed *Error
	if !errors.As(err, &typed) || typed.Reason != "change_set_cleanup_failed" || typed.StackID != "stack-identity" || typed.ChangeSet == "" || !strings.Contains(err.Error(), "do not execute") || strings.Contains(err.Error(), "private service response") || f.executions != 0 {
		t.Fatalf("unsafe cleanup outcome: %v", err)
	}
}

func TestUpdateRollbackAndUncertainStartAreNotSuccess(t *testing.T) {
	for _, scenario := range []string{"rollback", "execute error", "stale", "stale after inventory"} {
		t.Run(scenario, func(t *testing.T) {
			f := newUpdateCloud()
			switch scenario {
			case "rollback":
				f.rollback = true
			case "execute error":
				f.executeErr = errors.New("lost response")
			case "stale":
				f.stale = true
			case "stale after inventory":
				f.staleAfterInventory = true
			}
			if _, err := ensureStack(context.Background(), f.bootstrap(), updateInput(), testNew, true); err == nil || releaseID(f.stack) != testNew {
				t.Fatalf("failed update reported success: %v", err)
			}
			if strings.HasPrefix(scenario, "stale") && (f.deletes != 1 || f.executions != 0) {
				t.Fatal("stale-stack refusal left an executable plan")
			}
		})
	}
}

func TestInterruptedUpdatePlanCanBeResumed(t *testing.T) {
	f := newUpdateCloud()
	f.pending = true
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ensureStack(ctx, f.bootstrap(), updateInput(), testNew, true); !errors.Is(err, context.Canceled) || f.executions != 0 {
		t.Fatalf("interrupted plan: %v", err)
	}
	firstName := aws.ToString(f.plan.ChangeSetName)
	f.pending = false
	f.createErr = &types.AlreadyExistsException{}
	if _, err := ensureStack(context.Background(), f.bootstrap(), updateInput(), testNew, true); err != nil || aws.ToString(f.plan.ChangeSetName) != firstName || f.executions != 1 {
		t.Fatalf("resume: %v", err)
	}
}

func TestActiveUpdateMustBelongToRequestedRelease(t *testing.T) {
	f := newUpdateCloud()
	f.stack.StackStatus = types.StackStatusUpdateInProgress
	f.stack.ChangeSetId = aws.String("plan-identity")
	f.plan = &cloudformation.CreateChangeSetInput{Tags: f.stack.Tags, Parameters: []types.Parameter{releaseParameter(testNew)}}
	if err := checkPendingUpdate(context.Background(), f, f.stack, testOther); err == nil {
		t.Fatal("conflicting update accepted")
	}
	if err := checkPendingUpdate(context.Background(), f, f.stack, testNew); err != nil {
		t.Fatal(err)
	}
}

func TestExistingApplicationCannotBeRedirectedToNewStorage(t *testing.T) {
	app := &types.Stack{Parameters: []types.Parameter{{ParameterKey: aws.String("ArtifactsBucket"), ParameterValue: aws.String("original")}, {ParameterKey: aws.String("ImageRepositoryName"), ParameterValue: aws.String("images")}}}
	assets := &types.Stack{Outputs: []types.Output{{OutputKey: aws.String("Bucket"), OutputValue: aws.String("original")}, {OutputKey: aws.String("RepositoryName"), OutputValue: aws.String("images")}}}
	if err := checkAssetBindings(assets, app); err != nil {
		t.Fatal(err)
	}
	parameters, err := applicationStorageParameters(app, map[string]string{"Bucket": "original", "RepositoryName": "images"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, p := range parameters {
		got[aws.ToString(p.ParameterKey)] = aws.ToString(p.ParameterValue)
	}
	if got["ArtifactsBucket"] != "original" || got["ImageRepositoryName"] != "images" {
		t.Fatal("matching storage parameters must remain available for create or update")
	}
	if _, err = applicationStorageParameters(app, map[string]string{"Bucket": "newly-added-bucket", "RepositoryName": "images"}); err == nil {
		t.Fatal("post-assets output redirected app")
	}
	assets.Outputs[0].OutputValue = aws.String("replacement")
	if err := checkAssetBindings(assets, app); err == nil || !strings.Contains(err.Error(), "protect existing data") {
		t.Fatal("replacement storage accepted")
	}
	if err := checkAssetBindings(nil, app); err == nil {
		t.Fatal("missing assets accepted")
	}
}

func TestUpdateKeepsGitHubConfigWhenStorageParametersAreExplicit(t *testing.T) {
	previous := []types.Parameter{
		{ParameterKey: aws.String("GitHubAppId"), ParameterValue: aws.String("123")},
		{ParameterKey: aws.String("GitHubInstallationId"), ParameterValue: aws.String("456")},
		{ParameterKey: aws.String("ArtifactsBucket"), ParameterValue: aws.String("original")},
		{ParameterKey: aws.String("ImageRepositoryName"), ParameterValue: aws.String("images")},
	}
	storage, err := applicationStorageParameters(&types.Stack{Parameters: previous}, map[string]string{"Bucket": "original", "RepositoryName": "images"})
	if err != nil {
		t.Fatal(err)
	}
	got := updateParameters(previous, append(storage, types.Parameter{ParameterKey: aws.String("ClaudeDigest"), ParameterValue: aws.String("new-digest")}))
	values := map[string]types.Parameter{}
	for _, p := range got {
		values[aws.ToString(p.ParameterKey)] = p
	}
	if !aws.ToBool(values["GitHubAppId"].UsePreviousValue) || !aws.ToBool(values["GitHubInstallationId"].UsePreviousValue) {
		t.Fatal("configuration was reset")
	}
	if aws.ToString(values["ArtifactsBucket"].ParameterValue) != "original" || aws.ToString(values["ImageRepositoryName"].ParameterValue) != "images" || aws.ToBool(values["ArtifactsBucket"].UsePreviousValue) {
		t.Fatal("validated storage parameters were not submitted")
	}
	if aws.ToString(values["ClaudeDigest"].ParameterValue) != "new-digest" {
		t.Fatal("release image not updated")
	}
}

func TestFailedPlanIsClearedAndNextInvocationCanRetry(t *testing.T) {
	for _, reason := range []string{"transient validation failure", "The submitted information didn't contain changes."} {
		f := newUpdateCloud()
		f.planStatus = types.ChangeSetStatusFailed
		f.executionStatus = types.ExecutionStatusUnavailable
		f.reason = reason
		if _, err := ensureStack(context.Background(), f.bootstrap(), updateInput(), testNew, true); err == nil || f.executions != 0 || f.deletes != 1 {
			t.Fatalf("failed/empty plan wasn't safely cleared: %v", err)
		}
		if releaseID(f.stack) != testNew {
			t.Fatal("empty plan falsely advanced release")
		}
		if _, err := ensureStack(context.Background(), f.bootstrap(), updateInput(), testNew, true); err != nil || f.executions != 1 {
			t.Fatalf("retry blocked: %v", err)
		}
	}
}

func TestRolledBackReleaseRemainsUsableWithoutAnotherUpdate(t *testing.T) {
	f := newUpdateCloud()
	f.stack.StackStatus = types.StackStatusUpdateRollbackComplete
	f.stack.Outputs = f.stack.Outputs[1:]
	if _, err := ensureStack(context.Background(), f.bootstrap(), updateInput(), testNew, true); err != nil || f.executions != 0 {
		t.Fatalf("healthy rolled-back release rejected: %v", err)
	}
}

func useFastStackPoll(t *testing.T) {
	t.Helper()
	original := stackPollInterval
	stackPollInterval = time.Millisecond
	t.Cleanup(func() { stackPollInterval = original })
}

func TestUpdateWaitsThroughStaleRollbackAndAsynchronousTransitions(t *testing.T) {
	useFastStackPoll(t)
	for _, rollback := range []bool{false, true} {
		f := newUpdateCloud()
		f.stack.StackStatus = types.StackStatusUpdateRollbackComplete
		initial := *f.stack
		running := initial
		running.StackStatus = types.StackStatusUpdateInProgress
		running.LastUpdatedTime = aws.Time(time.Unix(200, 0))
		running.ChangeSetId = aws.String("plan-identity")
		finished := running
		finished.StackStatus = types.StackStatusUpdateComplete
		finished.Outputs = initial.Outputs[1:]
		f.afterExecute = []types.Stack{initial, running}
		if rollback {
			rolling := running
			rolling.StackStatus = types.StackStatusUpdateRollbackInProgress
			f.afterExecute = append(f.afterExecute, rolling)
			finished.StackStatus = types.StackStatusUpdateRollbackComplete
			finished.Outputs = initial.Outputs
		}
		f.afterExecute = append(f.afterExecute, finished)
		_, err := ensureStack(context.Background(), f.bootstrap(), updateInput(), testNew, true)
		if (err != nil) != rollback || len(f.afterExecute) != 0 {
			t.Fatalf("incorrect async result rollback=%v remaining=%d err=%v", rollback, len(f.afterExecute), err)
		}
	}
}

func TestUpdateRefusesReplacedStackDuringWait(t *testing.T) {
	useFastStackPoll(t)
	f := newUpdateCloud()
	initial := *f.stack
	running := initial
	running.StackStatus = types.StackStatusUpdateInProgress
	running.LastUpdatedTime = aws.Time(time.Unix(200, 0))
	running.ChangeSetId = aws.String("plan-identity")
	replacement := running
	replacement.StackId = aws.String("other-stack")
	replacement.StackStatus = types.StackStatusUpdateComplete
	replacement.Outputs = initial.Outputs[1:]
	f.afterExecute = []types.Stack{initial, running, replacement}
	if _, err := ensureStack(context.Background(), f.bootstrap(), updateInput(), testNew, true); err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatalf("replaced stack accepted: %v", err)
	}
}

func TestAlreadyExecutingPlanResumesWithoutExecutingTwice(t *testing.T) {
	f := newUpdateCloud()
	f.executionStatus = types.ExecutionStatusExecuteInProgress
	if err := updateStack(context.Background(), f.bootstrap(), f.stack, updateInput(), testNew); err != nil || f.executions != 0 {
		t.Fatalf("active plan retry: %v", err)
	}
}

func TestFunctionURLAllowsOnlyProvenStableFunctionDependency(t *testing.T) {
	function := resourceChange("Function", "AWS::Lambda::Function", types.ChangeActionModify, types.ReplacementFalse)
	function.ResourceChange.PhysicalResourceId = aws.String("stable-function")
	url := resourceChange("URL", "AWS::Lambda::Url", types.ChangeActionModify, types.ReplacementConditional)
	url.ResourceChange.Details = []types.ResourceChangeDetail{{Target: &types.ResourceTargetDefinition{Attribute: types.ResourceAttributeProperties, Name: aws.String("TargetFunctionArn"), RequiresRecreation: types.RequiresRecreationAlways}, Evaluation: types.EvaluationTypeDynamic, ChangeSource: types.ChangeSourceResourceAttribute, CausingEntity: aws.String("Function.Arn")}}
	if err := safeSetupChanges([]types.Change{url, function}, false); err != nil {
		t.Fatal(err)
	}
	function.ResourceChange.Replacement = types.ReplacementTrue
	if err := safeSetupChanges([]types.Change{url, function}, false); err == nil {
		t.Fatal("replaced function allowed to change URL")
	}
	function.ResourceChange.Replacement = types.ReplacementFalse
	url.ResourceChange.Replacement = types.ReplacementFalse
	url.ResourceChange.Details[0].Target.Name = aws.String("AuthType")
	if err := safeSetupChanges([]types.Change{url, function}, false); err == nil {
		t.Fatal("in-place URL configuration change allowed")
	}
}

func TestUpdateLogsPlanLifecycleWithCorrelation(t *testing.T) {
	logs := logctxtest.Capture(t, "install")
	f := newUpdateCloud()
	if _, err := ensureStack(context.Background(), f.bootstrap(), updateInput(), testNew, true); err != nil {
		t.Fatal(err)
	}
	changeSet := aws.ToString(f.plan.ChangeSetName)
	for _, msg := range []string{"stack_update_planning", "stack_update_started"} {
		records := logctxtest.Records(t, logs.Bytes(), msg)
		if len(records) != 1 || records[0]["level"] != "INFO" || records[0]["stack"] != "MultiAgentReviewer" || records[0]["stack_id"] != "stack-identity" || records[0]["change_set"] != changeSet || records[0]["release_id"] != testNew {
			t.Fatalf("%s record: %v", msg, records)
		}
	}
	if statuses := logctxtest.Records(t, logs.Bytes(), "stack_status"); len(statuses) != 1 || statuses[0]["status"] != "UPDATE_COMPLETE" || statuses[0]["release_id"] != testNew {
		t.Fatalf("stack transition records: %v", statuses)
	}
}

func TestUpdateFailuresCarryReasonAndCorrelation(t *testing.T) {
	const cloudReason = "Template error: raw CloudFormation text"
	for _, test := range []struct {
		name, reason string
		change       func(*updateCloud)
	}{
		{name: "failed plan", reason: "change_set_failed", change: func(f *updateCloud) {
			f.planStatus, f.executionStatus, f.reason = types.ChangeSetStatusFailed, types.ExecutionStatusUnavailable, cloudReason
		}},
		{name: "unexecutable plan", reason: "change_set_not_executable", change: func(f *updateCloud) {
			f.executionStatus, f.planStatus, f.reason = types.ExecutionStatusObsolete, types.ChangeSetStatusCreateComplete, cloudReason
		}},
		{name: "unsafe plan", reason: "change_set_unsafe", change: func(f *updateCloud) {
			f.pages = [][]types.Change{{resourceChange("History", "AWS::RDS::DBCluster", types.ChangeActionRemove, types.ReplacementFalse)}}
		}},
		{name: "rolled back", reason: "stack_rolled_back", change: func(f *updateCloud) { f.rollback = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newUpdateCloud()
			test.change(f)
			logs := logctxtest.Capture(t, "install")
			_, err := ensureStack(context.Background(), f.bootstrap(), updateInput(), testNew, true)
			var typed *Error
			if !errors.As(err, &typed) || typed.Reason != test.reason || typed.StackID != "stack-identity" {
				t.Fatalf("want %s with stack correlation, got %#v", test.reason, err)
			}
			if strings.Contains(err.Error(), cloudReason) || strings.Contains(logs.String(), cloudReason) {
				t.Fatalf("raw CloudFormation reason exposed in error or logs: %v", err)
			}
			if test.reason != "stack_rolled_back" && typed.ChangeSet != aws.ToString(f.plan.ChangeSetName) {
				t.Fatalf("change set not correlated: %#v", typed)
			}
		})
	}
}

// Exercise real setup admission and inventory checks around change-set execution.
func (f *updateCloud) bootstrap() *bootstrapCloud {
	resources := &bootstrapResources{resources: []types.StackResourceSummary{{LogicalResourceId: aws.String("Management"), ResourceType: aws.String("AWS::Lambda::Function")}}, inspect: func(ctx context.Context) error {
		if f.inventory != nil {
			return f.inventory(ctx)
		}
		if f.staleAfterInventory {
			f.stack.LastUpdatedTime = aws.Time(time.Unix(200, 0))
		}
		return nil
	}}
	return &bootstrapCloud{updateAPI: f, resources: resources, release: testNew, template: []byte(`{"Resources":{"Management":{"Type":"AWS::Lambda::Function"}}}`)}
}

func TestExecutablePlanIsDeletedWhenBaseStackCannotBeRechecked(t *testing.T) {
	for _, failAt := range []int{1, 2} {
		t.Run(strconv.Itoa(failAt), func(t *testing.T) {
			f := newUpdateCloud()
			checks := 0
			f.inspectStack = func(context.Context) error {
				checks++
				if checks == failAt {
					return errors.New("temporary DescribeStacks failure")
				}
				return nil
			}
			if _, err := ensureStack(context.Background(), f.bootstrap(), updateInput(), testNew, true); err == nil || f.executions != 0 || f.deletes != 1 {
				t.Fatalf("unchecked executable plan retained: err=%v execute=%d delete=%d", err, f.executions, f.deletes)
			}
		})
	}
}

func TestExecutablePlanCleanupSurvivesCallerCancellation(t *testing.T) {
	f := newUpdateCloud()
	type correlationKey struct{}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), correlationKey{}, "retained"))
	defer cancel()
	f.inventory = func(context.Context) error {
		cancel()
		return context.Canceled
	}
	f.inspectCleanup = func(cleanup context.Context) {
		deadline, ok := cleanup.Deadline()
		if cleanup.Err() != nil || !ok || time.Until(deadline) > 30*time.Second || cleanup.Value(correlationKey{}) != "retained" {
			t.Fatal("cleanup did not get a bounded live context with correlation")
		}
	}
	_, err := ensureStack(ctx, f.bootstrap(), updateInput(), testNew, true)
	if !errors.Is(err, context.Canceled) || f.deletes != 1 || f.executions != 0 {
		t.Fatalf("canceled refusal retained executable plan: err=%v deletes=%d executes=%d", err, f.deletes, f.executions)
	}
}

func TestIncompleteExecutablePlanIsDeleted(t *testing.T) {
	for _, operation := range []string{"release", "protection"} {
		t.Run(operation, func(t *testing.T) {
			f := newUpdateCloud()
			f.pages = append(f.pages, f.pages[0])
			f.pageErr = errors.New("temporary plan pagination failure")
			var err error
			if operation == "protection" {
				f.stack.Outputs = f.stack.Outputs[1:]
				f.stack.Parameters = append(f.stack.Parameters, types.Parameter{ParameterKey: aws.String("HistoryDeletionProtection"), ParameterValue: aws.String("false")})
				err = ensureHistoryDeletionProtection(context.Background(), f, []byte(`{"Parameters":{"HistoryDeletionProtection":{}}}`), testNew)
			} else {
				_, err = ensureStack(context.Background(), f.bootstrap(), updateInput(), testNew, true)
			}
			var typed *Error
			if !errors.As(err, &typed) || typed.Reason != "change_set_inspect_failed" || f.deletes != 1 || f.executions != 0 {
				t.Fatalf("partial executable plan retained: err=%v deletes=%d executes=%d", err, f.deletes, f.executions)
			}
		})
	}
}

func TestBootstrapAdmissionRefusesInstalledOrForeignReleaseBeforeExecution(t *testing.T) {
	for _, release := range []string{testNew, testOther} {
		t.Run(release, func(t *testing.T) {
			f := newUpdateCloud()
			f.stack.Parameters[0] = releaseParameter(release)
			target := testNew
			if release == testNew {
				target = testOther
			}
			_, err := ensureStack(context.Background(), f.bootstrap(), updateInput(), target, true)
			if err == nil || f.executions != 0 || f.deletes != 1 {
				t.Fatalf("invalid setup executed or executable plan retained: %v executes=%d deletes=%d", err, f.executions, f.deletes)
			}
		})
	}
}

// Stack ARNs can exceed Token's length; the apply receipt still names the stack.
func TestStackApplyReceiptKeepsALongStackARN(t *testing.T) {
	logs := logctxtest.Capture(t, "install")
	f := newUpdateCloud()
	arn := "arn:aws:cloudformation:us-east-1:123456789012:stack/" + strings.Repeat("A", 100) + "/1c2fa620-982a-11e3-aff7-50e2416294e0"
	f.stack.StackId = aws.String(arn)
	if _, err := ensureStack(context.Background(), f.bootstrap(), updateInput(), testNew, true); err != nil {
		t.Fatal(err)
	}
	receipts := logctxtest.Records(t, logs.Bytes(), "stack_apply_receipt")
	if len(receipts) != 1 || receipts[0]["stack"] != arn || receipts[0]["change_set"] != "plan-identity" {
		t.Fatalf("stack apply receipt: %v", receipts)
	}
}

func TestArtifactBucketObjectLockChangeKeepsPhysicalIdentity(t *testing.T) {
	for _, replacement := range []types.Replacement{types.ReplacementFalse, types.ReplacementConditional, types.ReplacementTrue, ""} {
		change := resourceChange("Artifacts82DD59A1", "AWS::S3::Bucket", types.ChangeActionModify, replacement)
		change.ResourceChange.PhysicalResourceId = aws.String("marassets-artifacts82dd59a1-existing")
		for _, property := range []string{"ObjectLockEnabled", "ObjectLockConfiguration", "LifecycleConfiguration"} {
			change.ResourceChange.Details = append(change.ResourceChange.Details, types.ResourceChangeDetail{
				Target: &types.ResourceTargetDefinition{Attribute: types.ResourceAttributeProperties, Name: aws.String(property)},
			})
		}
		if err := safeSetupChanges([]types.Change{change}, false); (err == nil) != (replacement == types.ReplacementFalse) {
			t.Fatalf("replacement %q: %v", replacement, err)
		}
	}
}
