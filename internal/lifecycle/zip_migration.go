package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	ct "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	it "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lt "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/conn-castle/multi-agent-reviewer/internal/cfnstack"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

// ZipMigration moves an installation whose Lambda functions run container
// images to the ZIP release that follows it. CloudFormation replaces those
// functions, which gives the dashboard, webhook and update page new addresses,
// so the update page refuses that change and an operator runs this command
// instead (docs/zip-lambda-migration.md).
//
// It runs the update's own steps, so reviews pause, backups complete and the
// review count is compared as in any update. Unlike an update, it plans each
// stack only after the one before it finished, and records each new address
// as soon as its stack commits it. Progress is saved in the same update
// record: running the command again continues or retries.
type ZipMigration struct {
	Updater Updater
	// Is reports whether an update to this release is this move.
	Is func(Candidate) bool
	// Done reports whether no installed function runs a container image.
	Done func(context.Context) (bool, error)
	// Target is the release to move to.
	Target func(context.Context, State) (Candidate, error)
	// Prepare makes the target's artifacts available. Reviews keep running.
	Prepare func(context.Context, State, Candidate) error
	// Grant lets the installed deployment role read Lambda packages, which
	// only the target release allows by itself. Revoke withdraws that.
	Grant, Revoke func(context.Context) error
	// Replay reads the installed Replay function's ARN.
	Replay func(context.Context) (string, error)
	// Moved brings other records of the installation's addresses up to date.
	Moved func(context.Context, Binding) error
	// Cleanup deletes the functions that the finished move left behind.
	Cleanup func(context.Context) error
	Sleep   func(context.Context, time.Duration) error
	Report  func(string)
}

// zipOrder lists the stacks by plan name. The lifecycle stack goes first: the
// application reads its update page URL and Replay function when its change set
// is created. The assets stack goes last: it withdraws the permission with
// which Lambda pulls the old images, using a permission the application stack
// grants.
var zipOrder = []string{"lifecycle", "application", "assets"}

// operatorMachine takes the place of the update workflow. It is not an ARN,
// so an update page that looks its execution up gets an error, never a missing
// execution that it would record as a failed update.
const (
	operatorMachine   = "operator:stateMachine:zip-migration"
	operatorExecution = "operator:execution:zip-migration:"
	operatorPoll      = 15 * time.Second
)

// operatorOwned reports whether only the operator's command may run o.
func (o *Operation) operatorOwned() bool { return strings.HasPrefix(o.Execution, operatorExecution) }

// The update itself can finish before the operator removes the temporary
// policy and retained functions. A rolled-back stack also needs the operator.
func (o *Operation) needsOperator() bool {
	return o != nil && o.operatorOwned() && !o.ZipCleanupDone
}

// operatorRun lets Controller start an update that this process then runs.
type operatorRun struct{ Executions }

func (operatorRun) StartExecution(context.Context, *sfn.StartExecutionInput, ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
	return &sfn.StartExecutionOutput{}, nil
}

// Run starts, continues or retries the move.
func (m ZipMigration) Run(ctx context.Context) error {
	st, e := m.Updater.Store.Read(ctx)
	if e != nil {
		return e
	}
	// An unfinished move is continued first: its stacks and release IDs can
	// already look finished while its addresses, checks and gates are not.
	if o := st.Operation; o != nil && !o.Terminal() {
		if !m.Is(o.Target) || o.Phase == "running" && !o.operatorOwned() {
			return fmt.Errorf("the update to %s has not finished; finish it on the update page first", o.Target.Version)
		}
	} else if finished, e := m.finished(ctx, st); e != nil {
		return e
	} else if finished {
		return m.finish(ctx, st)
	}
	if e = m.Grant(ctx); e != nil {
		return fmt.Errorf("could not add the temporary permission: %w", e)
	}
	e = m.move(ctx, st)
	// CloudFormation may still need the permission for an interrupted move; the
	// run that continues it withdraws it.
	settle := context.WithoutCancel(ctx)
	st, read := m.Updater.Store.Read(settle)
	if read != nil || st.Operation != nil && st.Operation.Phase == "running" {
		return errors.Join(e, read)
	}
	if e != nil {
		return errors.Join(e, m.Revoke(settle))
	}
	return m.finish(ctx, st)
}

