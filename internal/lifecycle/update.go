package lifecycle

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/backup"
	bt "github.com/aws/aws-sdk-go-v2/service/backup/types"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	ct "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	rdsdatatypes "github.com/aws/aws-sdk-go-v2/service/rdsdata/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sfnt "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

// Steps are the six update steps in order. The state machine runs them; each
// Step call checks that the previous step finished before starting the next.
var Steps = []string{"prepare", "pause", "backup", "apply", "check", "resume"}

// StepLabels are the update page's names for Steps.
var StepLabels = []string{"Prepare", "Pause reviews", "Back up", "Update", "Check", "Resume"}

// LifecycleStack is the updater's own stack; updates replace it last.
const LifecycleStack = "MultiAgentReviewerLifecycle"

const (
	backupRetentionDays = 30
	// waitLimit bounds Prepare, Pause and Back up, measured from the update's
	// start; past it the update stops before anything changes. The CodeBuild
	// job's timeout matches it.
	waitLimit = 15 * time.Minute
	// launchGrace is longer than the page Lambda's 30-second timeout, so a
	// launch still in flight is never taken for one that never started.
	launchGrace = time.Minute
)

type controlStore interface {
	Read(context.Context) (State, error)
	Save(context.Context, State, State) error
}

type StackAPI interface {
	DescribeStacks(context.Context, *cloudformation.DescribeStacksInput, ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error)
	CreateChangeSet(context.Context, *cloudformation.CreateChangeSetInput, ...func(*cloudformation.Options)) (*cloudformation.CreateChangeSetOutput, error)
	DescribeChangeSet(context.Context, *cloudformation.DescribeChangeSetInput, ...func(*cloudformation.Options)) (*cloudformation.DescribeChangeSetOutput, error)
	ExecuteChangeSet(context.Context, *cloudformation.ExecuteChangeSetInput, ...func(*cloudformation.Options)) (*cloudformation.ExecuteChangeSetOutput, error)
	DeleteChangeSet(context.Context, *cloudformation.DeleteChangeSetInput, ...func(*cloudformation.Options)) (*cloudformation.DeleteChangeSetOutput, error)
}

type BackupAPI interface {
	StartBackupJob(context.Context, *backup.StartBackupJobInput, ...func(*backup.Options)) (*backup.StartBackupJobOutput, error)
	DescribeBackupJob(context.Context, *backup.DescribeBackupJobInput, ...func(*backup.Options)) (*backup.DescribeBackupJobOutput, error)
}

// Updater runs the update steps. Every dependency is a narrow boundary so the
// step order and failure behavior are tested without AWS.
type Updater struct {
	Store   controlStore
	Stacks  StackAPI
	Backups BackupAPI
	// Drain reports whether every admitted review has ended; Writers counts
	// registered writers after the writer gate closes.
	Drain   func(context.Context) (bool, error)
	Writers func(context.Context) (int, error)
	// Reviews counts review_runs rows; History returns the Aurora cluster ARN.
	Reviews                           func(context.Context) (int64, error)
	History                           func(context.Context) (string, error)
	Release                           func(context.Context, Candidate) (install.Bundle, error)
	Template                          func(ctx context.Context, key string, raw []byte) (string, error)
	Health                            func(ctx context.Context, url string) error
	Now                               func() time.Time
	Vault, BackupRole, DeploymentRole string
}

type StepInput struct {
	Operation string     `json:"operation"`
	Execution string     `json:"execution"`
	Step      string     `json:"step"`
	Error     *StepError `json:"error,omitempty"`
}

// StepError is the Step Functions Catch output for a failed state.
type StepError struct {
	Error string `json:"Error"`
	Cause string `json:"Cause"`
}

type StepOutput struct {
	Done  bool            `json:"done"`
	Build []BuildVariable `json:"build,omitempty"`
}

// BuildVariable is one CodeBuild environment override for image preparation.
type BuildVariable struct {
	Name  string `json:"Name"`
	Value string `json:"Value"`
	Type  string `json:"Type"`
}

func (u Updater) now() time.Time {
	if u.Now != nil {
		return u.Now().UTC()
	}
	return time.Now().UTC()
}

// Worker is the step Lambda's handler. Step Functions shows its error text on
// the update page, so only SafeDiagnostic text leaves it.
func (u Updater) Worker(ctx context.Context, in StepInput) (StepOutput, error) {
	out, e := u.Step(ctx, in)
	if e != nil {
		return out, errors.New(SafeDiagnostic(e))
	}
	return out, nil
}

// Step runs one invocation of one step. Done false means "poll again".
func (u Updater) Step(ctx context.Context, in StepInput) (StepOutput, error) {
	st, e := u.Store.Read(ctx)
	if e != nil {
		return StepOutput{}, fmt.Errorf("could not read the update's progress: %s", SafeDiagnostic(e))
	}
	if st.Operation == nil || st.Operation.ID != in.Operation || st.Operation.Execution != in.Execution {
		return StepOutput{}, errors.New("this workflow execution does not own the current update")
	}
	next := st
	o := *st.Operation
	next.Operation = &o
	if in.Step == "fail" {
		return u.fail(ctx, st, next, failureMessage(o.Step, in.Error), true)
	}
	if o.Phase != "running" {
		return StepOutput{}, fmt.Errorf("the update is %s; the %s step will not run", o.Phase, in.Step)
	}
	index := slices.Index(Steps, in.Step)
	if index < 0 {
		return StepOutput{}, fmt.Errorf("unknown update step %q", in.Step)
	}
	if o.Step != in.Step {
		if index == 0 || o.Step != Steps[index-1] || !finished(o, o.Step) {
			return StepOutput{}, fmt.Errorf("the %s step cannot start before the %s step finishes", in.Step, Steps[max(index-1, 0)])
		}
		// Record the new step first, so a failure is handled as this step's.
		o.Step, o.Updated = in.Step, u.now()
		if _, e = u.save(ctx, st, next); e != nil {
			return StepOutput{}, e
		}
		return u.Step(ctx, in)
	}
	o.Updated = u.now()
	switch in.Step {
	case "prepare":
		return u.prepare(ctx, st, o)
	case "pause":
		return u.pause(ctx, st, next)
	case "backup":
		return u.backup(ctx, st, next)
	case "apply":
		out, e := u.apply(ctx, st, next)
		if e != nil { // a refused or failed plan cannot be executed later
			u.discard(ctx, st.Binding, &o)
		}
		return out, e
	case "check":
		return u.check(ctx, st, next)
	default:
		return u.resume(ctx, st, next)
	}
}

