package lifecycle

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/backup"
	bt "github.com/aws/aws-sdk-go-v2/service/backup/types"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	ct "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	rdsdatatypes "github.com/aws/aws-sdk-go-v2/service/rdsdata/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sfnt "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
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
	// waitLimit bounds Prepare, Pause and starting Back up, measured from the
	// update's start; past it the update stops before anything changes. The
	// CodeBuild job's timeout matches it.
	waitLimit = 15 * time.Minute
	// backupWaitLimit bounds active AWS Backup jobs from BackupStarted so slow
	// Aurora backups do not abort healthy updates at 15 minutes.
	backupWaitLimit = 30 * time.Minute
	// applyStartGrace guarantees at least 5 minutes after backups finish to
	// finish planning checks and execute the first stack update.
	applyStartGrace = 5 * time.Minute
	// launchGrace is longer than the page Lambda's 30-second timeout, so a
	// launch still in flight is never taken for one that never started.
	launchGrace = time.Minute
	// Waits end on AWS events (see Waiter). recheck is each wait's safety
	// re-check, for an event that is lost or arrives late; it is not how
	// progress is normally noticed.
	recheck = 2 * time.Minute
	// CloudFormation sends no event when it finishes planning a change set,
	// and a Lambda writer sends none when its invocation ends, so those two
	// waits re-check sooner. Both normally last seconds to a minute or two.
	// (Lambda reports no invocation end to EventBridge. The writer row's
	// deletion could reach the Failure function through a DynamoDB stream,
	// but the installed deployment role may create event source mappings
	// only for application functions.)
	planRecheck   = 30 * time.Second
	writerRecheck = 15 * time.Second
	// Prepare runs beside Pause and Back up, so a step's save can lose to the
	// other's; the step then runs again from the saved state.
	staleRetries = 5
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
	// Drain reports whether every admitted review has ended and, if not,
	// whether one it waits for is a Lambda writer, whose end sends no event.
	// Writers counts registered writers after the writer gate closes.
	Drain   func(context.Context) (done, untracked bool, err error)
	Writers func(context.Context) (int, error)
	// Reviews counts review_runs rows; History returns the Aurora cluster ARN.
	Reviews                           func(context.Context) (int64, error)
	History                           func(context.Context) (string, error)
	Release                           func(context.Context, Candidate) (install.Bundle, error)
	Template                          func(ctx context.Context, key string, raw []byte) (string, error)
	Health                            func(ctx context.Context, url string) error
	Now                               func() time.Time
	Vault, BackupRole, DeploymentRole string
	// Signals and Tasks connect AWS events to the workflow's waits.
	Signals    Waiter
	Tasks      TaskAPI
	Migrate    func(context.Context, Binding, *Operation, func() error) (bool, error)
	KickReplay func(context.Context) error
	// NewAddresses accepts plans that replace Function URLs. Only the
	// operator's ZipMigration sets it.
	NewAddresses bool
}

// StepInput is one call from the update workflow. Step "wait" parks Token
// until the next AWS event (see Waiter); Seq is the event counter the step
// before it read.
type StepInput struct {
	Operation string     `json:"operation"`
	Execution string     `json:"execution"`
	Step      string     `json:"step"`
	Error     *StepError `json:"error,omitempty"`
	Token     string     `json:"token,omitempty"`
	Seq       int64      `json:"seq,omitempty"`
}

// StepError is the Step Functions Catch output for a failed state.
type StepError struct {
	Error string `json:"Error"`
	Cause string `json:"Cause"`
}

// StepOutput tells the workflow whether the step finished. If not, the
// workflow waits for the next AWS event, or at most Wait seconds; Seq is the
// event counter read before the step looked at AWS.
type StepOutput struct {
	Done  bool            `json:"done"`
	Wait  int64           `json:"wait"`
	Seq   int64           `json:"seq"`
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
	if in.Step == "wait" {
		// A wait's own failure is authored text; its output is not used.
		return StepOutput{}, u.wait(ctx, in)
	}
	// A step does AWS work, so it records its start before the first call. A
	// wait records its own phase only once it has an event to wait for.
	logctx.Phase(logctx.With(ctx, "step", logctx.Token(in.Step), "update_operation_id", logctx.Token(in.Operation),
		"execution_arn", logctx.ExecutionARN(in.Execution)), "invocation_start")
	out, e := u.Step(ctx, in)
	if e != nil {
		return out, errors.New(SafeDiagnostic(e))
	}
	return out, nil
}

// Step runs one invocation of one step. Done false means "wait, then call
// again": for the next AWS event, or at most out.Wait seconds.
func (u Updater) Step(ctx context.Context, in StepInput) (StepOutput, error) {
	// Counted before looking at AWS, so an event during this call ends the
	// wait that follows (see Waiter). If the count cannot be updated, the step
	// still runs, including the failure step, which has no error handling of
	// its own; seq stays 0, so its wait ends only at its safety re-check.
	var seq int64
	if u.Signals != nil {
		var e error
		if seq, e = u.Signals.Look(ctx); e != nil {
			slog.WarnContext(ctx, "lifecycle_look_failed", "operation", in.Operation, "step", in.Step, "reason", "could not read the update's events: "+SafeDiagnostic(e))
			seq = 0
		}
	}
	var out StepOutput
	var e error
	for range staleRetries {
		if out, e = u.step(ctx, in); !errors.Is(e, ErrStale) {
			break
		}
	}
	if errors.Is(e, ErrStale) {
		e = errors.New(e.Error()) // authored text for the page
	}
	if e != nil {
		if in.Step == "prepare" || in.Step == "prepared" || in.Step == "images" {
			e = fmt.Errorf("%s failed: %s", StepLabels[0], SafeDiagnostic(e))
		}
		return out, e
	}
	out.Seq = seq
	if !out.Done && out.Wait <= 0 {
		out.Wait = int64(recheck / time.Second)
	}
	return out, nil
}

func (u Updater) step(ctx context.Context, in StepInput) (StepOutput, error) {
	st, e := u.Store.Read(ctx)
	if e != nil {
		return StepOutput{}, fmt.Errorf("could not read the update's progress: %s", SafeDiagnostic(e))
	}
	if st.Operation == nil || st.Operation.ID != in.Operation || st.Operation.Execution != in.Execution {
		if in.Step == "prepare" {
			// Prepare may have planned after its update ended and another
			// attempt or update replaced it. No other step or failure handling
			// knows that attempt any more, so Prepare deletes its change sets.
			if gone, ok := executionOperation(in); ok && (st.Operation == nil || st.Operation.ID != gone.ID || st.Operation.Attempt != gone.Attempt) {
				_ = u.discardSettled(ctx, st.Binding, &gone) // it logs what it could not delete
			}
		}
		return StepOutput{}, errors.New("this workflow execution does not own the current update")
	}
	next := st
	o := st.Operation.clone()
	next.Operation = &o
	if in.Step == "fail" {
		return u.fail(ctx, st, next, failureMessage(o, in.Error), true)
	}
	// Failure handling that waits for this attempt's change sets (Cleanup)
	// keeps the phase running, but the update has failed: a step still in
	// flight from the stopped Parallel branch must not continue. Failure
	// handling itself deletes any change set Prepare creates meanwhile.
	if failing := !o.Cleanup.IsZero(); o.Phase != "running" || failing {
		phase := o.Phase
		if failing {
			phase = "failing"
		} else if in.Step == "prepare" {
			// Prepare may have planned while another step failed the update,
			// after the failure step deleted this attempt's change sets.
			_ = u.discardSettled(ctx, st.Binding, &o) // it logs what it could not delete
		}
		return StepOutput{}, fmt.Errorf("the update is %s; the %s step will not run", phase, in.Step)
	}
	if in.Step == "prepare" || in.Step == "prepared" || in.Step == "images" {
		// Prepare runs beside Pause and Back up and never moves the update's
		// step; the workflow starts Update only after Prepare's job succeeded.
		if !slices.Contains(Steps[:3], o.Step) {
			return StepOutput{}, fmt.Errorf("the Prepare step cannot run during the %s step", stepLabel(o.Step))
		}
	} else if index := slices.Index(Steps, in.Step); index < 1 {
		return StepOutput{}, fmt.Errorf("unknown update step %q", in.Step)
	} else if o.Step != in.Step {
		if o.Step != Steps[index-1] || !finished(o, o.Step) {
			return StepOutput{}, fmt.Errorf("the %s step cannot start before the %s step finishes", in.Step, Steps[index-1])
		}
		// Record the new step first, so a failure is handled as this step's.
		o.Step, o.Updated = in.Step, u.now()
		if _, e := u.save(ctx, st, next); e != nil {
			return StepOutput{}, e
		}
		return u.step(ctx, in)
	}
	o.Updated = u.now()
	var out StepOutput
	switch in.Step {
	case "prepared":
		o.Prepared = true
		if _, e = u.save(ctx, st, next); e == nil && u.Signals != nil {
			// Back up's branch may be waiting for the images. If it cannot be
			// woken, its wait's safety re-check finds Prepared saved.
			if w := u.Wake(ctx); w != nil {
				slog.WarnContext(ctx, "lifecycle_wake_failed", "operation", o.ID, "reason", SafeDiagnostic(w))
			}
		}
		out.Done = e == nil
	case "images":
		out, e = u.images(&o)
	case "prepare":
		out, e = u.prepare(ctx, st, next)
	case "pause":
		out, e = u.pause(ctx, st, next)
	case "backup":
		out, e = u.backup(ctx, st, next)
	case "apply":
		out, e = u.apply(ctx, st, next)
	case "check":
		return u.check(ctx, st, next)
	default:
		return u.resume(ctx, st, next)
	}
	if e != nil && !errors.Is(e, ErrStale) && in.Step != "prepared" {
		// A failed step ends the update, so none of its change sets may stay
		// executable.
		u.discard(ctx, st.Binding, &o)
	}
	return out, e
}