// finish removes what only the move needed.
func (m ZipMigration) finish(ctx context.Context, st State) error {
	if e := m.Revoke(ctx); e != nil {
		return e
	}
	if e := m.Cleanup(ctx); e != nil {
		return e
	}
	if !st.Operation.needsOperator() {
		return nil
	}
	next := st
	o := st.Operation.clone()
	o.ZipCleanupDone = true
	next.Operation = &o
	_, e := m.Updater.save(ctx, st, next)
	return e
}

// move starts, continues or retries the update that is the move.
func (m ZipMigration) move(ctx context.Context, st State) error {
	controller := Controller{Store: m.Updater.Store, SFN: operatorRun{}, Stacks: m.Updater.Stacks, Machine: operatorMachine, Now: m.Updater.Now}
	var e error
	switch o := st.Operation; {
	case o == nil || o.Terminal():
		e = m.start(ctx, controller, st)
	case o.Phase == "checks_failed":
		e = controller.RetryChecks(ctx, st.Binding.OwnerID, st.Revision)
	}
	if e != nil {
		return e
	}
	return m.drive(ctx)
}

// start prepares the target and records the move as the current update.
func (m ZipMigration) start(ctx context.Context, controller Controller, st State) error {
	target, e := m.Target(ctx, st)
	if e != nil {
		return e
	}
	if e = m.Prepare(ctx, st, target); e != nil {
		return e
	}
	if st, e = m.Updater.Store.Read(ctx); e != nil {
		return e
	}
	return controller.Start(ctx, st.Binding.OwnerID, Readiness(st, target), target)
}

// finished reports whether the move is done and nothing changed a stack since.
func (m ZipMigration) finished(ctx context.Context, st State) (bool, error) {
	if !st.AdmissionOpen {
		return false, nil
	}
	stacks, at, _, e := m.Updater.stacksAt(ctx, st.Binding, st.Binding.Installed)
	if e != nil || len(at) != len(stacks) {
		return false, e
	}
	return m.Done(ctx)
}

// drive runs the current update from its saved step to its end.
func (m ZipMigration) drive(ctx context.Context) error {
	if e := m.rebind(ctx); e != nil {
		return e
	}
	st, e := m.Updater.Store.Read(ctx)
	if e != nil {
		return e
	}
	first := slices.Index(Steps, st.Operation.Step)
	if first < 1 {
		if len(st.Operation.Changes) == 0 {
			if _, e = m.planNext(ctx); e != nil {
				return e
			}
		}
		if e = m.until(ctx, "prepared"); e != nil {
			return e
		}
		first = 1
	}
	for _, step := range Steps[first:] {
		m.Report(stepLabel(step))
		for more := true; more; {
			if e = m.until(ctx, step); e != nil {
				return e
			}
			if more = step == "apply"; more {
				if more, e = m.planNext(ctx); e != nil {
					return e
				}
			}
		}
	}
	if st, e = m.Updater.Store.Read(ctx); e == nil && st.Operation.Phase != "complete" {
		e = errors.New(st.Operation.Failure)
	}
	return e
}

// planNext plans the next stack in zipOrder, and reports false after the last.
func (m ZipMigration) planNext(ctx context.Context) (bool, error) {
	st, e := m.Updater.Store.Read(ctx)
	if e != nil {
		return false, e
	}
	next, o := st, st.Operation.clone()
	next.Operation = &o
	if len(o.Changes) == len(zipOrder) {
		return false, nil
	}
	bundle, e := m.Updater.Release(ctx, o.Target)
	if e == nil {
		m.Report("Planning the " + zipOrder[len(o.Changes)] + " stack")
		e = m.Updater.plan(ctx, bundle, st, &o, zipOrder[len(o.Changes)])
	}
	if e != nil {
		return false, m.fail(ctx, e)
	}
	_, e = m.Updater.save(ctx, st, next)
	return true, e
}