func finished(o Operation, step string) bool {
	switch step {
	case "prepare":
		return true // the workflow only continues after the CodeBuild job succeeds
	case "pause":
		return o.Reviews != nil
	case "backup":
		if len(o.Backups) != 2 {
			return false
		}
		for _, job := range o.Backups {
			if job.State != string(bt.BackupJobStateCompleted) {
				return false
			}
		}
		return true
	case "apply":
		if len(o.Changes) != 3 {
			return false
		}
		for _, c := range o.Changes {
			if c.State != "noop" && c.State != "updated" {
				return false
			}
		}
		return true
	case "check":
		return o.Checked
	}
	return false
}

func (u Updater) save(ctx context.Context, before, after State) (StepOutput, error) {
	if e := u.Store.Save(ctx, before, after); e != nil {
		return StepOutput{}, fmt.Errorf("could not save the update's progress: %s", SafeDiagnostic(e))
	}
	return StepOutput{}, nil
}

// prepare re-verifies the accepted release and hands image preparation to the
// CodeBuild job, which runs the target release's worker.
func (u Updater) prepare(ctx context.Context, st State, o Operation) (StepOutput, error) {
	if e := u.late(&o, "The update workflow had not started preparing the new version", "later"); e != nil {
		return StepOutput{}, e
	}
	if e := o.Target.Compatible(st.Binding.Schema); e != nil {
		return StepOutput{}, e
	}
	if _, e := u.Release(ctx, o.Target); e != nil {
		return StepOutput{}, fmt.Errorf("could not read release %s: %s", o.Target.Version, SafeDiagnostic(e))
	}
	assets, e := u.stack(ctx, st.Binding.AssetsStack)
	if e != nil {
		return StepOutput{}, e
	}
	repository := outputs(assets)["RepositoryUri"]
	if repository == "" {
		return StepOutput{}, errors.New("the MarAssets stack has no RepositoryUri output")
	}
	vars := [][2]string{
		{"MAR_RELEASE_URL", o.Target.Release.URL}, {"MAR_RELEASE_SHA256", o.Target.Release.SHA256}, {"MAR_RELEASE_BYTES", strconv.FormatInt(o.Target.Release.Bytes, 10)},
		{"MAR_WORKER_URL", o.Target.Worker.URL}, {"MAR_WORKER_SHA256", o.Target.Worker.SHA256}, {"MAR_WORKER_BYTES", strconv.FormatInt(o.Target.Worker.Bytes, 10)},
		{"MAR_RELEASE_VERSION", o.Target.Version}, {"MAR_BUNDLE_ID", o.Target.BundleID}, {"MAR_REPOSITORY", repository},
	}
	out := StepOutput{Done: true}
	for _, v := range vars {
		out.Build = append(out.Build, BuildVariable{Name: v[0], Value: v[1], Type: "PLAINTEXT"})
	}
	return out, nil
}

// pause closes review admission, waits for admitted work to end, closes the
// writer gate and records the review count that Check compares against.
func (u Updater) pause(ctx context.Context, st, next State) (StepOutput, error) {
	o := next.Operation
	if st.AdmissionOpen {
		if e := u.late(o, "Pausing reviews had not started", "later"); e != nil {
			return StepOutput{}, e
		}
		next.AdmissionOpen = false
		next.AdmissionEpoch++
		return u.save(ctx, st, next)
	}
	done, e := u.Drain(ctx)
	if e != nil {
		return StepOutput{}, fmt.Errorf("could not check for running reviews: %s", SafeDiagnostic(e))
	}
	if !done {
		return StepOutput{}, u.late(o, "A review was still running", "when no review is running")
	}
	if st.WritersOpen {
		next.WritersOpen = false
		return u.save(ctx, st, next)
	}
	writers, e := u.Writers(ctx)
	if e != nil {
		return StepOutput{}, fmt.Errorf("could not check for running reviews: %s", SafeDiagnostic(e))
	}
	if writers > 0 {
		return StepOutput{}, u.late(o, "A review was still saving its results", "when no review is running")
	}
	if o.Reviews == nil {
		count, e := u.Reviews(ctx)
		if resuming(e) {
			return StepOutput{}, u.late(o, "The review history database was still resuming or unavailable", "later")
		}
		if e != nil {
			return StepOutput{}, fmt.Errorf("could not count saved reviews: %s", SafeDiagnostic(e))
		}
		o.Reviews = &count
	}
	_, e = u.save(ctx, st, next)
	return StepOutput{Done: e == nil}, e
}

