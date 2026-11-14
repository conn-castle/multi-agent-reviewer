package install

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
)

// GuardedAPI is the native CloudFormation surface for browser lifecycle work.
// These boundaries inspect both stack plans before applying a guarded upgrade.
type GuardedAPI interface {
	updateAPI
	GetTemplate(context.Context, *cloudformation.GetTemplateInput, ...func(*cloudformation.Options)) (*cloudformation.GetTemplateOutput, error)
	ListStackResources(context.Context, *cloudformation.ListStackResourcesInput, ...func(*cloudformation.Options)) (*cloudformation.ListStackResourcesOutput, error)
}
type StackIdentity struct {
	ID         string            `json:"id"`
	Release    string            `json:"release"`
	Revision   string            `json:"revision"`
	Outputs    map[string]string `json:"outputs"`
	Resources  map[string]string `json:"resources"`
	Parameters []types.Parameter `json:"parameters"`
	Tags       []types.Tag       `json:"tags"`
}
type GuardedPlan struct {
	Release        string        `json:"release"`
	Operation      string        `json:"operation"`
	Assets         StackIdentity `json:"assets"`
	App            StackIdentity `json:"app"`
	AssetsChange   string        `json:"assets_change"`
	AppChange      string        `json:"app_change"`
	AssetsChangeID string        `json:"assets_change_id"`
	AppChangeID    string        `json:"app_change_id"`
	AssetsTemplate string        `json:"assets_template"`
	AppTemplate    string        `json:"app_template"`
	Hash           string        `json:"hash"`
	Ready          bool          `json:"ready"`
	Role           string        `json:"role,omitempty"`
	AssetsNoop     bool          `json:"assets_noop,omitempty"`
	AppNoop        bool          `json:"app_noop,omitempty"`
	ChangesHash    string        `json:"changes_hash,omitempty"`
}

func StackRevision(stack *types.Stack) string {
	stamp := aws.ToTime(stack.CreationTime)
	if stack.LastUpdatedTime != nil {
		stamp = *stack.LastUpdatedTime
	}
	return stamp.UTC().Format(time.RFC3339Nano)
}
func InspectIdentity(ctx context.Context, api GuardedAPI, id string) (StackIdentity, error) {
	stack, e := findStack(ctx, api, id)
	if e != nil {
		return StackIdentity{}, e
	}
	return inspectStackIdentity(ctx, api, id, stack)
}