// until repeats step until it is done. While stacks change, it records new
// addresses as they appear.
func (m ZipMigration) until(ctx context.Context, step string) error {
	for {
		st, e := m.Updater.Store.Read(ctx)
		if e != nil {
			return e
		}
		out, stepError := m.Updater.Step(ctx, StepInput{Operation: st.Operation.ID, Execution: st.Operation.Execution, Step: step})
		if stepError != nil {
			return m.fail(ctx, stepError)
		}
		if step == "apply" {
			if e = m.rebind(ctx); e != nil {
				return e
			}
		}
		if out.Done {
			return nil
		}
		if e = m.Sleep(ctx, min(operatorPoll, time.Duration(out.Wait)*time.Second)); e != nil {
			return m.fail(ctx, e)
		}
	}
}

// fail runs the update's failure handling, which reopens reviews when that is
// safe, and returns its outcome.
func (m ZipMigration) fail(ctx context.Context, cause error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("interrupted: %w. Run the same command again to continue", ctx.Err())
	}
	st, e := m.Updater.Store.Read(ctx)
	if e != nil {
		return errors.Join(cause, e)
	}
	in := StepInput{Operation: st.Operation.ID, Execution: st.Operation.Execution, Step: "fail", Error: &StepError{Cause: string(mustJSON(map[string]string{"errorMessage": SafeDiagnostic(cause)}))}}
	for {
		// A stack update that finished after the failure has new addresses,
		// which the check before reopening reviews needs.
		if e = m.rebind(ctx); e != nil {
			return errors.Join(cause, e)
		}
		out, e := m.Updater.Step(ctx, in)
		if e == nil && !out.Done {
			e = m.Sleep(ctx, min(operatorPoll, time.Duration(out.Wait)*time.Second))
		}
		if e != nil {
			return errors.Join(cause, e)
		}
		if out.Done {
			break
		}
	}
	if st, e = m.Updater.Store.Read(ctx); e != nil {
		return errors.Join(cause, e)
	}
	return errors.New(st.Operation.Failure + " To start or check again, run the same command again.")
}

// rebind records the addresses of the installed functions once their stack
// can no longer roll back.
func (m ZipMigration) rebind(ctx context.Context) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("could not record the installation's addresses: %w. Run the same command again", err)
		}
	}()
	st, e := m.Updater.Store.Read(ctx)
	if e != nil {
		return e
	}
	next := st
	b := &next.Binding
	committed := append(slices.Clone(stable), ct.StackStatusUpdateCompleteCleanupInProgress)
	lifecycle, e := m.Updater.stack(ctx, LifecycleStack)
	if e != nil {
		return e
	}
	if slices.Contains(committed, lifecycle.StackStatus) {
		b.Origin = strings.TrimRight(cfnstack.Outputs(lifecycle)["LifecycleUrl"], "/")
		if b.ReplayFunction, e = m.Replay(ctx); e != nil {
			return e
		}
	}
	application, e := m.Updater.stack(ctx, st.Binding.AppStack)
	if e != nil {
		return e
	}
	if slices.Contains(committed, application.StackStatus) {
		b.ManagementOrigin = strings.TrimRight(cfnstack.Outputs(application)["ManagementUrl"], "/")
		b.WebhookOrigin = strings.TrimRight(cfnstack.Outputs(application)["WebhookUrl"], "/")
	}
	if *b == st.Binding {
		return nil
	}
	if b.Origin == "" || b.ReplayFunction == "" || b.ManagementOrigin == "" || b.WebhookOrigin == "" {
		return errors.New("a stack does not publish its address")
	}
	// The binding is saved last, so an interrupted move of the other records
	// is seen and repeated.
	if e = m.Moved(ctx, *b); e != nil {
		return e
	}
	// The application stack moves after the lifecycle stack, so its new
	// addresses mean that all of them are final.
	if b.ManagementOrigin != st.Binding.ManagementOrigin || b.WebhookOrigin != st.Binding.WebhookOrigin {
		m.Report(fmt.Sprintf(`The installation has new addresses. Set these in the settings of GitHub App %d now:
  Homepage URL:   %s
  Callback URLs:  %s/auth/callback (dashboard)
                  %s/auth/callback (update page)
  Setup URL:      %s/github/install/callback (keep the existing ?state=... part)
  Webhook URL:    %s`, b.AppID, b.ManagementOrigin, b.ManagementOrigin, b.Origin, b.ManagementOrigin, b.WebhookOrigin))
	}
	_, e = m.Updater.save(ctx, st, next)
	return e
}