// backup starts AWS Backup jobs for review history and the settings table
// together; AWS deletes each recovery point after 30 days.
func (u Updater) backup(ctx context.Context, st, next State) (StepOutput, error) {
	o := next.Operation
	if len(o.Backups) == 0 {
		if e := u.late(o, "The backups had not started", "later"); e != nil {
			return StepOutput{}, e
		}
		cluster, e := u.History(ctx)
		if e != nil {
			return StepOutput{}, fmt.Errorf("could not find the review history database: %s", SafeDiagnostic(e))
		}
		resources := map[string]string{
			"aurora":   cluster,
			"dynamodb": fmt.Sprintf("arn:aws:dynamodb:%s:%s:table/%s", st.Binding.Region, st.Binding.Account, st.Binding.AppTable),
		}
		o.Backups = map[string]BackupJob{}
		for _, kind := range []string{"aurora", "dynamodb"} {
			out, e := u.Backups.StartBackupJob(ctx, &backup.StartBackupJobInput{
				BackupVaultName:  aws.String(u.Vault),
				IamRoleArn:       aws.String(u.BackupRole),
				ResourceArn:      aws.String(resources[kind]),
				IdempotencyToken: aws.String(o.ID + "-" + kind),
				Lifecycle:        &bt.Lifecycle{DeleteAfterDays: aws.Int64(backupRetentionDays)},
			})
			if e != nil {
				return StepOutput{}, fmt.Errorf("could not start the %s backup: %s", backupLabel(kind), SafeDiagnostic(e))
			}
			if out == nil || aws.ToString(out.BackupJobId) == "" {
				return StepOutput{}, fmt.Errorf("AWS Backup returned no job for the %s backup", backupLabel(kind))
			}
			o.Backups[kind] = BackupJob{Job: aws.ToString(out.BackupJobId), State: string(bt.BackupJobStateCreated)}
		}
		return u.save(ctx, st, next)
	}
	complete := true
	for kind, job := range o.Backups {
		out, e := u.Backups.DescribeBackupJob(ctx, &backup.DescribeBackupJobInput{BackupJobId: aws.String(job.Job)})
		if e != nil {
			return StepOutput{}, fmt.Errorf("could not read the %s backup: %s", backupLabel(kind), SafeDiagnostic(e))
		}
		if out == nil {
			return StepOutput{}, fmt.Errorf("AWS Backup returned no status for the %s backup", backupLabel(kind))
		}
		switch out.State {
		case bt.BackupJobStateCompleted:
			job.State, job.RecoveryPoint = string(out.State), aws.ToString(out.RecoveryPointArn)
			o.Backups[kind] = job
		case bt.BackupJobStateCreated, bt.BackupJobStatePending, bt.BackupJobStateRunning:
			complete = false
		default:
			slog.ErrorContext(ctx, "lifecycle_backup_failed", "operation", o.ID, "kind", kind, "job", job.Job, "state", out.State, "status_message", aws.ToString(out.StatusMessage))
			return StepOutput{}, fmt.Errorf("the %s backup ended %s (AWS Backup job %s). %s", backupLabel(kind), out.State, job.Job, unchanged(o))
		}
	}
	if !complete {
		return StepOutput{}, u.late(o, "The backups were still running", "later")
	}
	_, e := u.save(ctx, st, next)
	return StepOutput{Done: e == nil}, e
}

// late stops the update before Apply changes anything once waitLimit has
// passed since the update started.
func (u Updater) late(o *Operation, waiting, again string) error {
	if u.now().Sub(o.Created) <= waitLimit {
		return nil
	}
	return fmt.Errorf("%s %d minutes after the update started. %s Start the update again %s", waiting, int(waitLimit.Minutes()), unchanged(o), again)
}

// unchanged says what a stop before Apply left behind.
func unchanged(o *Operation) string {
	if len(o.Backups) > 0 {
		return fmt.Sprintf("The installation was not changed; the backups AWS Backup already started expire on their own after %d days.", backupRetentionDays)
	}
	return "Nothing was changed."
}

// BackupJob is one pre-update AWS Backup job.
type BackupJob struct {
	Job           string `json:"job"`
	State         string `json:"state"`
	RecoveryPoint string `json:"recovery_point,omitempty"`
}

func backupLabel(kind string) string {
	if kind == "aurora" {
		return "review history (Aurora)"
	}
	return "settings (DynamoDB)"
}