// Use one native snapshot for status admission and identity inspection.
func inspectStackIdentity(ctx context.Context, api GuardedAPI, id string, stack *types.Stack) (StackIdentity, error) {
	if stack == nil || aws.ToString(stack.StackId) != id {
		return StackIdentity{}, fail("stack_identity_changed", "exact installed stack is missing; no replacement will be created", nil)
	}
	if e := checkStack(stack, releaseID(stack)); e != nil {
		return StackIdentity{}, e
	}
	if updating(stack) || stack.StackStatus == types.StackStatusCreateInProgress {
		return StackIdentity{}, fail("stack_busy", "stack has an unresolved update", nil)
	}
	identity := StackIdentity{ID: id, Release: releaseID(stack), Revision: StackRevision(stack), Outputs: map[string]string{}, Resources: map[string]string{}, Parameters: stack.Parameters, Tags: stack.Tags}
	for _, o := range stack.Outputs {
		identity.Outputs[aws.ToString(o.OutputKey)] = aws.ToString(o.OutputValue)
	}
	in := &cloudformation.ListStackResourcesInput{StackName: aws.String(id)}
	for {
		out, e := api.ListStackResources(ctx, in)
		if e != nil {
			return identity, e
		}
		if out == nil {
			return identity, errors.New("empty stack inventory")
		}
		for _, r := range out.StackResourceSummaries {
			key := aws.ToString(r.LogicalResourceId) + "|" + aws.ToString(r.ResourceType)
			identity.Resources[key] = aws.ToString(r.PhysicalResourceId)
		}
		if aws.ToString(out.NextToken) == "" {
			break
		}
		in.NextToken = out.NextToken
	}
	sort.Slice(identity.Parameters, func(i, j int) bool {
		return aws.ToString(identity.Parameters[i].ParameterKey) < aws.ToString(identity.Parameters[j].ParameterKey)
	})
	sort.Slice(identity.Tags, func(i, j int) bool { return aws.ToString(identity.Tags[i].Key) < aws.ToString(identity.Tags[j].Key) })
	return identity, nil
}
func sameIdentity(a, b StackIdentity) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}
func guardFingerprint(p GuardedPlan) string {
	p.Hash = ""
	p.Ready = false
	b, _ := json.Marshal(p)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// PrepareGuarded creates BOTH unexecuted change sets using templates in the
// independent lifecycle cache. It is a mutating planning operation.
func PrepareGuarded(ctx context.Context, api GuardedAPI, b Bundle, operation string, expectedAssets, expectedApp StackIdentity, assetsURL, appURL string, roles ...string) (GuardedPlan, error) {
	if err := b.validate(); err != nil {
		return GuardedPlan{}, err
	}
	p := GuardedPlan{Release: b.ID(), Operation: operation, AssetsTemplate: assetsURL, AppTemplate: appURL}
	if len(roles) == 1 {
		p.Role = roles[0]
	}
	if len(operation) != 64 || assetsURL == "" || appURL == "" {
		return p, errors.New("operation and independent template locations are required")
	}
	var e error
	p.Assets, e = InspectIdentity(ctx, api, expectedAssets.ID)
	if e != nil {
		return p, e
	}
	p.App, e = InspectIdentity(ctx, api, expectedApp.ID)
	if e != nil {
		return p, e
	}
	if !sameIdentity(p.Assets, expectedAssets) || !sameIdentity(p.App, expectedApp) {
		return p, fail("stale_update_review", "source stack revision or bindings changed since review; no change sets were created", nil)
	}
	assetStack := &types.Stack{}
	for k, v := range p.Assets.Outputs {
		assetStack.Outputs = append(assetStack.Outputs, types.Output{OutputKey: aws.String(k), OutputValue: aws.String(v)})
	}
	if e = checkAssetBindings(assetStack, &types.Stack{Parameters: p.App.Parameters}); e != nil {
		return p, e
	}
	// Existing asset outputs may not be redirected, even by a nominal Add.
	old, e := api.GetTemplate(ctx, &cloudformation.GetTemplateInput{StackName: aws.String(expectedAssets.ID), TemplateStage: types.TemplateStageOriginal})
	if e != nil {
		return p, e
	}
	if old == nil {
		return p, errors.New("installed asset template is missing")
	}
	var before, after struct{ Outputs map[string]json.RawMessage }
	if json.Unmarshal([]byte(aws.ToString(old.TemplateBody)), &before) != nil || json.Unmarshal(b.AssetsTemplate, &after) != nil {
		return p, errors.New("asset templates must be valid JSON")
	}
	for k, v := range before.Outputs {
		var x, y any
		if json.Unmarshal(v, &x) != nil || json.Unmarshal(after.Outputs[k], &y) != nil {
			return p, errors.New("existing asset output was removed")
		}
		bx, _ := json.Marshal(x)
		by, _ := json.Marshal(y)
		if string(bx) != string(by) {
			return p, fail("asset_output_changed", "existing asset outputs must remain identical", nil)
		}
	}
	parameters, e := applicationStorageParameters(&types.Stack{Parameters: p.App.Parameters}, p.Assets.Outputs)
	if e != nil {
		return p, e
	}
	parameters = append(parameters, imageParameters(b)...)
	p.AssetsChange = "mar-" + operation + "-assets"
	p.AppChange = "mar-" + operation + "-app"
	for _, v := range []struct {
		identity   StackIdentity
		name, url  string
		parameters []types.Parameter
	}{{p.Assets, p.AssetsChange, assetsURL, nil}, {p.App, p.AppChange, appURL, parameters}} {
		request := &cloudformation.CreateChangeSetInput{StackName: aws.String(v.identity.ID), ChangeSetName: aws.String(v.name), ClientToken: aws.String(v.name), ChangeSetType: types.ChangeSetTypeUpdate, TemplateURL: aws.String(v.url), Parameters: updateParameters(v.identity.Parameters, append(v.parameters, releaseParameter(b.ID()))), Tags: v.identity.Tags, Capabilities: []types.Capability{types.CapabilityCapabilityIam}}
		if p.Role != "" {
			request.RoleARN = aws.String(p.Role)
		}
		_, e = api.CreateChangeSet(ctx, request)
		var exists *types.AlreadyExistsException
		if e != nil && !errors.As(e, &exists) {
			return p, e
		}
	}
	p.Hash = guardFingerprint(p)
	return p, nil
}

// InspectGuarded reads every page of both change sets before either execution.
// A pending plan returns ready=false, leaving SFN responsible for waiting.
func InspectGuarded(ctx context.Context, api GuardedAPI, p *GuardedPlan) (bool, error) {
	if p == nil || p.Hash == "" || guardFingerprint(*p) != p.Hash {
		return false, errors.New("guarded plan fingerprint mismatch")
	}
	ids := []string{}
	noops := []bool{}
	allChanges := [][]types.Change{}
	for _, v := range []struct {
		identity StackIdentity
		name     string
	}{{p.Assets, p.AssetsChange}, {p.App, p.AppChange}} {
		current, e := InspectIdentity(ctx, api, v.identity.ID)
		if e != nil {
			return false, e
		}
		if !sameIdentity(current, v.identity) {
			return false, fail("stack_changed_during_plan", "stack bindings or revision changed while planning", nil)
		}
		var changes []types.Change
		changeID := ""
		noop := false
		tokens := map[string]bool{}
		var status types.ChangeSetStatus
		var execution types.ExecutionStatus
		in := &cloudformation.DescribeChangeSetInput{StackName: aws.String(v.identity.ID), ChangeSetName: aws.String(v.name)}
		for {
			page, e := api.DescribeChangeSet(ctx, in)
			if e != nil {
				return false, e
			}
			if page == nil || aws.ToString(page.StackId) != v.identity.ID || releaseID(&types.Stack{Parameters: page.Parameters}) != p.Release || !sameTags(page.Tags, v.identity.Tags) {
				return false, errors.New("change set identity/release mismatch")
			}
			if aws.ToString(page.ChangeSetId) == "" {
				return false, errors.New("change set has no immutable native identity")
			}
			if changeID != "" && changeID != aws.ToString(page.ChangeSetId) {
				return false, errors.New("change set identity changed between pages")
			}
			if changeID != "" && (page.Status != status || page.ExecutionStatus != execution) {
				return false, errors.New("change set state changed between pages")
			}
			status, execution = page.Status, page.ExecutionStatus
			changeID = aws.ToString(page.ChangeSetId)
			if page.Status == types.ChangeSetStatusCreatePending || page.Status == types.ChangeSetStatusCreateInProgress {
				return false, nil
			}
			noop = page.Status == types.ChangeSetStatusFailed && page.ExecutionStatus == types.ExecutionStatusUnavailable && noChanges(aws.ToString(page.StatusReason))
			if noop && (v.identity.Release != p.Release || len(page.Changes) != 0) {
				return false, errors.New("failed no-change plan did not confirm the requested release")
			}
			if !noop && (page.Status != types.ChangeSetStatusCreateComplete || page.ExecutionStatus != types.ExecutionStatusAvailable) {
				return false, errors.New("change set is not available; no stack will be executed")
			}
			changes = append(changes, page.Changes...)
			if aws.ToString(page.NextToken) == "" {
				break
			}
			if tokens[*page.NextToken] {
				return false, errors.New("change set repeated a page token")
			}
			tokens[*page.NextToken] = true
			in.NextToken = page.NextToken
		}
		if !noop {
			if e = safeChanges(changes); e != nil {
				return false, e
			}
		}
		ids = append(ids, changeID)
		noops = append(noops, noop)
		allChanges = append(allChanges, changes)
	}
	p.AssetsChangeID = ids[0]
	p.AppChangeID = ids[1]
	p.AssetsNoop, p.AppNoop = noops[0], noops[1]
	raw, _ := json.Marshal(allChanges)
	sum := sha256.Sum256(raw)
	p.ChangesHash = hex.EncodeToString(sum[:])
	p.Ready = true
	p.Hash = guardFingerprint(*p)
	return true, nil
}

// ExecuteGuarded starts one previously inspected stack, reconciling an unknown
// response from native change-set state. Call assets first, then app. It never
// creates a replacement stack.
func ExecuteGuarded(ctx context.Context, api GuardedAPI, p GuardedPlan, application bool) (bool, error) {
	if !p.Ready || guardFingerprint(p) != p.Hash {
		return false, errors.New("both-stack inspection has not been confirmed")
	}
	identity, name, nativeID := p.Assets, p.AssetsChange, p.AssetsChangeID
	noop := p.AssetsNoop
	if application {
		noop = p.AppNoop
		identity, name, nativeID = p.App, p.AppChange, p.AppChangeID
		actual, e := InspectIdentity(ctx, api, p.Assets.ID)
		if e != nil {
			return false, e
		}
		if actual.Release != p.Release || actual.Outputs["ReleaseID"] != actual.Release || !sameTags(actual.Tags, p.Assets.Tags) || !preservesMaps(p.Assets.Outputs, actual.Outputs) || !preservesProtected(p.Assets.Resources, actual.Resources) {
			return false, errors.New("asset identity/output drift after partial update")
		}
	}
	if nativeID == "" {
		return false, errors.New("inspected native change set identity is missing")
	}
	change, e := api.DescribeChangeSet(ctx, &cloudformation.DescribeChangeSetInput{StackName: aws.String(identity.ID), ChangeSetName: aws.String(nativeID)})
	if e != nil {
		return false, e
	}
	if change == nil || aws.ToString(change.ChangeSetId) != nativeID || aws.ToString(change.StackId) != identity.ID || releaseID(&types.Stack{Parameters: change.Parameters}) != p.Release || !sameTags(change.Tags, identity.Tags) {
		return false, errors.New("executing change set does not match saved plan")
	}
	if (change.ExecutionStatus == types.ExecutionStatusExecuteInProgress || change.ExecutionStatus == types.ExecutionStatusExecuteComplete) && change.Status != types.ChangeSetStatusCreateComplete {
		return false, errors.New("executing change set creation is not complete")
	}
	// Revalidate native target and immutable identity on every page at execution,
	// including resume after an uncertain native response.
	tokens := map[string]bool{}
	// Track forward progress; an initially running plan retains next-poll reconciliation.
	executionStatus := change.ExecutionStatus
	for token := change.NextToken; aws.ToString(token) != ""; {
		if tokens[*token] {
			return false, errors.New("change set repeated a page token")
		}
		tokens[*token] = true
		page, err := api.DescribeChangeSet(ctx, &cloudformation.DescribeChangeSetInput{StackName: aws.String(identity.ID), ChangeSetName: aws.String(nativeID), NextToken: token})
		if err != nil {
			return false, err
		}
		if page == nil || aws.ToString(page.ChangeSetId) != nativeID || aws.ToString(page.StackId) != identity.ID || releaseID(&types.Stack{Parameters: page.Parameters}) != p.Release || !sameTags(page.Tags, identity.Tags) || page.Status != change.Status || executionObserved(page.ExecutionStatus) && page.Status != types.ChangeSetStatusCreateComplete || !executionProgresses(executionStatus, page.ExecutionStatus) {
			return false, errors.New("executing change set page does not match saved plan")
		}
		executionStatus = page.ExecutionStatus
		token = page.NextToken
	}
	if change.ExecutionStatus == types.ExecutionStatusAvailable {
		change.ExecutionStatus = executionStatus
	}
	if noop {
		current, err := InspectIdentity(ctx, api, identity.ID)
		if err != nil {
			return false, err
		}
		if current.Release != p.Release || current.Outputs["ReleaseID"] != current.Release || !sameIdentity(current, identity) || change.Status != types.ChangeSetStatusFailed || change.ExecutionStatus != types.ExecutionStatusUnavailable || !noChanges(aws.ToString(change.StatusReason)) {
			return false, errors.New("no-change plan or source identity changed")
		}
		return true, nil
	}
	if change.ExecutionStatus == types.ExecutionStatusExecuteInProgress {
		return false, nil
	}
	stack, e := findStack(ctx, api, identity.ID)
	if e != nil {
		return false, e
	}
	// Stack progress can precede change-set execution status. Reconcile the exact
	// accepted native operation before treating AVAILABLE as a new execution.
	ownedExecution := change.Status == types.ChangeSetStatusCreateComplete && (change.ExecutionStatus == types.ExecutionStatusAvailable || change.ExecutionStatus == types.ExecutionStatusExecuteComplete) && stack != nil && aws.ToString(stack.StackId) == identity.ID && aws.ToString(stack.ChangeSetId) == nativeID
	if ownedExecution && (stack.StackStatus == types.StackStatusUpdateInProgress || stack.StackStatus == types.StackStatusUpdateCompleteCleanupInProgress) {
		if e := checkStack(stack, releaseID(stack)); e != nil {
			return false, e
		}
		if !sameTags(stack.Tags, identity.Tags) || (releaseID(stack) != identity.Release && releaseID(stack) != p.Release) {
			return false, errors.New("updating stack does not match saved plan")
		}
		return false, nil
	}
	current, e := inspectStackIdentity(ctx, api, identity.ID, stack)
	if e != nil {
		return false, e
	}
	if change.ExecutionStatus == types.ExecutionStatusExecuteComplete || ownedExecution && stack.StackStatus == types.StackStatusUpdateComplete {
		if current.Release != p.Release || current.Outputs["ReleaseID"] != current.Release || !sameTags(current.Tags, identity.Tags) || !preservesMaps(identity.Outputs, current.Outputs) || !preservesProtected(identity.Resources, current.Resources) {
			return false, errors.New("completed stack changed protected bindings")
		}
		return true, nil
	}
	if !sameIdentity(current, identity) {
		return false, errors.New("stack changed before execution")
	}
	if change.Status != types.ChangeSetStatusCreateComplete || change.ExecutionStatus != types.ExecutionStatusAvailable {
		return false, errors.New("saved change set cannot be resumed")
	}
	if !application {
		other, err := InspectIdentity(ctx, api, p.App.ID)
		if err != nil {
			return false, err
		}
		if !sameIdentity(other, p.App) {
			return false, errors.New("application changed before asset execution")
		}
	}
	_, e = api.ExecuteChangeSet(ctx, &cloudformation.ExecuteChangeSetInput{StackName: aws.String(identity.ID), ChangeSetName: change.ChangeSetId, ClientRequestToken: aws.String(name), DisableRollback: aws.Bool(false)})
	if e != nil {
		return false, e
	}
	return false, nil
}
func preservesMaps(before, after map[string]string) bool {
	for key, value := range before {
		if key == "LifecycleSchemaReceipt" || key == "ReleaseID" {
			continue
		}
		if after[key] != value {
			return false
		}
	}
	return true
}
func preservesProtected(before, after map[string]string) bool {
	for key, value := range before {
		protected := false
		for _, kind := range []string{"AWS::S3::", "AWS::ECR::", "AWS::RDS::", "AWS::EFS::", "AWS::DynamoDB::", "AWS::SecretsManager::", "AWS::SSM::", "AWS::StepFunctions::", "AWS::Lambda::", "AWS::SQS::"} {
			protected = protected || strings.Contains(key, "|"+kind)
		}
		if protected && after[key] != value {
			return false
		}
	}
	return true
}

// PreservesIdentity permits additions while retaining every original protected
// resource, output, and GitHub App/install parameter binding.
func PreservesIdentity(before, after StackIdentity) bool {
	if before.ID != after.ID || !sameTags(before.Tags, after.Tags) || !preservesMaps(before.Outputs, after.Outputs) || !preservesProtected(before.Resources, after.Resources) {
		return false
	}
	for _, name := range []string{"GitHubAppId", "GitHubInstallationId", "ArtifactsBucket", "ImageRepositoryName"} {
		old, new := "", ""
		for _, v := range before.Parameters {
			if aws.ToString(v.ParameterKey) == name {
				old = aws.ToString(v.ParameterValue)
			}
		}
		for _, v := range after.Parameters {
			if aws.ToString(v.ParameterKey) == name {
				new = aws.ToString(v.ParameterValue)
			}
		}
		if old != new {
			return false
		}
	}
	return true
}

func noChanges(reason string) bool {
	return strings.Contains(reason, "didn't contain changes") || strings.Contains(reason, "No updates are to be performed")
}

// ReprepareGuarded is the supported same-target resume boundary after a consumed
// change set or an automatic rollback. It binds a new pair of plans to current
// native revisions only after verifying the original plan and protected identities.
// Callers supply newly pinned URLs for verified target bundle template bytes.
func ReprepareGuarded(ctx context.Context, api GuardedAPI, b Bundle, old GuardedPlan, operation, assetsURL, appURL string) (GuardedPlan, error) {
	assets, app, err := ValidateReprepare(ctx, api, old)
	if err != nil {
		return GuardedPlan{}, err
	}
	return PrepareGuarded(ctx, api, b, operation, assets, app, assetsURL, appURL, old.Role)
}

// ValidateReprepare proves the accepted plan and current stable protected stack
// identities without creating change sets. Acceptance and preparation share the
// same native boundary as guarded replanning.
func ValidateReprepare(ctx context.Context, api GuardedAPI, old GuardedPlan) (StackIdentity, StackIdentity, error) {
	if old.Hash == "" || guardFingerprint(old) != old.Hash {
		return StackIdentity{}, StackIdentity{}, errors.New("guarded plan fingerprint mismatch")
	}
	current := []StackIdentity{}
	for _, original := range []StackIdentity{old.Assets, old.App} {
		stack, e := findStack(ctx, api, original.ID)
		if e != nil {
			return StackIdentity{}, StackIdentity{}, e
		}
		if stack == nil {
			return StackIdentity{}, StackIdentity{}, errors.New("resume blocked: exact application/assets stack is missing")
		}
		if updating(stack) {
			return StackIdentity{}, StackIdentity{}, fail("stack_busy", "CloudFormation is still updating or rolling back; preserve maintenance and wait for its terminal state", nil)
		}
		switch stack.StackStatus {
		case types.StackStatusCreateComplete, types.StackStatusUpdateComplete, types.StackStatusUpdateRollbackComplete:
		default:
			return StackIdentity{}, StackIdentity{}, fail("stack_recovery_required", "resume blocked by CloudFormation state "+string(stack.StackStatus)+"; preserve the original backup and all live data. Inspect this stack's AWS events; this state requires separately authorized recovery", nil)
		}
		now, e := InspectIdentity(ctx, api, original.ID)
		if e != nil {
			return StackIdentity{}, StackIdentity{}, e
		}
		if !PreservesIdentity(original, now) || (now.Release != original.Release && now.Release != old.Release) {
			return StackIdentity{}, StackIdentity{}, errors.New("resume blocked: original protected identity, endpoint, App or release bindings changed")
		}
		if now.Revision != original.Revision && now.Release != old.Release && stack.StackStatus != types.StackStatusUpdateRollbackComplete {
			return StackIdentity{}, StackIdentity{}, errors.New("resume blocked: source revision changed outside a supported automatic rollback")
		}
		current = append(current, now)
	}
	return current[0], current[1], nil
}