// OperatorAWS is NewAWS for an operator's session: the settings that the
// update functions get from their environment are read from the installed one.
func OperatorAWS(ctx context.Context, cfg aws.Config, account string) (*AWS, error) {
	worker, e := cloudformation.NewFromConfig(cfg).DescribeStackResource(ctx, &cloudformation.DescribeStackResourceInput{StackName: aws.String(LifecycleStack), LogicalResourceId: aws.String("PhaseWorker")})
	if e != nil {
		return nil, fmt.Errorf("could not find the installed update worker: %w", e)
	}
	function, e := lambda.NewFromConfig(cfg).GetFunctionConfiguration(ctx, &lambda.GetFunctionConfigurationInput{FunctionName: worker.StackResourceDetail.PhysicalResourceId})
	if e != nil {
		return nil, fmt.Errorf("could not read the installed update worker: %w", e)
	}
	if function.Environment == nil {
		return nil, errors.New("the installed update worker has no settings")
	}
	a := NewAWS(cfg, func(key string) string { return function.Environment.Variables[key] })
	if a.Cache.Account != account {
		return nil, fmt.Errorf("these AWS credentials belong to account %s, not %s", a.Cache.Account, account)
	}
	return a, nil
}

// MigrateToZip is the move to the ZIP release whose worker is running this
// command. moved rewrites the update page's sign-in origin.
func MigrateToZip(a *AWS, archives install.LambdaArchives, worker string, moved func(context.Context, string) error, report func(string)) ZipMigration {
	u := a.Updater()
	u.Signals, u.NewAddresses = nil, true // the command polls instead of waiting for events
	is := func(target Candidate) bool { return target.Worker.SHA256 == worker }
	return ZipMigration{
		Updater: u, Report: report, Is: is,
		Done: func(ctx context.Context) (bool, error) {
			images, _, e := a.imageFunctions(ctx)
			return e == nil && len(images) == 0, e
		},
		Target: func(ctx context.Context, st State) (Candidate, error) {
			target, e := a.Catalog.Latest(ctx, st.Binding)
			if errors.Is(e, ErrUpToDate) {
				e = fmt.Errorf("no release after the installed %s is published", st.Binding.Version)
			}
			if e == nil && !is(target) {
				e = fmt.Errorf("the next release for this installation is %s; run this command from that release's worker", target.Version)
			}
			return target, e
		},
		Prepare: func(ctx context.Context, st State, target Candidate) error {
			bundle, e := a.Catalog.Bundle(ctx, target)
			if e != nil {
				return e
			}
			assets, e := u.stack(ctx, st.Binding.AssetsStack)
			if e != nil {
				return e
			}
			if e = a.keepImages(ctx, assets, bundle.AssetsTemplate); e != nil {
				return fmt.Errorf("could not stop release images from expiring: %w", e)
			}
			return prepareArtifacts(ctx, a.Config, bundle, archives, cfnstack.Outputs(assets)["Bucket"], st.Binding.Account, cfnstack.Outputs(assets)["RepositoryUri"], func(message string) error {
				report(message)
				return nil
			})
		},
		Grant: func(ctx context.Context) error {
			assets, e := u.stack(ctx, "MarAssets")
			if e != nil {
				return e
			}
			policy := mustJSON(map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{"Effect": "Allow",
				"Action": []string{"s3:GetObject", "s3:GetObjectVersion"}, "Resource": "arn:aws:s3:::" + cfnstack.Outputs(assets)["Bucket"] + "/lambda-code/*"}}})
			_, e = iam.NewFromConfig(a.Config).PutRolePolicy(ctx, &iam.PutRolePolicyInput{RoleName: a.deploymentRoleName(), PolicyName: aws.String(temporaryPolicy), PolicyDocument: aws.String(string(policy))})
			return e
		},
		Revoke: func(ctx context.Context) error {
			_, e := iam.NewFromConfig(a.Config).DeleteRolePolicy(ctx, &iam.DeleteRolePolicyInput{RoleName: a.deploymentRoleName(), PolicyName: aws.String(temporaryPolicy)})
			var missing *it.NoSuchEntityException
			if e != nil && !errors.As(e, &missing) {
				return fmt.Errorf("could not remove the temporary policy %s from the role %s: %w. Run the same command again", temporaryPolicy, aws.ToString(a.deploymentRoleName()), e)
			}
			return nil
		},
		Replay: func(ctx context.Context) (string, error) {
			var out struct {
				Replay string `json:"replay"`
			}
			e := a.parameter(ctx, "/multi-agent-reviewer/lifecycle/outputs", &out)
			return out.Replay, e
		},
		Moved: func(ctx context.Context, b Binding) error {
			a.ReplayFunction = b.ReplayFunction
			return moved(ctx, b.Origin)
		},
		Cleanup: func(ctx context.Context) error { return a.deleteReplaced(ctx, report) },
		Sleep: func(ctx context.Context, d time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(d):
				return nil
			}
		},
	}
}