// apply plans all three stacks, refuses data-store removal or replacement, then
// executes MarAssets, MultiAgentReviewer and finally the updater's own stack.
func (u Updater) apply(ctx context.Context, st, next State) (StepOutput, error) {
	o := next.Operation
	if len(o.Changes) == 0 {
		// The limit applies only before change sets exist; after that,
		// CloudFormation finishing or rolling back decides the outcome.
		if e := u.late(o, "Updating the stacks had not started", "later"); e != nil {
			return StepOutput{}, e
		}
		return u.plan(ctx, st, next)
	}
	for i, c := range o.Changes {
		if c.State != "planning" {
			continue
		}
		state, e := u.inspect(ctx, c)
		if e != nil {
			return StepOutput{}, e
		}
		if state == "" {
			return StepOutput{}, nil
		}
		o.Changes[i].State = state
		return u.save(ctx, st, next)
	}
	for i, c := range o.Changes {
		switch c.State {
		case "noop", "updated":
			continue
		case "ready":
			_, e := u.Stacks.ExecuteChangeSet(ctx, &cloudformation.ExecuteChangeSetInput{ChangeSetName: aws.String(c.ChangeSet), ClientRequestToken: aws.String(changeSetName(o) + "-" + c.Stack), DisableRollback: aws.Bool(false)})
			if e != nil {
				return StepOutput{}, fmt.Errorf("could not start the %s update: %s", c.Stack, SafeDiagnostic(e))
			}
			o.Changes[i].State = "executing"
			return u.save(ctx, st, next)
		}
		change, e := u.Stacks.DescribeChangeSet(ctx, &cloudformation.DescribeChangeSetInput{ChangeSetName: aws.String(c.ChangeSet)})
		if e != nil {
			return StepOutput{}, fmt.Errorf("could not read the %s update: %s", c.Stack, SafeDiagnostic(e))
		}
		switch change.ExecutionStatus {
		case ct.ExecutionStatusExecuteComplete:
			stack, e := u.stack(ctx, c.Stack)
			if e != nil {
				return StepOutput{}, e
			}
			if strings.HasSuffix(string(stack.StackStatus), "_IN_PROGRESS") {
				return StepOutput{}, nil
			}
			// A rolled-back change set failed, whatever ReleaseID remains.
			if release := parameter(stack, "ReleaseID"); stack.StackStatus != ct.StackStatusUpdateComplete || release != o.Target.BundleID {
				return StepOutput{}, fmt.Errorf("CloudFormation did not update %s: it is %s at release %s. Inspect that stack's events in CloudFormation for the cause", c.Stack, stack.StackStatus, release)
			}
			o.Changes[i].State = "updated"
			return u.save(ctx, st, next)
		case ct.ExecutionStatusExecuteFailed, ct.ExecutionStatusObsolete, ct.ExecutionStatusUnavailable:
			return StepOutput{}, fmt.Errorf("CloudFormation could not update %s (%s); it rolls the stack back to the previous version. Inspect that stack's events in CloudFormation for the cause", c.Stack, change.ExecutionStatus)
		}
		return StepOutput{}, nil
	}
	return StepOutput{Done: true}, nil
}

// plan creates the three change sets.
func (u Updater) plan(ctx context.Context, st, next State) (StepOutput, error) {
	o := next.Operation
	bundle, e := u.Release(ctx, o.Target)
	if e != nil {
		return StepOutput{}, fmt.Errorf("could not read release %s: %s", o.Target.Version, SafeDiagnostic(e))
	}
	images := map[string]string{}
	for _, p := range install.ImageParameters(bundle) {
		images[aws.ToString(p.ParameterKey)] = aws.ToString(p.ParameterValue)
	}
	plans := []struct {
		stack, name string
		template    []byte
		values      map[string]string
	}{
		{st.Binding.AssetsStack, "assets", bundle.AssetsTemplate, nil},
		{st.Binding.AppStack, "application", bundle.ApplicationTemplate, images},
		{LifecycleStack, "lifecycle", bundle.LifecycleTemplate, map[string]string{"ControllerDigest": o.Target.ManagementDigest()}},
	}
	for _, p := range plans {
		if len(p.template) == 0 {
			return StepOutput{}, fmt.Errorf("release %s has no %s template", o.Target.Version, p.name)
		}
		stack, e := u.stack(ctx, p.stack)
		if e != nil {
			return StepOutput{}, e
		}
		if !slices.Contains(stable, stack.StackStatus) {
			return StepOutput{}, fmt.Errorf("stack %s is %s; wait until CloudFormation finishes or repair it, then start the update again", aws.ToString(stack.StackName), stack.StackStatus)
		}
		if p.name == "application" {
			o.SchemaReceipt = outputs(stack)["LifecycleSchemaReceipt"]
		}
		parameters, e := changeParameters(p.template, stack.Parameters, p.values, o.Target.BundleID)
		if e != nil {
			return StepOutput{}, e
		}
		templateURL, e := u.Template(ctx, fmt.Sprintf("operations/%s/templates/%s.json", o.ID, p.name), p.template)
		if e != nil {
			return StepOutput{}, fmt.Errorf("could not upload the %s template: %s", p.name, SafeDiagnostic(e))
		}
		created, e := u.Stacks.CreateChangeSet(ctx, &cloudformation.CreateChangeSetInput{StackName: stack.StackId, ChangeSetName: aws.String(changeSetName(o)), ClientToken: aws.String(changeSetName(o) + "-" + aws.ToString(stack.StackName)), ChangeSetType: ct.ChangeSetTypeUpdate, TemplateURL: aws.String(templateURL), Parameters: parameters, Tags: stack.Tags, Capabilities: []ct.Capability{ct.CapabilityCapabilityIam}, RoleARN: aws.String(u.DeploymentRole), Description: aws.String("MAR update to " + o.Target.Version)})
		if e != nil {
			return StepOutput{}, fmt.Errorf("could not plan the %s update: %s", aws.ToString(stack.StackName), SafeDiagnostic(e))
		}
		o.Changes = append(o.Changes, StackChange{Stack: aws.ToString(stack.StackName), ChangeSet: aws.ToString(created.Id), State: "planning"})
	}
	return u.save(ctx, st, next)
}