func finished(o Operation, step string) bool {
	switch step {
	case "prepare":
		return true // Prepare runs beside Pause; the workflow joins them before Update
	case "pause":
		return o.Quiesced
	case "backup":
		if len(o.Backups) != 2 || o.Reviews == nil {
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
	if e := u.Store.Save(ctx, before, after); errors.Is(e, ErrStale) {
		return StepOutput{}, fmt.Errorf("could not save the update's progress: %w", ErrStale)
	} else if e != nil {
		return StepOutput{}, fmt.Errorf("could not save the update's progress: %s", SafeDiagnostic(e))
	}
	return StepOutput{}, nil
}

// commit saves next and continues from it within the same invocation.
func (u Updater) commit(ctx context.Context, st, next State) (State, State, error) {
	if _, e := u.save(ctx, st, next); e != nil {
		return st, next, e
	}
	next.Revision = st.Revision + 1
	after := next
	o := next.Operation.clone()
	after.Operation = &o
	return next, after, nil
}

// clone copies o so that changing the copy's backups and change sets leaves
// o as it was read.
func (o *Operation) clone() Operation {
	c := *o
	c.Changes = slices.Clone(o.Changes)
	c.Backups = maps.Clone(o.Backups)
	return c
}

// waiting is a step that is not done yet. Before Update changes anything, the
// re-check comes no later than the active step deadline, so the limit is
// enforced even when no event arrives.
func (u Updater) waiting(o *Operation, d time.Duration) StepOutput {
	if !started(o) {
		if left := u.stepDeadline(o).Sub(u.now()) + time.Second; left < d {
			d = left
		}
	}
	return later(d)
}

func backupStart(o *Operation) time.Time {
	if !o.BackupStarted.IsZero() {
		return o.BackupStarted
	}
	return o.Created
}

func backupsComplete(o *Operation) bool {
	if len(o.Backups) != 2 {
		return false
	}
	for _, job := range o.Backups {
		if job.State != string(bt.BackupJobStateCompleted) {
			return false
		}
	}
	return true
}

func backupDeadline(o *Operation) time.Time {
	if backupsComplete(o) {
		return applyDeadline(o)
	}
	if len(o.Backups) > 0 {
		return backupStart(o).Add(backupWaitLimit)
	}
	return o.Created.Add(waitLimit)
}

func applyDeadline(o *Operation) time.Time {
	d := o.Created.Add(waitLimit)
	if !o.BackupEnded.IsZero() {
		if grace := o.BackupEnded.Add(applyStartGrace); grace.After(d) {
			d = grace
		}
	}
	if maxD := o.Created.Add(waitLimit + backupWaitLimit + applyStartGrace); d.After(maxD) {
		d = maxD
	}
	return d
}

func (u Updater) stepDeadline(o *Operation) time.Time {
	switch o.Step {
	case "backup":
		return backupDeadline(o)
	case "apply":
		return applyDeadline(o)
	default:
		return o.Created.Add(waitLimit)
	}
}

// later is a step that is not done yet and has no time limit of its own.
func later(d time.Duration) StepOutput {
	return StepOutput{Wait: max(1, int64((d+time.Second-1)/time.Second))}
}

// started reports whether Update has started changing a stack.
func started(o *Operation) bool {
	return slices.ContainsFunc(o.Changes, func(c StackChange) bool { return c.State == "executing" || c.State == "updated" })
}

func updateLogContext(ctx context.Context, o *Operation) context.Context {
	return logctx.With(ctx, "update_operation_id", logctx.Token(o.ID), "update_attempt", o.Attempt,
		"execution_arn", logctx.ExecutionARN(o.Execution), "release_id", logctx.Token(o.Target.BundleID))
}

// prepare re-verifies the accepted release, plans the three stack updates
// (planning changes nothing) and hands image preparation and Lambda package
// staging to the CodeBuild job, which runs the target release's worker.
func (u Updater) prepare(ctx context.Context, st, next State) (StepOutput, error) {
	o := next.Operation
	if e := u.late(o, "The update workflow had not started preparing the new version", "later"); e != nil {
		return StepOutput{}, e
	}
	if e := o.Target.Compatible(st.Binding.Schema); e != nil {
		return StepOutput{}, e
	}
	logctx.Phase(updateLogContext(ctx, o), "prepare_update")
	bundle, e := u.Release(ctx, o.Target)
	if e != nil {
		return StepOutput{}, fmt.Errorf("could not read release %s: %s", o.Target.Version, SafeDiagnostic(e))
	}
	assets, e := u.stack(ctx, st.Binding.AssetsStack)
	if e != nil {
		return StepOutput{}, e
	}
	repository, bucket := outputs(assets)["RepositoryUri"], outputs(assets)["Bucket"]
	if repository == "" || bucket == "" {
		return StepOutput{}, errors.New("the MarAssets stack has no RepositoryUri or Bucket output")
	}
	if len(o.Changes) == 0 {
		if e = u.plan(ctx, bundle, st, o, "assets", "application", "lifecycle"); e != nil {
			return StepOutput{}, e
		}
		if _, e = u.save(ctx, st, next); e != nil {
			return StepOutput{}, e
		}
	}
	vars := [][2]string{
		{"MAR_RELEASE_URL", o.Target.Release.URL}, {"MAR_RELEASE_SHA256", o.Target.Release.SHA256}, {"MAR_RELEASE_BYTES", strconv.FormatInt(o.Target.Release.Bytes, 10)},
		{"MAR_WORKER_URL", o.Target.Worker.URL}, {"MAR_WORKER_SHA256", o.Target.Worker.SHA256}, {"MAR_WORKER_BYTES", strconv.FormatInt(o.Target.Worker.Bytes, 10)},
		{"MAR_RELEASE_VERSION", o.Target.Version}, {"MAR_BUNDLE_ID", o.Target.BundleID}, {"MAR_REPOSITORY", repository},
		{"MAR_ARTIFACTS_BUCKET", bucket}, {"MAR_EXPECTED_ACCOUNT", st.Binding.Account},
	}
	out := StepOutput{Done: true}
	for _, v := range vars {
		out.Build = append(out.Build, BuildVariable{Name: v[0], Value: v[1], Type: "PLAINTEXT"})
	}
	return out, nil
}

// planned records the plans CloudFormation has finished. It reports whether
// one is still being planned and whether a state changed; a plan that would
// remove or replace a data store is an error.
func (u Updater) planned(ctx context.Context, o *Operation) (pending, changed bool, err error) {
	for i, c := range o.Changes {
		if c.State != "planning" {
			continue
		}
		state, e := u.inspect(ctx, c, o)
		if e != nil {
			return false, false, e
		}
		if state == "" {
			pending = true
			continue
		}
		o.Changes[i].State, changed = state, true
	}
	return pending, changed, nil
}

// updateFailed labels a planning failure found while Pause or Back up runs,
// so the page names Update rather than the step that noticed it.
func updateFailed(e error) error {
	return fmt.Errorf("%s failed: %s", StepLabels[3], SafeDiagnostic(e))
}

// pause closes review admission, waits for admitted work to end, closes the
// writer gate and records the review count that Check compares against. It
// goes as far as it can in one call. If the review history database is still
// resuming, the count is recorded during Back up instead of waiting here.
func (u Updater) pause(ctx context.Context, st, next State) (StepOutput, error) {
	o := next.Operation
	planning, changed, e := u.planned(ctx, o)
	if e != nil {
		return StepOutput{}, updateFailed(e)
	}
	if next.AdmissionOpen {
		if e := u.late(o, "Pausing reviews had not started", "later"); e != nil {
			return StepOutput{}, e
		}
		next.AdmissionOpen = false
		next.AdmissionEpoch++
		if st, next, e = u.commit(ctx, st, next); e != nil {
			return StepOutput{}, e
		}
		o, changed = next.Operation, false
	}
	wait := func(d time.Duration) (StepOutput, error) {
		if planning {
			d = min(d, planRecheck)
		}
		if changed {
			if _, e := u.save(ctx, st, next); e != nil {
				return StepOutput{}, e
			}
		}
		return u.waiting(o, d), nil
	}
	done, untracked, e := u.Drain(ctx)
	if e != nil {
		return StepOutput{}, fmt.Errorf("could not check for running reviews: %s", SafeDiagnostic(e))
	}
	if !done {
		if e := u.late(o, "A review was still running", "when no review is running"); e != nil {
			return StepOutput{}, e
		}
		// Review workflows and tasks end with the Step Functions and ECS
		// events that the NativeExecutionReceipts and NativeTaskReceipts
		// rules deliver to the Failure function, which then ends this wait.
		// Only a Lambda writer's end sends no event. A recent launch that AWS
		// does not show yet sends none either; the re-check asks again, well
		// within waitLimit (launchVisibility plus recheck).
		return wait(map[bool]time.Duration{false: recheck, true: writerRecheck}[untracked])
	}
	if next.WritersOpen {
		next.WritersOpen = false
		if st, next, e = u.commit(ctx, st, next); e != nil {
			return StepOutput{}, e
		}
		o, changed = next.Operation, false
	}
	writers, e := u.Writers(ctx)
	if e != nil {
		return StepOutput{}, fmt.Errorf("could not check for running reviews: %s", SafeDiagnostic(e))
	}
	if writers > 0 {
		// Only Lambda writers can be here: review workflows and tasks
		// register through the admission gate, closed before Drain.
		if e := u.late(o, "A review was still saving its results", "when no review is running"); e != nil {
			return StepOutput{}, e
		}
		return wait(writerRecheck)
	}
	if o.Reviews == nil {
		// This also wakes an auto-paused database for Back up's count.
		count, e := u.Reviews(ctx)
		if e != nil && !resuming(e) {
			return StepOutput{}, fmt.Errorf("could not count saved reviews: %s", SafeDiagnostic(e))
		}
		if e == nil {
			o.Reviews = &count
		}
	}
	o.Quiesced = true
	_, e = u.save(ctx, st, next)
	return StepOutput{Done: e == nil}, e
}

// backup starts AWS Backup jobs for review history and the settings table
// together; AWS deletes each recovery point after 30 days. Back up finishes
// when both are complete and the review count is recorded. Plans that
// CloudFormation finishes meanwhile are checked as they finish.
func (u Updater) backup(ctx context.Context, st, next State) (StepOutput, error) {
	o := next.Operation
	planning, changed, e := u.planned(ctx, o)
	if e != nil {
		return StepOutput{}, updateFailed(e)
	}
	if o.Reviews == nil {
		count, e := u.Reviews(ctx)
		if e != nil && !resuming(e) {
			return StepOutput{}, fmt.Errorf("could not count saved reviews: %s", SafeDiagnostic(e))
		}
		if e == nil {
			o.Reviews, changed = &count, true
		}
	}
	if len(o.Backups) == 0 {
		if e := u.late(o, "The backups had not started", "later"); e != nil {
			return StepOutput{}, e
		}
		logctx.Phase(updateLogContext(ctx, o), "start_update_backups")
		cluster, e := u.History(ctx)
		if e != nil {
			return StepOutput{}, fmt.Errorf("could not find the review history database: %s", SafeDiagnostic(e))
		}
		resources := map[string]string{
			"aurora":   cluster,
			"dynamodb": fmt.Sprintf("arn:aws:dynamodb:%s:%s:table/%s", st.Binding.Region, st.Binding.Account, st.Binding.AppTable),
		}
		o.BackupStarted = u.now()
		o.Backups = map[string]BackupJob{}
		for _, kind := range []string{"aurora", "dynamodb"} {
			// Prepare runs beside Back up, so its failure can end the update
			// while a backup is being started. Each launch first checks that
			// the update still runs, which narrows the time in which a failed
			// attempt can start one to a single request.
			if e := u.owned(ctx, o); e != nil {
				return StepOutput{}, fmt.Errorf("the %s backup was not started: %s", backupLabel(kind), SafeDiagnostic(e))
			}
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
		if st, next, e = u.commit(ctx, st, next); e != nil {
			return StepOutput{}, e
		}
		o, changed = next.Operation, false
	}
	complete, queued := true, false
	for kind, job := range o.Backups {
		if job.State == string(bt.BackupJobStateCompleted) {
			continue
		}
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
			o.Backups[kind], changed = job, true
		case bt.BackupJobStateCreated, bt.BackupJobStatePending:
			complete, queued = false, true
		case bt.BackupJobStateRunning:
			complete = false
		default:
			slog.ErrorContext(ctx, "lifecycle_backup_failed", "operation", o.ID, "kind", kind, "job", job.Job, "state", out.State, "status_message", aws.ToString(out.StatusMessage))
			// AWS Backup's documented reason when a job meets another job of
			// the same resource, such as one from an earlier attempt.
			if strings.Contains(aws.ToString(out.StatusMessage), "running job for the same resource") {
				return StepOutput{}, fmt.Errorf("the %s backup ended %s because AWS Backup was still running another backup of the same resource, such as one from an earlier attempt (AWS Backup job %s). AWS Backup runs one backup of a resource at a time. %s Start the update again once that backup finishes; the AWS Backup console lists it under Jobs", backupLabel(kind), out.State, job.Job, unchanged(o))
			}
			return StepOutput{}, fmt.Errorf("the %s backup ended %s (AWS Backup job %s). %s", backupLabel(kind), out.State, job.Job, unchanged(o))
		}
	}
	if complete && o.BackupEnded.IsZero() {
		o.BackupEnded, changed = u.now(), true
	}
	// Prepare runs alongside Back up. Wait for all three checked plans before
	// starting Update so an invalid change set cannot reach execution.
	unplanned := len(o.Changes) == 0
	if !complete || o.Reviews == nil || planning || unplanned {
		waiting, again := "The backups were still running", "later"
		switch {
		case !complete && queued:
			waiting = "The backups were still waiting to start (AWS Backup runs one backup of a resource at a time, so a backup still running from an earlier attempt can delay them)"
			again = "once the earlier backups finish; the AWS Backup console lists them under Jobs"
		case complete && o.Reviews == nil:
			waiting = "The review history database was still resuming or unavailable"
		case complete && unplanned:
			waiting = "Prepare had not yet planned the stack updates"
		case complete:
			waiting = "CloudFormation was still planning the stack updates"
		}
		if !complete {
			if u.now().After(backupStart(o).Add(backupWaitLimit)) {
				return StepOutput{}, fmt.Errorf("%s %d minutes after backups started. %s Start the update again %s", waiting, int(backupWaitLimit.Minutes()), unchanged(o), again)
			}
		} else if e := u.applyLate(o, waiting, again); e != nil {
			return StepOutput{}, e
		}
		if changed {
			if _, e := u.save(ctx, st, next); e != nil {
				return StepOutput{}, e
			}
		}
		// AWS Backup, RDS and CloudFormation events end this wait; nothing
		// signals a plan's progress, so planning is re-checked sooner.
		return u.waiting(o, map[bool]time.Duration{false: recheck, true: planRecheck}[planning || unplanned]), nil
	}
	_, e = u.save(ctx, st, next)
	return StepOutput{Done: e == nil}, e
}

// owned reports an error unless o is still the running update of the same
// execution in the store.
func (u Updater) owned(ctx context.Context, o *Operation) error {
	st, e := u.Store.Read(ctx)
	if e != nil {
		return fmt.Errorf("could not read the update's progress: %s", SafeDiagnostic(e))
	}
	if c := st.Operation; c == nil || c.ID != o.ID || c.Execution != o.Execution || c.Phase != "running" || !c.Cleanup.IsZero() {
		return errors.New("the update is no longer running")
	}
	return nil
}

// images is the Back up branch waiting, after both backups, for Prepare's
// image job, which runs beside it. Reviews are paused by then, so the job
// counts against the 15-minute limit: past it this step fails, which fails the
// Parallel state, so Step Functions stops the job and the failure step runs.
// The prepared step's wake ends this wait.
func (u Updater) images(o *Operation) (StepOutput, error) {
	if o.Prepared {
		return StepOutput{Done: true}, nil
	}
	if e := u.late(o, "The new version's images were still being prepared", "later"); e != nil {
		return StepOutput{}, e
	}
	return u.waiting(o, recheck), nil
}

// applyLate stops the update before Apply changes anything once applyDeadline
// has passed.
func (u Updater) applyLate(o *Operation, waiting, again string) error {
	d := applyDeadline(o)
	if !u.now().After(d) {
		return nil
	}
	if d.Equal(o.Created.Add(waitLimit)) {
		return fmt.Errorf("%s %d minutes after the update started. %s Start the update again %s", waiting, int(waitLimit.Minutes()), unchanged(o), again)
	}
	return fmt.Errorf("%s %d minutes after backups finished. %s Start the update again %s", waiting, int(applyStartGrace.Minutes()), unchanged(o), again)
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

// apply waits for the plans Prepare made, refuses data-store removal or
// replacement, then executes MarAssets, MultiAgentReviewer and finally the
// updater's own stack, one at a time. Each stack's status events end its wait.
func (u Updater) apply(ctx context.Context, st, next State) (StepOutput, error) {
	o := next.Operation
	// Prepare records all plans before any change set executes. Update uses
	// those plans even when the workflow switches to an updated worker.
	if len(o.Changes) == 0 {
		return StepOutput{}, errors.New("Update failed: the stack updates were not planned. " + unchanged(o))
	}
	planning, changed, e := u.planned(ctx, o)
	if e != nil {
		return StepOutput{}, e
	}
	// The limit applies until a stack update is recorded as starting, which
	// happens before it is started; after that, CloudFormation finishing or
	// rolling back decides the outcome.
	if !started(o) {
		if e := u.applyLate(o, "Updating the stacks had not started", "later"); e != nil {
			return StepOutput{}, e
		}
	}
	if planning {
		if changed {
			if _, e := u.save(ctx, st, next); e != nil {
				return StepOutput{}, e
			}
		}
		return u.waiting(o, planRecheck), nil
	}
	for i := range o.Changes {
		c := o.Changes[i]
		recorded := false // recorded as starting by this invocation
		switch c.State {
		case "noop", "updated":
			continue
		case "ready":
			// Prepare the images before executing any change set.
			if !o.Prepared {
				return StepOutput{}, errors.New("Update failed: the new version's images were not recorded as prepared, so no stack was updated. " + unchanged(o))
			}
			o.Changes[i].State = "executing"
			if st, next, e = u.commit(ctx, st, next); e != nil {
				return StepOutput{}, e
			}
			o, changed, recorded = next.Operation, false, true
		}
		// Before any stack update can have been requested, an error fails
		// the update with nothing changed. After that, a temporary
		// CloudFormation error must not turn a healthy stack update into a
		// failure, so Apply looks again at its re-check; other errors still
		// fail it. The workflow's 4-hour deadline bounds the re-checks.
		first := recorded && !slices.ContainsFunc(o.Changes[:i], func(c StackChange) bool { return c.State == "updated" })
		again := func(e error) (StepOutput, error) {
			slog.DebugContext(ctx, "lifecycle_apply_read_retry", "operation", o.ID, "stack", c.Stack, "reason", SafeDiagnostic(e))
			if changed {
				if _, e := u.save(ctx, st, next); e != nil {
					return StepOutput{}, e
				}
			}
			return u.waiting(o, recheck), nil
		}
		change, e := u.Stacks.DescribeChangeSet(ctx, &cloudformation.DescribeChangeSetInput{ChangeSetName: aws.String(c.ChangeSet)})
		if e != nil && !first && temporary(e) {
			return again(e)
		}
		if e != nil {
			return StepOutput{}, fmt.Errorf("could not read the %s update: %s", c.Stack, SafeDiagnostic(e))
		}
		switch change.ExecutionStatus {
		case ct.ExecutionStatusAvailable:
			applyCtx := logctx.With(updateLogContext(ctx, o), "stack", logctx.CloudFormationID(c.Stack), "change_set", logctx.CloudFormationID(c.ChangeSet))
			// Recorded as executing, but not yet started; the token makes a
			// repeated start harmless. Saving that record and reading the
			// change set take time, so the invocation that records the first
			// stack update checks the limit again right before the request.
			// A later invocation cannot tell an unsent request from one that
			// CloudFormation does not report yet, so it only repeats it.
			if first {
				if e := u.applyLate(o, "Updating the stacks had not started", "later"); e != nil {
					slog.InfoContext(applyCtx, "stack_apply_receipt", "operation", "apply_change_set", "outcome", "blocked", "reason", "update_window_expired")
					return StepOutput{}, e
				}
			}
			logctx.Phase(applyCtx, "apply_change_set")
			if _, e = u.Stacks.ExecuteChangeSet(ctx, &cloudformation.ExecuteChangeSetInput{ChangeSetName: aws.String(c.ChangeSet), ClientRequestToken: aws.String(changeSetName(o) + "-" + c.Stack), DisableRollback: aws.Bool(false)}); e != nil {
				if !first && temporary(e) {
					return again(e)
				}
				return StepOutput{}, fmt.Errorf("could not start the %s update: %s", c.Stack, SafeDiagnostic(e))
			}
			slog.InfoContext(applyCtx, "stack_apply_receipt", "operation", "apply_change_set", "outcome", "accepted")
			u.wakeHistory(ctx)
		case ct.ExecutionStatusExecuteComplete:
			out, e := u.Stacks.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: aws.String(c.Stack)})
			if e != nil && temporary(e) {
				return again(e)
			}
			stack, e := stackFrom(c.Stack, out, e)
			if e != nil {
				return StepOutput{}, e
			}
			if strings.HasSuffix(string(stack.StackStatus), "_IN_PROGRESS") {
				break
			}
			// A rolled-back change set failed, whatever ReleaseID remains.
			if release := parameter(stack, "ReleaseID"); stack.StackStatus != ct.StackStatusUpdateComplete || release != o.Target.BundleID {
				return StepOutput{}, fmt.Errorf("CloudFormation did not update %s: it is %s at release %s. Inspect that stack's events in CloudFormation for the cause", c.Stack, stack.StackStatus, release)
			}
			o.Changes[i].State = "updated"
			if st, next, e = u.commit(ctx, st, next); e != nil {
				return StepOutput{}, e
			}
			o, changed = next.Operation, false
			continue
		case ct.ExecutionStatusExecuteFailed, ct.ExecutionStatusObsolete, ct.ExecutionStatusUnavailable:
			return StepOutput{}, fmt.Errorf("CloudFormation could not update %s (%s); it rolls the stack back to the previous version. Inspect that stack's events in CloudFormation for the cause", c.Stack, change.ExecutionStatus)
		}
		if changed {
			if _, e := u.save(ctx, st, next); e != nil {
				return StepOutput{}, e
			}
		}
		// The stack's CloudFormation status events end this wait.
		return u.waiting(o, recheck), nil
	}
	_, e = u.save(ctx, st, next)
	return StepOutput{Done: e == nil}, e
}

// wakeHistory starts resuming an auto-paused review history database while a
// stack updates. Starting early usually spares the application stack's
// history reader and Check a wait for the resume, but does not guarantee it.
// Its result does not matter: a paused database answers that it is resuming,
// and Check counts again.
func (u Updater) wakeHistory(ctx context.Context) {
	if u.Reviews != nil {
		_, _ = u.Reviews(ctx)
	}
}

// plan creates the change sets of the named stacks in o. Creating one changes
// nothing.
func (u Updater) plan(ctx context.Context, bundle install.Bundle, st State, o *Operation, names ...string) error {
	artifacts := map[string]string{}
	for _, p := range install.ReleaseParameters(bundle) {
		artifacts[aws.ToString(p.ParameterKey)] = aws.ToString(p.ParameterValue)
	}
	application, err := u.stack(ctx, st.Binding.AppStack)
	if err != nil {
		return err
	}
	appOutputs := outputs(application)
	o.SchemaReceipt = appOutputs["LifecycleSchemaReceipt"]
	assetsRole := appOutputs["AssetsDeploymentRoleArn"]
	if assetsRole == "" {
		return errors.New("application stack output AssetsDeploymentRoleArn is missing; check the deployed application stack before retrying Update")
	}
	assets, err := u.stack(ctx, st.Binding.AssetsStack)
	if err != nil {
		return err
	}
	lifecycle, err := u.stack(ctx, LifecycleStack)
	if err != nil {
		return err
	}
	plans := []struct {
		stack      *ct.Stack
		name, role string
		template   []byte
		values     map[string]string
	}{
		{assets, "assets", assetsRole, bundle.AssetsTemplate, nil},
		{application, "application", u.DeploymentRole, bundle.ApplicationTemplate, artifacts},
		{lifecycle, "lifecycle", u.DeploymentRole, bundle.LifecycleTemplate, map[string]string{"ControllerDigest": o.Target.ControllerDigest, "ArtifactsBucket": outputs(assets)["Bucket"]}},
	}
	for _, p := range plans {
		if !slices.Contains(names, p.name) {
			continue
		}
		stack := p.stack
		if !slices.Contains(stable, stack.StackStatus) {
			return fmt.Errorf("stack %s is %s; wait until CloudFormation finishes or repair it, then start the update again", aws.ToString(stack.StackName), stack.StackStatus)
		}
		parameters, e := changeParameters(p.template, stack.Parameters, p.values, o.Target.BundleID)
		if e != nil {
			return e
		}
		// A step that saved meanwhile makes Prepare plan again; it keeps the
		// change set it already created rather than request another with a
		// new template version under the same name.
		existing, e := u.Stacks.DescribeChangeSet(ctx, &cloudformation.DescribeChangeSetInput{StackName: stack.StackId, ChangeSetName: aws.String(changeSetName(o))})
		var api smithy.APIError
		switch {
		case e == nil:
			o.Changes = append(o.Changes, StackChange{Stack: aws.ToString(stack.StackName), ChangeSet: aws.ToString(existing.ChangeSetId), State: "planning"})
			continue
		case !errors.As(e, &api) || api.ErrorCode() != "ChangeSetNotFound":
			return fmt.Errorf("could not plan the %s update: %s", aws.ToString(stack.StackName), SafeDiagnostic(e))
		}
		templateURL, e := u.Template(ctx, fmt.Sprintf("operations/%s/templates/%s.json", o.ID, p.name), p.template)
		if e != nil {
			return fmt.Errorf("could not upload the %s template: %s", p.name, SafeDiagnostic(e))
		}
		created, e := u.Stacks.CreateChangeSet(ctx, &cloudformation.CreateChangeSetInput{StackName: stack.StackId, ChangeSetName: aws.String(changeSetName(o)), ClientToken: aws.String(changeSetName(o) + "-" + aws.ToString(stack.StackName)), ChangeSetType: ct.ChangeSetTypeUpdate, TemplateURL: aws.String(templateURL), Parameters: parameters, Tags: stack.Tags, Capabilities: []ct.Capability{ct.CapabilityCapabilityIam}, RoleARN: aws.String(p.role), Description: aws.String("MAR update to " + o.Target.Version)})
		if e != nil {
			return fmt.Errorf("could not plan the %s update: %s", aws.ToString(stack.StackName), SafeDiagnostic(e))
		}
		o.Changes = append(o.Changes, StackChange{Stack: aws.ToString(stack.StackName), ChangeSet: aws.ToString(created.Id), State: "planning"})
	}
	return nil
}

// inspect returns "" while CloudFormation is still planning, "noop" for a
// stack already at the target, or "ready" when every change is safe.
func (u Updater) inspect(ctx context.Context, c StackChange, o *Operation) (string, error) {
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
				_, delErr := u.Stacks.DeleteChangeSet(ctx, &cloudformation.DeleteChangeSetInput{ChangeSetName: aws.String(c.ChangeSet)})
				var api smithy.APIError
				if delErr != nil && !(errors.As(delErr, &api) && api.ErrorCode() == "ChangeSetNotFound") {
					slog.ErrorContext(ctx, "lifecycle_change_set_delete_failed", "stack", c.Stack, "change_set", c.ChangeSet, "reason", SafeDiagnostic(delErr))
				}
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
	e := DataStoreChanges(c.Stack, changes)
	if e == nil && !u.NewAddresses {
		e = EndpointChanges(c.Stack, changes)
	}
	if e != nil {
		return "", errors.New(e.Error() + " " + unchanged(o))
	}
	return "ready", nil
}

// dataStores are resource types whose removal or replacement would lose
// history, settings, logins or the images the installed version runs.
var dataStores = []string{"AWS::ECR::Repository", "AWS::RDS::DBCluster", "AWS::DynamoDB::Table", "AWS::DynamoDB::GlobalTable", "AWS::S3::Bucket", "AWS::EFS::FileSystem", "AWS::KMS::Key", "AWS::Backup::BackupVault", "AWS::SecretsManager::Secret"}

// DataStoreChanges refuses a plan that removes or might replace a data store.
// During the two-release KMS retirement on MultiAgentReviewerLifecycle, removing
// RecoveryKey and legacy PreUpdateVault08CD257C is allowed only when
// PreUpdateVaultV2 is added in the same change set.
func DataStoreChanges(stack string, changes []ct.Change) error {
	retiringLegacyKey := false
	if stack == LifecycleStack {
		for _, change := range changes {
			r := change.ResourceChange
			if r != nil && r.Action == ct.ChangeActionAdd &&
				aws.ToString(r.ResourceType) == "AWS::Backup::BackupVault" &&
				strings.HasPrefix(aws.ToString(r.LogicalResourceId), "PreUpdateVaultV2") {
				retiringLegacyKey = true
				break
			}
		}
	}
	for _, change := range changes {
		r := change.ResourceChange
		if r == nil || !slices.Contains(dataStores, aws.ToString(r.ResourceType)) {
			continue
		}
		if retiringLegacyKey && r.Action == ct.ChangeActionRemove && r.PolicyAction == ct.PolicyActionRetain {
			id := aws.ToString(r.LogicalResourceId)
			kind := aws.ToString(r.ResourceType)
			if (kind == "AWS::KMS::Key" && strings.HasPrefix(id, "RecoveryKey")) ||
				(kind == "AWS::Backup::BackupVault" && id == "PreUpdateVault08CD257C") {
				continue
			}
		}
		if r.Action == ct.ChangeActionRemove || (r.Action == ct.ChangeActionModify && r.Replacement != ct.ReplacementFalse) {
			verb := "remove"
			if r.Action == ct.ChangeActionModify {
				verb = "replace"
			}
			return fmt.Errorf("update refused: it would %s data store %s (%s) in %s.", verb, aws.ToString(r.LogicalResourceId), aws.ToString(r.ResourceType), stack)
		}
	}
	return nil
}

// EndpointChanges refuses a plan that removes or might replace a Function URL.
// GitHub, browsers and the installation's own records hold those addresses, so
// a new one needs the operator migration in docs/zip-lambda-migration.md.
func EndpointChanges(stack string, changes []ct.Change) error {
	for _, change := range changes {
		r := change.ResourceChange
		if r == nil || aws.ToString(r.ResourceType) != "AWS::Lambda::Url" || r.Action == ct.ChangeActionAdd {
			continue
		}
		if r.Action == ct.ChangeActionModify && (r.Replacement == ct.ReplacementFalse || install.StableFunctionURL(r, changes)) {
			continue
		}
		verb := "remove"
		if r.Action == ct.ChangeActionModify {
			verb = "replace"
		}
		return fmt.Errorf("update refused: it would %s endpoint %s (%s) in %s.", verb, aws.ToString(r.LogicalResourceId), aws.ToString(r.ResourceType), stack)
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

// settleDelay is the shortest pause between checks in discardSettled, and
// settleLimit the longest it checks, counting the checks themselves.
var settleDelay, settleLimit = 5 * time.Second, 5 * time.Minute

// discardSettled is a Prepare invocation that created this attempt's change
// sets after another step had already failed and finished the update, so no
// workflow or failure handling waits on them. CloudFormation cannot delete a
// change set while creating it and sends no event when it finishes, so this
// invocation checks every settleDelay, for at most 5 minutes (retrying a
// status it cannot read), then deletes them. Past that it logs the change sets
// it could not confirm; the Failure function's handling of the execution's end
// event checks them again.
func (u Updater) discardSettled(ctx context.Context, b Binding, o *Operation) error {
	look, cancel := context.WithTimeout(ctx, settleLimit)
	defer cancel()
	why := ""
	for waiting := true; waiting; {
		var done bool
		if done, why = u.settled(look, b, o); done {
			u.discard(ctx, b, o)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-look.Done():
			waiting = false
		case <-time.After(settleDelay):
		}
	}
	slog.ErrorContext(ctx, "lifecycle_change_sets_unsettled", "operation", o.ID, "change_set", changeSetName(o), "reason", why)
	return errors.New(why)
}

// executionOperation is the operation ID and attempt that an execution was
// started for: its name is "<operation>-<attempt>" (see Controller.run).
func executionOperation(in StepInput) (Operation, bool) {
	name := in.Execution[strings.LastIndex(in.Execution, ":")+1:]
	attempt, e := strconv.Atoi(strings.TrimPrefix(name, in.Operation+"-"))
	if len(in.Operation) < 16 || !strings.HasPrefix(name, in.Operation+"-") || e != nil || attempt < 1 {
		return Operation{}, false
	}
	return Operation{ID: in.Operation, Attempt: attempt}, true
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
// its own; steps then wait for the database's RDS events. Other database
// errors fail the step.
var errResuming = errors.New(checkFailed + "the review history database was still resuming or unavailable")

func resuming(e error) bool {
	return errors.As(e, new(*rdsdatatypes.DatabaseResumingException)) || errors.As(e, new(*rdsdatatypes.DatabaseUnavailableException))
}

// check runs any forward-only schema migration and confirms that the endpoints
// respond and no review history was lost.
func (u Updater) check(ctx context.Context, st, next State) (StepOutput, error) {
	o := next.Operation
	if !o.Migrated && u.Migrate != nil {
		if o.MigrationTask == "" {
			u.wakeHistory(ctx)
		}
		save := func() error {
			var se error
			st, next, se = u.commit(ctx, st, next)
			o = next.Operation
			return se
		}
		done, e := u.Migrate(ctx, st.Binding, o, save)
		if errors.Is(e, errResuming) {
			return later(recheck), nil
		}
		if e != nil {
			return StepOutput{}, fmt.Errorf(checkFailed+"%s", SafeDiagnostic(e))
		}
		if !done {
			return later(recheck), nil
		}
		if !o.Migrated {
			o.Migrated = true
			if e := save(); e != nil {
				return StepOutput{}, e
			}
		}
	}
	if e := u.verified(ctx, st.Binding, o); errors.Is(e, errResuming) {
		return later(recheck), nil
	} else if e != nil {
		return StepOutput{}, e
	}
	o.Checked = true
	_, e := u.save(ctx, st, next)
	return StepOutput{Done: e == nil}, e
}

// checkFailed begins every error of verified, the Check step's own label, so
// failureMessage shows that label once whichever step reports them, and the
// update page tells a check failure from Resume's own.
const checkFailed = "Check failed: "

// verified requires the endpoints to respond and, when a review count was
// recorded, the review history to hold exactly that many reviews.
func (u Updater) verified(ctx context.Context, b Binding, o *Operation) error {
	for _, url := range []string{b.ManagementOrigin + "/assets/logo.svg", b.WebhookOrigin + "/health", b.Origin + "/assets/logo.svg"} {
		if e := u.Health(ctx, url); e != nil {
			return fmt.Errorf(checkFailed+"%s did not respond: %s", url, SafeDiagnostic(e))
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
		return fmt.Errorf(checkFailed+"could not count saved reviews: %s", SafeDiagnostic(e))
	}
	if count != *o.Reviews {
		return fmt.Errorf(checkFailed+"review history has %d reviews, but %d were recorded after pausing; inspect the database and its pre-update backup", count, *o.Reviews)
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
		// Resume's own condition, not a check: failureMessage labels it
		// with this step.
		e = errors.New("a CloudFormation stack is still changing")
	}
	if e == nil {
		e = u.reopen(ctx, st.Binding, &next, true)
	}
	if errors.Is(e, errResuming) {
		return later(recheck), nil
	}
	if e != nil {
		return StepOutput{}, e
	}
	o.Phase, o.Failure = "failed", "The update to "+o.Target.Version+" did not finish: not every stack is at the new version. The checks passed. Reviews were reopened; start the update again."
	if len(atRelease) == 3 {
		next.Binding.Installed, next.Binding.Version, next.Binding.Schema = o.Target.BundleID, o.Target.Version, o.Target.Schema
		next.Binding.ControllerDigest = o.Target.ControllerDigest
		next.Binding.AppRevision, next.Binding.AssetsRevision = install.StackRevision(stacks[1]), install.StackRevision(stacks[0])
		o.Phase, o.Failure = "complete", ""
	}
	_, e = u.save(ctx, st, next)
	if e == nil && next.AdmissionOpen && u.KickReplay != nil {
		if ke := u.KickReplay(ctx); ke != nil {
			slog.WarnContext(ctx, "lifecycle_kick_replay_failed", "operation", o.ID, "reason", SafeDiagnostic(ke))
		}
	}
	return StepOutput{Done: e == nil}, e
}

// fail records a failed step. Before Update, it waits for CloudFormation to
// finish planning and deletes the change sets Prepare made. A failed Apply
// first waits for the stacks to settle (outside the workflow, which cannot
// wait, reviews stay paused) and deletes its change sets; with every stack at
// the target, Check and Resume must still run. Otherwise reviews reopen only
// through reopen. A failed Check keeps reviews paused.
func (u Updater) fail(ctx context.Context, st, next State, message string, workflow bool) (StepOutput, error) {
	o := next.Operation
	if o.Phase != "running" {
		return StepOutput{Done: true}, nil
	}
	o.Updated = u.now()
	slog.ErrorContext(ctx, "lifecycle_update_failed", "operation", o.ID, "step", o.Step, "reason", message)
	if o.Step != "check" && o.Step != "resume" {
		// CloudFormation cannot delete a change set while creating it, so
		// the update is not finished, and reviews do not reopen, until every
		// change set of this attempt is created or gone. A change set whose
		// status cannot be read is not taken as created.
		if done, why := u.settled(ctx, st.Binding, o); !done {
			first := o.Cleanup.IsZero()
			if first {
				o.Cleanup = u.now()
			}
			if u.now().Sub(o.Cleanup) < cleanupLimit {
				if first {
					if _, e := u.save(ctx, st, next); e != nil {
						return StepOutput{}, e
					}
				}
				slog.DebugContext(ctx, "lifecycle_change_sets_unsettled", "operation", o.ID, "change_set", changeSetName(o), "reason", why)
				if workflow {
					return later(planRecheck), nil
				}
				return StepOutput{}, fmt.Errorf("%w (%s)", errSettling, why)
			}
			slog.ErrorContext(ctx, "lifecycle_change_sets_unsettled", "operation", o.ID, "change_set", changeSetName(o), "reason", why, "minutes", int(cleanupLimit.Minutes()))
			message += fmt.Sprintf(" MAR could not confirm within %d minutes that CloudFormation had finished creating this attempt's change sets (%s), so it may not have deleted them: in CloudFormation, delete change set %s from the MarAssets, MultiAgentReviewer and MultiAgentReviewerLifecycle stacks where it remains.", int(cleanupLimit.Minutes()), why, changeSetName(o))
		}
	}
	switch o.Step {
	case "check", "resume":
		o.Phase, o.Failure = "checks_failed", message+" Reviews stay paused."
	case "prepare", "pause", "backup":
		u.discard(ctx, st.Binding, o)
	case "apply":
		_, atRelease, settled, e := u.stacksAt(ctx, st.Binding, o.Target.BundleID)
		if e == nil && !settled && workflow {
			return later(recheck), nil // the stacks' status events end this wait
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
			return later(recheck), nil
		} else if e != nil {
			o.Phase, o.Failure = "checks_failed", message+" "+strings.TrimSuffix(e.Error(), ".")+". Reviews stay paused."
		}
	}
	_, e := u.save(ctx, st, next)
	if e == nil && !st.AdmissionOpen && next.AdmissionOpen && u.KickReplay != nil {
		if ke := u.KickReplay(ctx); ke != nil {
			slog.WarnContext(ctx, "lifecycle_kick_replay_failed", "operation", o.ID, "reason", SafeDiagnostic(ke))
		}
	}
	return StepOutput{Done: e == nil}, e
}

// cleanupLimit bounds how long failure handling keeps reviews paused while it
// waits for this attempt's change sets to be created or readable.
// CloudFormation created all three in about 83 seconds in a measured update.
// A change set left behind is clutter, not a hazard: MAR runs only the
// current attempt's recorded change sets, and each attempt uses new names.
const cleanupLimit = 5 * time.Minute

// errSettling is failure handling outside the workflow that must run again
// later: this attempt's change sets are still being created or unreadable.
var errSettling = errors.New("the update's change sets are still being created or could not be read; failure handling continues later")

// settled reports whether CloudFormation has finished creating each of this
// attempt's change sets on the three stacks, found by name whether or not the
// update recorded it. A change set that does not exist is finished; one whose
// status cannot be read is not. why names the first one that is not.
func (u Updater) settled(ctx context.Context, b Binding, o *Operation) (bool, string) {
	for _, stack := range []string{b.AssetsStack, b.AppStack, LifecycleStack} {
		out, e := u.Stacks.DescribeChangeSet(ctx, &cloudformation.DescribeChangeSetInput{StackName: aws.String(stack), ChangeSetName: aws.String(changeSetName(o))})
		var api smithy.APIError
		switch {
		case errors.As(e, &api) && api.ErrorCode() == "ChangeSetNotFound":
		case e != nil:
			return false, fmt.Sprintf("%s: its status could not be read: %s", stack, SafeDiagnostic(e))
		case out == nil:
			return false, stack + ": CloudFormation returned no status"
		case out.Status == ct.ChangeSetStatusCreatePending || out.Status == ct.ChangeSetStatusCreateInProgress:
			return false, fmt.Sprintf("%s: %s", stack, out.Status)
		}
	}
	return true, ""
}

// temporary reports an error that the AWS SDK classifies as throttling or
// retryable, which persisted through the SDK's own retries.
func temporary(e error) bool {
	return retry.IsErrorThrottles(retry.DefaultThrottles).IsErrorThrottle(e) == aws.TrueTernary ||
		retry.IsErrorRetryables(retry.DefaultRetryables).IsErrorRetryable(e) == aws.TrueTernary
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

// Interrupted handles the Step Functions event of an ended update execution.
// It records an execution that ended without reaching its own failure
// handling, for example when it was stopped in the AWS console. Then, as no
// workflow is left to wait for CloudFormation, it deletes this attempt's change
// sets once they are created: an ended execution never runs them, and its
// failure handling may have found them still being created.
//
// CloudFormation sends no event when it finishes creating a change set, so
// while one is still being created or unreadable this checks again every
// settleDelay for at most interruptedWait, which covers cleanupLimit, so one
// run normally finishes the update. If it still cannot, it returns an error:
// Lambda runs the function again for the same event, and the update page's
// Launched also continues the handling when it loads.
func (u Updater) Interrupted(ctx context.Context, execution, status string) error {
	limit := interruptedWait
	if d, ok := ctx.Deadline(); ok {
		limit = min(limit, time.Until(d)-time.Minute)
	}
	start, clock := time.Now(), u.now()
	for {
		e := u.interruptedOnce(ctx, execution, status)
		if !errors.Is(e, errSettling) || max(time.Since(start), u.now().Sub(clock))+settleDelay >= limit {
			return e
		}
		select {
		case <-ctx.Done():
			return e
		case <-time.After(settleDelay):
		}
	}
}

// interruptedWait bounds each Failure function run's wait for change sets:
// cleanupLimit and a margin, within the function's 14-minute timeout.
var interruptedWait = cleanupLimit + time.Minute

func (u Updater) interruptedOnce(ctx context.Context, execution, status string) error {
	if e := u.interrupted(ctx, execution, fmt.Sprintf("The update workflow stopped unexpectedly (%s)", status)); e != nil {
		return e
	}
	st, e := u.Store.Read(ctx)
	if e != nil {
		return e
	}
	o := st.Operation
	if o == nil || o.Execution != execution || o.Phase == "running" {
		return nil
	}
	if status == string(sfnt.ExecutionStatusSucceeded) || o.Step == "check" || o.Step == "resume" {
		// Update finished, so every change set was created before it, and
		// CloudFormation removed a stack's change sets once one of them ran.
		// Only a stack without changes keeps its (failed) change set; it is
		// deleted without waiting.
		u.discard(ctx, st.Binding, o)
		return nil
	}
	if done, why := u.settled(ctx, st.Binding, o); !done {
		if !o.Cleanup.IsZero() && u.now().Sub(o.Cleanup) >= cleanupLimit {
			return nil // the update's failure already says what may remain
		}
		return fmt.Errorf("%w (%s)", errSettling, why)
	}
	u.discard(ctx, st.Binding, o)
	return nil
}

func (u Updater) interrupted(ctx context.Context, execution, cause string) error {
	st, e := u.Store.Read(ctx)
	if e != nil || st.Operation == nil || st.Operation.Execution != execution || st.Operation.Phase != "running" {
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
func failureMessage(o Operation, in *StepError) string {
	step := o.Step
	label := stepLabel(step) + " failed: "
	if in == nil {
		return label + "the workflow reported no cause."
	}
	in = unwrapError(in)
	var lambdaError struct {
		Message string `json:"errorMessage"`
	}
	if json.Unmarshal([]byte(in.Cause), &lambdaError) == nil && lambdaError.Message != "" {
		message := strings.TrimSuffix(lambdaError.Message, ".") + "."
		// Prepare runs beside Pause and Back up, and their planning checks
		// belong to Update, so such errors already name their step.
		for _, l := range StepLabels {
			if strings.HasPrefix(message, l+" failed: ") {
				return message
			}
		}
		return label + message
	}
	var job struct {
		Build struct {
			BuildStatus string
			Phases      []struct{ PhaseType, PhaseStatus string }
		}
	}
	// The image job's own failure; Pause may be the update's step meanwhile.
	isJob := json.Unmarshal([]byte(in.Cause), &job) == nil && job.Build.BuildStatus != ""
	if isJob {
		label = StepLabels[0] + " failed: "
	}
	if isJob && job.Build.BuildStatus == "TIMED_OUT" {
		if slices.ContainsFunc(job.Build.Phases, func(p struct{ PhaseType, PhaseStatus string }) bool {
			return p.PhaseType == "QUEUED" && p.PhaseStatus == "TIMED_OUT"
		}) {
			return label + "the CodeBuild job that prepares the new version waited 5 minutes in CodeBuild's queue without starting. " + unchanged(&o) + " Start the update again later."
		}
		return label + fmt.Sprintf("the CodeBuild job that prepares the new version was still running after its %d-minute limit. %s Start the update again later; open the latest build of project MultiAgentReviewerLifecycle in CodeBuild for its log.", int(waitLimit.Minutes()), unchanged(&o))
	}
	if isJob {
		return label + "the CodeBuild job that prepares the new version's images did not succeed (" + in.Error + "). " + unchanged(&o) + " Open the latest build of project MultiAgentReviewerLifecycle in CodeBuild for its log, then start the update again."
	}
	// Prepare runs beside Pause and Back up, and the Parallel state's other
	// errors do not say which branch failed, so they name no step.
	if slices.Index(Steps, step) < slices.Index(Steps, "apply") {
		label = "The update failed: "
	}
	return label + in.Error + ". Open this update's execution in Step Functions for details."
}

// unwrapError finds the failed state's own error in the Parallel state's
// Catch output. Prepare, Pause and Back up fail inside its branches, and the
// Step Functions documentation does not say whether that Catch receives the
// branch's own Error and Cause or States.BranchFailed with them in Cause.
// So a Cause that holds another Error and Cause, possibly as a JSON-encoded
// string, is unwrapped; any other Cause is kept as it is.
func unwrapError(in *StepError) *StepError {
	out := *in
	for range 4 {
		var text string
		if json.Unmarshal([]byte(out.Cause), &text) == nil {
			out.Cause = text
			continue
		}
		var inner struct {
			Error *string `json:"Error"`
			Cause *string `json:"Cause"`
		}
		if json.Unmarshal([]byte(out.Cause), &inner) != nil || inner.Cause == nil {
			break
		}
		out.Cause = *inner.Cause
		if inner.Error != nil {
			out.Error = *inner.Error
		}
	}
	return &out
}

func (u Updater) stack(ctx context.Context, name string) (*ct.Stack, error) {
	out, e := u.Stacks.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: aws.String(name)})
	return stackFrom(name, out, e)
}

// stackFrom is DescribeStacks' answer for one stack, as page text.
func stackFrom(name string, out *cloudformation.DescribeStacksOutput, e error) (*ct.Stack, error) {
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
	if st.Operation.needsOperator() && c.Machine != operatorMachine {
		return errors.New("finish the move with the migrate-lambdas-to-zip command before starting another update")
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
	if st.Revision != revision || st.Operation == nil || st.Operation.Phase != "checks_failed" {
		return ErrStale
	}
	if st.Operation.operatorOwned() && c.Machine != operatorMachine {
		return errors.New("an operator is moving this installation to ZIP functions; run the migrate-lambdas-to-zip command again instead")
	}
	next := st
	o := *st.Operation
	next.Operation = &o
	o.Attempt++
	o.Phase, o.Step, o.Updated, o.Failure, o.Checked = "running", "check", c.now(), "", false
	if !o.Migrated {
		o.MigrationToken, o.MigrationTask = "", ""
	}
	o.Cleanup = time.Time{} // the earlier attempt's failure handling, now finished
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
	logctx.Phase(updateLogContext(ctx, o), "commit_update_admission")
	if e := c.Store.Save(ctx, st, next); e != nil {
		return e
	}
	input := map[string]any{"operation": o.ID}
	if checks {
		input["checks"] = true
	}
	logctx.Phase(updateLogContext(ctx, o), "launch_update_workflow")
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
	if o == nil || o.Phase != "running" || o.operatorOwned() || c.now().Sub(o.Updated) < launchGrace || c.SFN == nil {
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
	e = Updater{Store: c.Store, Stacks: c.Stacks, Now: c.Now}.interrupted(ctx, o.Execution, cause)
	if errors.Is(e, errSettling) {
		// Recorded as waiting for CloudFormation; a later page load, or the
		// Failure function's retry, finishes it. The page says so.
		return true, nil
	}
	return true, e
}

// RunPrepare is the update's CodeBuild job, run by the target release's
// worker: it downloads and verifies the accepted release, stages the Lambda
// packages the worker carries, then prepares every image in the private
// repository, all as first installation does.
func RunPrepare(ctx context.Context, cfg aws.Config, archives install.LambdaArchives, getenv func(string) string) error {
	size := func(key string) int64 { n, _ := strconv.ParseInt(getenv(key), 10, 64); return n }
	target := Candidate{
		Version: getenv("MAR_RELEASE_VERSION"), BundleID: getenv("MAR_BUNDLE_ID"),
		Release: ObjectRef{URL: getenv("MAR_RELEASE_URL"), SHA256: getenv("MAR_RELEASE_SHA256"), Bytes: size("MAR_RELEASE_BYTES")},
		Worker:  ObjectRef{URL: getenv("MAR_WORKER_URL"), SHA256: getenv("MAR_WORKER_SHA256"), Bytes: size("MAR_WORKER_BYTES")},
	}
	logctx.Phase(ctx, "load_update_release")
	bundle, e := Catalog{}.Bundle(ctx, target)
	if e != nil {
		return e
	}
	return prepareArtifacts(ctx, cfg, bundle, archives, getenv("MAR_ARTIFACTS_BUCKET"), getenv("MAR_EXPECTED_ACCOUNT"), getenv("MAR_REPOSITORY"), func(message string) error {
		slog.DebugContext(ctx, "lifecycle_prepare_progress", "message", message)
		return nil
	})
}

// prepareArtifacts copies a release's Lambda packages and images into the
// installation's own bucket and repository.
func prepareArtifacts(ctx context.Context, cfg aws.Config, bundle install.Bundle, archives install.LambdaArchives, bucket, account, repository string, progress func(string) error) error {
	logctx.Phase(ctx, "stage_update_lambda_code")
	if e := install.StageLambdaCode(ctx, s3.NewFromConfig(cfg), bucket, account, bundle, archives); e != nil {
		return e
	}
	logctx.Phase(ctx, "prepare_update_images")
	return install.PrepareImages(ctx, cfg, bundle, repository, progress)
}