const temporaryPolicy = "mar-zip-migration"

func (a *AWS) deploymentRoleName() *string {
	return aws.String(a.DeploymentRole[strings.LastIndex(a.DeploymentRole, "/")+1:])
}

// keepImages gives the installed assets stack the target's image retention
// before new images are copied. Image releases installed a limit of 27 images,
// which new ones would push past the ones that are deployed. Changing the
// stack, not just the repository, means that no later rollback of the stack
// can bring that limit back.
func (a *AWS) keepImages(ctx context.Context, assets *ct.Stack, target []byte) error {
	if !slices.Contains(stable, assets.StackStatus) {
		return fmt.Errorf("stack %s is %s; wait until CloudFormation finishes", aws.ToString(assets.StackName), assets.StackStatus)
	}
	_, keep, e := imagePolicy(target)
	if e != nil {
		return e
	}
	installed, e := a.CFN.GetTemplate(ctx, &cloudformation.GetTemplateInput{StackName: assets.StackId, TemplateStage: ct.TemplateStageOriginal})
	if e != nil {
		return e
	}
	template, policy, e := imagePolicy([]byte(aws.ToString(installed.TemplateBody)))
	if e != nil || policy["LifecyclePolicyText"] == keep["LifecyclePolicyText"] {
		return e
	}
	policy["LifecyclePolicyText"] = keep["LifecyclePolicyText"]
	in := &cloudformation.UpdateStackInput{StackName: assets.StackId, TemplateBody: aws.String(string(mustJSON(template))), Tags: assets.Tags, Capabilities: []ct.Capability{ct.CapabilityCapabilityIam}}
	for _, p := range assets.Parameters {
		in.Parameters = append(in.Parameters, ct.Parameter{ParameterKey: p.ParameterKey, UsePreviousValue: aws.Bool(true)})
	}
	if _, e = a.CFN.UpdateStack(ctx, in); e != nil {
		return e
	}
	if e = cloudformation.NewStackUpdateCompleteWaiter(a.CFN).Wait(ctx, &cloudformation.DescribeStacksInput{StackName: assets.StackId}, 10*time.Minute); e != nil {
		return fmt.Errorf("the update of stack %s did not complete: %w", aws.ToString(assets.StackName), e)
	}
	return nil
}