// inspect returns "" while CloudFormation is still planning, "noop" for a
// stack already at the target, or "ready" when every change is safe.
func (u Updater) inspect(ctx context.Context, c StackChange) (string, error) {
	var changes []ct.Change
	in := &cloudformation.DescribeChangeSetInput{ChangeSetName: aws.String(c.ChangeSet)}
	for {
		page, e := u.Stacks.DescribeChangeSet(ctx, in)
		if e != nil {
			return "", fmt.Errorf("could not read the %s update plan: %s", c.Stack, SafeDiagnostic(e))
		}
		switch page.Status {
		case ct.ChangeSetStatusCreatePending, ct.ChangeSetStatusCreateInProgress:
			return "", nil
		case ct.ChangeSetStatusFailed:
			reason := aws.ToString(page.StatusReason)
			if strings.Contains(reason, "didn't contain changes") || strings.Contains(reason, "No updates are to be performed") {
				return "noop", nil
			}
			slog.ErrorContext(ctx, "lifecycle_change_set_failed", "stack", c.Stack, "change_set", c.ChangeSet, "reason", reason)
			return "", fmt.Errorf("CloudFormation could not plan the %s update; inspect change set %s in CloudFormation", c.Stack, c.ChangeSet)
		}
		changes = append(changes, page.Changes...)
		if aws.ToString(page.NextToken) == "" {
			break
		}
		in.NextToken = page.NextToken
	}
	if e := DataStoreChanges(c.Stack, changes); e != nil {
		return "", e
	}
	return "ready", nil
}

// dataStores are resource types whose removal or replacement would lose
// history, settings, logins or the images the installed version runs.
var dataStores = []string{"AWS::ECR::Repository", "AWS::RDS::DBCluster", "AWS::DynamoDB::Table", "AWS::DynamoDB::GlobalTable", "AWS::S3::Bucket", "AWS::EFS::FileSystem", "AWS::KMS::Key", "AWS::Backup::BackupVault", "AWS::SecretsManager::Secret"}

// DataStoreChanges refuses a plan that removes or might replace a data store.
func DataStoreChanges(stack string, changes []ct.Change) error {
	for _, change := range changes {
		r := change.ResourceChange
		if r == nil || !slices.Contains(dataStores, aws.ToString(r.ResourceType)) {
			continue
		}
		if r.Action == ct.ChangeActionRemove || (r.Action == ct.ChangeActionModify && r.Replacement != ct.ReplacementFalse) {
			verb := "remove"
			if r.Action == ct.ChangeActionModify {
				verb = "replace"
			}
			return fmt.Errorf("update refused: it would %s data store %s (%s) in %s. Nothing was changed", verb, aws.ToString(r.LogicalResourceId), aws.ToString(r.ResourceType), stack)
		}
	}
	return nil
}

// discard deletes this attempt's change sets from every stack by name,
// recorded or not. It is best effort: a change set it cannot delete is logged
// and takes effect only if someone executes it by hand.
func (u Updater) discard(ctx context.Context, b Binding, o *Operation) {
	for _, stack := range []string{b.AssetsStack, b.AppStack, LifecycleStack} {
		_, e := u.Stacks.DeleteChangeSet(ctx, &cloudformation.DeleteChangeSetInput{StackName: aws.String(stack), ChangeSetName: aws.String(changeSetName(o))})
		var api smithy.APIError
		if e != nil && !(errors.As(e, &api) && api.ErrorCode() == "ChangeSetNotFound") {
			slog.ErrorContext(ctx, "lifecycle_change_set_delete_failed", "stack", stack, "change_set", changeSetName(o), "reason", SafeDiagnostic(e))
		}
	}
}

func changeSetName(o *Operation) string {
	return fmt.Sprintf("mar-%s-%d", o.ID[:16], o.Attempt)
}