// imagePolicy parses an assets template and returns it with the lifecycle
// policy of its image repository.
func imagePolicy(raw []byte) (template, policy map[string]any, err error) {
	if e := json.Unmarshal(raw, &template); e != nil {
		return nil, nil, e
	}
	resources, _ := template["Resources"].(map[string]any)
	for _, r := range resources {
		resource, _ := r.(map[string]any)
		properties, _ := resource["Properties"].(map[string]any)
		if policy, ok := properties["LifecyclePolicy"].(map[string]any); ok && resource["Type"] == "AWS::ECR::Repository" {
			return template, policy, nil
		}
	}
	return nil, nil, errors.New("the assets template has no image repository with a lifecycle policy")
}

// deleteReplaced deletes the image functions that the stacks no longer own.
func (a *AWS) deleteReplaced(ctx context.Context, report func(string)) error {
	_, replaced, e := a.imageFunctions(ctx)
	if e != nil {
		return e
	}
	for _, name := range replaced {
		if _, e := a.Lambda.DeleteFunction(ctx, &lambda.DeleteFunctionInput{FunctionName: aws.String(name)}); e != nil {
			return fmt.Errorf("could not delete the replaced function %s: %w", name, e)
		}
		report("Deleted the replaced function " + name)
	}
	return nil
}

// imageFunctions lists the container-image functions that the application and
// lifecycle stacks own, and those they created and then replaced: the
// lifecycle stack retains its functions. CloudFormation's stack ID tag tells
// these from the functions of other stacks, such as MultiAgentReviewerSetup.
func (a *AWS) imageFunctions(ctx context.Context) (owned, replaced []string, err error) {
	created, resources := map[string]bool{}, map[string]bool{}
	for _, name := range []string{"MultiAgentReviewer", LifecycleStack} {
		stack, e := Updater{Stacks: a.CFN}.stack(ctx, name)
		if e != nil {
			return nil, nil, e
		}
		created[aws.ToString(stack.StackId)] = true
		pages := cloudformation.NewListStackResourcesPaginator(a.CFN, &cloudformation.ListStackResourcesInput{StackName: stack.StackId})
		for pages.HasMorePages() {
			page, e := pages.NextPage(ctx)
			if e != nil {
				return nil, nil, fmt.Errorf("could not list the resources of %s: %w", name, e)
			}
			for _, r := range page.StackResourceSummaries {
				resources[aws.ToString(r.PhysicalResourceId)] = true
			}
		}
	}
	pages := lambda.NewListFunctionsPaginator(a.Lambda, &lambda.ListFunctionsInput{})
	for pages.HasMorePages() {
		page, e := pages.NextPage(ctx)
		if e != nil {
			return nil, nil, fmt.Errorf("could not list Lambda functions: %w", e)
		}
		for _, f := range page.Functions {
			name := aws.ToString(f.FunctionName)
			if f.PackageType != lt.PackageTypeImage || !strings.HasPrefix(name, "MultiAgentReviewer") {
				continue
			}
			if resources[name] {
				owned = append(owned, name)
				continue
			}
			tags, e := a.Lambda.ListTags(ctx, &lambda.ListTagsInput{Resource: f.FunctionArn})
			if e != nil {
				return nil, nil, fmt.Errorf("could not read the tags of %s: %w", name, e)
			}
			if created[tags.Tags["aws:cloudformation:stack-id"]] {
				replaced = append(replaced, name)
			}
		}
	}
	return owned, replaced, nil
}