// changeParameters uses the target template's parameters: explicit values,
// otherwise the stack's previous value, otherwise the template default.
func changeParameters(template []byte, current []ct.Parameter, values map[string]string, release string) ([]ct.Parameter, error) {
	var t struct{ Parameters map[string]json.RawMessage }
	if json.Unmarshal(template, &t) != nil {
		return nil, errors.New("release template is not valid JSON")
	}
	previous := map[string]bool{}
	for _, p := range current {
		previous[aws.ToString(p.ParameterKey)] = true
	}
	keys := make([]string, 0, len(t.Parameters))
	for key := range t.Parameters {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	var out []ct.Parameter
	for _, key := range keys {
		switch value, ok := values[key]; {
		case key == "ReleaseID":
			out = append(out, ct.Parameter{ParameterKey: aws.String(key), ParameterValue: aws.String(release)})
		case ok:
			out = append(out, ct.Parameter{ParameterKey: aws.String(key), ParameterValue: aws.String(value)})
		case previous[key]:
			out = append(out, ct.Parameter{ParameterKey: aws.String(key), UsePreviousValue: aws.Bool(true)})
		}
	}
	return out, nil
}

// errResuming is Aurora Serverless v2 resuming or scaling, which resolves on
// its own; steps then poll again. Other database errors fail the step.
var errResuming = errors.New("check failed: the review history database was still resuming or unavailable")

func resuming(e error) bool {
	return errors.As(e, new(*rdsdatatypes.DatabaseResumingException)) || errors.As(e, new(*rdsdatatypes.DatabaseUnavailableException))
}

// check confirms that the endpoints respond and no review history was lost.
func (u Updater) check(ctx context.Context, st, next State) (StepOutput, error) {
	if e := u.verified(ctx, st.Binding, next.Operation); errors.Is(e, errResuming) {
		return StepOutput{}, nil
	} else if e != nil {
		return StepOutput{}, e
	}
	next.Operation.Checked = true
	_, e := u.save(ctx, st, next)
	return StepOutput{Done: e == nil}, e
}

// verified requires the endpoints to respond and, when a review count was
// recorded, the review history to hold exactly that many reviews.
func (u Updater) verified(ctx context.Context, b Binding, o *Operation) error {
	for _, url := range []string{b.ManagementOrigin + "/assets/logo.svg", b.WebhookOrigin + "/health", b.Origin + "/assets/logo.svg"} {
		if e := u.Health(ctx, url); e != nil {
			return fmt.Errorf("check failed: %s did not respond: %s", url, SafeDiagnostic(e))
		}
	}
	if o.Reviews == nil {
		return nil
	}
	count, e := u.Reviews(ctx)
	if resuming(e) {
		return errResuming
	}
	if e != nil {
		return fmt.Errorf("check failed: could not count saved reviews: %s", SafeDiagnostic(e))
	}
	if count != *o.Reviews {
		return fmt.Errorf("check failed: review history has %d reviews, but %d were recorded after pausing; inspect the database and its pre-update backup", count, *o.Reviews)
	}
	return nil
}

// reopen is the only code that reopens reviews. When a review count was
// recorded, it first requires verified; compare is false outside the update
// workflow, which cannot count reviews, so reviews then stay paused.
func (u Updater) reopen(ctx context.Context, b Binding, next *State, compare bool) error {
	if o := next.Operation; o.Reviews != nil {
		if !compare {
			return errors.New("The review count has not been compared yet.")
		}
		if e := u.verified(ctx, b, o); e != nil {
			return e
		}
	}
	next.AdmissionOpen, next.WritersOpen = true, true
	return nil
}

// resume reopens reviews and records the installed release when every stack
// is at it. The Replay Lambda then runs requests that arrived while paused.
func (u Updater) resume(ctx context.Context, st, next State) (StepOutput, error) {
	o := next.Operation
	stacks, atRelease, settled, e := u.stacksAt(ctx, st.Binding, o.Target.BundleID)
	if e == nil && !settled {
		e = errors.New("check failed: a CloudFormation stack is still changing")
	}
	if e == nil {
		e = u.reopen(ctx, st.Binding, &next, true)
	}
	if errors.Is(e, errResuming) {
		return StepOutput{}, nil
	}
	if e != nil {
		return StepOutput{}, e
	}
	o.Phase, o.Failure = "failed", "The update to "+o.Target.Version+" did not finish: not every stack is at the new version. The checks passed. Reviews were reopened; start the update again."
	if len(atRelease) == 3 {
		next.Binding.Installed, next.Binding.Version, next.Binding.Schema = o.Target.BundleID, o.Target.Version, o.Target.Schema
		next.Binding.ControllerDigest = o.Target.ManagementDigest()
		next.Binding.AppRevision, next.Binding.AssetsRevision = install.StackRevision(stacks[1]), install.StackRevision(stacks[0])
		o.Phase, o.Failure = "complete", ""
	}
	_, e = u.save(ctx, st, next)
	return StepOutput{Done: e == nil}, e
}

// fail records a failed step. A failed Apply first waits for the stacks to
// settle (outside the workflow, which cannot wait, reviews stay paused) and
// deletes its change sets; with every stack at the target, Check and Resume
// must still run. Otherwise reviews reopen only through reopen. A failed
// Check keeps reviews paused.
func (u Updater) fail(ctx context.Context, st, next State, message string, workflow bool) (StepOutput, error) {
	o := next.Operation
	if o.Phase != "running" {
		return StepOutput{Done: true}, nil
	}
	o.Updated = u.now()
	slog.ErrorContext(ctx, "lifecycle_update_failed", "operation", o.ID, "step", o.Step, "reason", message)
	switch o.Step {
	case "check", "resume":
		o.Phase, o.Failure = "checks_failed", message+" Reviews stay paused."
	case "apply":
		_, atRelease, settled, e := u.stacksAt(ctx, st.Binding, o.Target.BundleID)
		if e == nil && !settled && workflow {
			return StepOutput{}, nil
		}
		u.discard(ctx, st.Binding, o)
		switch {
		case e != nil:
			o.Phase, o.Failure = "failed", message+" "+unreadable(e)
		case !settled:
			o.Phase, o.Failure = "failed", message+" Reviews stay paused. Wait until the CloudFormation stacks finish, then start the update again."
		case len(atRelease) == 3:
			o.Phase, o.Failure = "checks_failed", message+" Every stack is at the new version. Reviews stay paused."
		case len(atRelease) > 0:
			message += " Already updated: " + strings.Join(atRelease, ", ") + "; starting again finishes the rest."
		}
	}
	if o.Phase == "running" { // before Apply, or after a rollback
		o.Phase, o.Failure = "failed", message+" Reviews were reopened."
		if e := u.reopen(ctx, st.Binding, &next, workflow); workflow && errors.Is(e, errResuming) {
			return StepOutput{}, nil
		} else if e != nil {
			o.Phase, o.Failure = "checks_failed", message+" "+e.Error()+" Reviews stay paused."
		}
	}
	_, e := u.save(ctx, st, next)
	return StepOutput{Done: e == nil}, e
}

// stable are the stack statuses an update starts from.
var stable = []ct.StackStatus{ct.StackStatusCreateComplete, ct.StackStatusUpdateComplete, ct.StackStatusUpdateRollbackComplete}

// stacksAt reads the assets, application and lifecycle stacks, in that order,
// and returns them, the names of those at release (its ReleaseID in a stable
// status, unlike apply's test of its own change set), and whether every stack
// has settled. Apply failures are decided from this, never from saved progress.
func (u Updater) stacksAt(ctx context.Context, b Binding, release string) (stacks []*ct.Stack, atRelease []string, settled bool, err error) {
	settled = true
	for _, name := range []string{b.AssetsStack, b.AppStack, LifecycleStack} {
		stack, e := u.stack(ctx, name)
		if e != nil {
			return nil, nil, false, e
		}
		stacks = append(stacks, stack)
		if strings.HasSuffix(string(stack.StackStatus), "_IN_PROGRESS") {
			settled = false
		}
		if slices.Contains(stable, stack.StackStatus) && parameter(stack, "ReleaseID") == release {
			atRelease = append(atRelease, aws.ToString(stack.StackName))
		}
	}
	return stacks, atRelease, settled, nil
}

func unreadable(e error) string {
	return "The CloudFormation stacks could not be read (" + SafeDiagnostic(e) + "), so it is unknown whether the update changed them. Reviews stay paused. Check the stacks in CloudFormation, then start the update again."
}

// Interrupted records an update execution that ended without reaching its
// own failure handling, for example when it was stopped in the AWS console.
func (u Updater) Interrupted(ctx context.Context, execution, status string) error {
	return u.interrupted(ctx, execution, fmt.Sprintf("The update workflow stopped unexpectedly (%s)", status))
}

func (u Updater) interrupted(ctx context.Context, execution, cause string) error {
	st, e := u.Store.Read(ctx)
	if e != nil || st.Operation == nil || st.Operation.Execution != execution || st.Operation.Phase != "running" || st.Operation.Terminal() {
		return e
	}
	next := st
	o := *st.Operation
	next.Operation = &o
	_, e = u.fail(ctx, st, next, fmt.Sprintf("%s during the %s step.", cause, stepLabel(o.Step)), false)
	return e
}

func stepLabel(step string) string {
	if i := slices.Index(Steps, step); i >= 0 {
		return StepLabels[i]
	}
	return step
}

// failureMessage turns a Step Functions error into page text. Lambda errors are
// already MAR-authored; other services' causes are not shown.
func failureMessage(step string, in *StepError) string {
	label := stepLabel(step) + " failed: "
	if in == nil {
		return label + "the workflow reported no cause."
	}
	var lambdaError struct {
		Message string `json:"errorMessage"`
	}
	if json.Unmarshal([]byte(in.Cause), &lambdaError) == nil && lambdaError.Message != "" {
		return label + strings.TrimSuffix(lambdaError.Message, ".") + "."
	}
	var job struct {
		Build struct {
			BuildStatus string
			Phases      []struct{ PhaseType, PhaseStatus string }
		}
	}
	if step == "prepare" && json.Unmarshal([]byte(in.Cause), &job) == nil && job.Build.BuildStatus == "TIMED_OUT" {
		if slices.ContainsFunc(job.Build.Phases, func(p struct{ PhaseType, PhaseStatus string }) bool {
			return p.PhaseType == "QUEUED" && p.PhaseStatus == "TIMED_OUT"
		}) {
			return label + "the CodeBuild job that prepares the new version waited 5 minutes in CodeBuild's queue without starting. Nothing was changed. Start the update again later."
		}
		return label + fmt.Sprintf("the CodeBuild job that prepares the new version was still running after its %d-minute limit. Nothing was changed. Start the update again later; open the latest build of project MultiAgentReviewerLifecycle in CodeBuild for its log.", int(waitLimit.Minutes()))
	}
	if step == "prepare" {
		return label + "the CodeBuild job that prepares the new version's images did not succeed (" + in.Error + "). Open the latest build of project MultiAgentReviewerLifecycle in CodeBuild for its log."
	}
	return label + in.Error + ". Open this update's execution in Step Functions for details."
}

func (u Updater) stack(ctx context.Context, name string) (*ct.Stack, error) {
	out, e := u.Stacks.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: aws.String(name)})
	if e != nil {
		return nil, fmt.Errorf("could not read stack %s: %s", name, SafeDiagnostic(e))
	}
	if out == nil || len(out.Stacks) != 1 {
		return nil, fmt.Errorf("stack %s was not found", name)
	}
	return &out.Stacks[0], nil
}

func outputs(stack *ct.Stack) map[string]string {
	values := map[string]string{}
	for _, o := range stack.Outputs {
		values[aws.ToString(o.OutputKey)] = aws.ToString(o.OutputValue)
	}
	return values
}

func parameter(stack *ct.Stack, key string) string {
	for _, p := range stack.Parameters {
		if aws.ToString(p.ParameterKey) == key {
			return aws.ToString(p.ParameterValue)
		}
	}
	return ""
}

type Executions interface {
	StartExecution(context.Context, *sfn.StartExecutionInput, ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error)
	DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error)
}

// Controller starts update executions for the owner's page actions.
type Controller struct {
	Store   controlStore
	SFN     Executions
	Stacks  StackAPI
	Machine string
	Now     func() time.Time
}

// Readiness binds a Start click to the installed release, control revision and
// the release the page showed.
func Readiness(st State, target Candidate) string {
	return fingerprint([]any{st.Binding.Installed, st.Revision, target.BundleID})
}

func (c Controller) now() time.Time {
	if c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

// Start records a new update and starts its workflow.
func (c Controller) Start(ctx context.Context, owner int64, readiness string, target Candidate) error {
	st, e := c.Store.Read(ctx)
	if e != nil {
		return e
	}
	if st.Binding.Setup {
		return errors.New("installation setup has not finished")
	}
	if owner != st.Binding.OwnerID {
		return errors.New("only the installation owner can start an update")
	}
	if st.Operation != nil && !st.Operation.Terminal() {
		return errors.New("another update is still in progress; reload its status")
	}
	if readiness != Readiness(st, target) {
		return ErrStale
	}
	if e = target.Compatible(st.Binding.Schema); e != nil {
		return e
	}
	// An earlier update's stack changes must finish before reviews can reopen.
	if _, _, settled, e := (Updater{Stacks: c.Stacks}).stacksAt(ctx, st.Binding, target.BundleID); e != nil {
		return e
	} else if !settled {
		return errors.New("a CloudFormation stack is still changing; start the update after it finishes")
	}
	var entropy [32]byte
	if _, e = rand.Read(entropy[:]); e != nil {
		return errors.New("update identity could not be created; nothing was started")
	}
	next := st
	next.Operation = &Operation{ID: hex.EncodeToString(entropy[:]), Target: target, Created: c.now(), Updated: c.now(), Phase: "running", Step: "prepare", Attempt: 1}
	// While reviews stay paused, the count recorded when they paused remains
	// the baseline that Check compares against.
	if !st.AdmissionOpen && st.Operation != nil {
		next.Operation.Reviews = st.Operation.Reviews
	}
	return c.run(ctx, st, next, false)
}

// RetryChecks runs Check and Resume again after a failed check.
func (c Controller) RetryChecks(ctx context.Context, owner, revision int64) error {
	st, e := c.Store.Read(ctx)
	if e != nil {
		return e
	}
	if owner != st.Binding.OwnerID {
		return errors.New("only the installation owner can control updates")
	}
	if st.Revision != revision || st.Operation == nil || st.Operation.Phase != "checks_failed" || st.Operation.Terminal() {
		return ErrStale
	}
	next := st
	o := *st.Operation
	next.Operation = &o
	o.Attempt++
	o.Phase, o.Step, o.Updated, o.Failure, o.Checked = "running", "check", c.now(), "", false
	return c.run(ctx, st, next, true)
}

func (c Controller) run(ctx context.Context, st, next State, checks bool) error {
	o := next.Operation
	machine := strings.Replace(c.Machine, ":stateMachine:", ":execution:", 1)
	if c.SFN == nil || machine == c.Machine {
		return errors.New("the update workflow is not configured")
	}
	name := fmt.Sprintf("%s-%d", o.ID, o.Attempt)
	o.Execution = machine + ":" + name
	if e := c.Store.Save(ctx, st, next); e != nil {
		return e
	}
	input := map[string]any{"operation": o.ID}
	if checks {
		input["checks"] = true
	}
	if _, e := c.SFN.StartExecution(ctx, &sfn.StartExecutionInput{StateMachineArn: aws.String(c.Machine), Name: aws.String(name), Input: aws.String(string(mustJSON(input)))}); e != nil {
		failed := next
		failed.Revision++
		after := failed
		record := *o
		after.Operation = &record
		record.Phase, record.Failure = "failed", "The update workflow could not be started ("+SafeDiagnostic(e)+"). Nothing was changed; start the update again."
		if checks {
			record.Phase = "checks_failed"
		}
		message := "update workflow did not start: " + SafeDiagnostic(e)
		if e = c.Store.Save(ctx, failed, after); e != nil {
			message += "; recording that also failed: " + SafeDiagnostic(e)
		}
		return errors.New(message)
	}
	return nil
}

// Launched records a running update whose workflow never started, for example
// because the page Lambda stopped between saving the update and starting its
// execution, or whose workflow ended without recording it. It reports whether
// the state changed; an error means the execution could not be read.
func (c Controller) Launched(ctx context.Context, st State) (bool, error) {
	o := st.Operation
	if o == nil || o.Phase != "running" || o.Terminal() || c.now().Sub(o.Updated) < launchGrace || c.SFN == nil {
		return false, nil
	}
	out, e := c.SFN.DescribeExecution(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(o.Execution)})
	var missing *sfnt.ExecutionDoesNotExist
	cause := "The update workflow never started"
	switch {
	case errors.As(e, &missing):
	case e != nil:
		return false, e
	case out == nil:
		return false, errors.New("Step Functions returned no execution status")
	case out.Status == sfnt.ExecutionStatusRunning:
		return false, nil
	default:
		cause = fmt.Sprintf("The update workflow stopped unexpectedly (%s)", out.Status)
	}
	return true, Updater{Store: c.Store, Stacks: c.Stacks, Now: c.Now}.interrupted(ctx, o.Execution, cause)
}

// RunPrepare is the update's CodeBuild job, run by the target release's
// worker: it downloads and verifies the accepted release, then prepares every
// image in the private repository with the same loop as first installation.
func RunPrepare(ctx context.Context, cfg aws.Config, getenv func(string) string) error {
	size := func(key string) int64 { n, _ := strconv.ParseInt(getenv(key), 10, 64); return n }
	target := Candidate{
		Version: getenv("MAR_RELEASE_VERSION"), BundleID: getenv("MAR_BUNDLE_ID"),
		Release: ObjectRef{URL: getenv("MAR_RELEASE_URL"), SHA256: getenv("MAR_RELEASE_SHA256"), Bytes: size("MAR_RELEASE_BYTES")},
		Worker:  ObjectRef{URL: getenv("MAR_WORKER_URL"), SHA256: getenv("MAR_WORKER_SHA256"), Bytes: size("MAR_WORKER_BYTES")},
	}
	bundle, e := Catalog{}.Bundle(ctx, target)
	if e != nil {
		return e
	}
	return install.PrepareImages(ctx, cfg, bundle, getenv("MAR_REPOSITORY"), func(message string) error {
		slog.InfoContext(ctx, "lifecycle_prepare_progress", "message", message)
		return nil
	})
}
