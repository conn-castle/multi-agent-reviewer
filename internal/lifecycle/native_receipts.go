package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	et "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	st "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

// NativeReceipt is the retained end of a task launched with a launch token in
// StartedBy (schema provisioning's SQL task), kept without TTL independently
// of ECS retention. Only the native-event adapter writes this partition.
type NativeReceipt struct {
	ARN, Cluster, Definition, StartedBy, Status string
	Group                                       string
	Succeeded                                   bool
}

func nativeKey(arn string) string { return "native/" + fingerprint(arn) }
func taskTokenKey(cluster, definition, token string) string {
	return "native-token/" + fingerprint(cluster+"\x00"+definition+"\x00"+token[:36])
}
func (a *AWS) retainNative(ctx context.Context, r NativeReceipt) error {
	key := nativeKey(r.ARN)
	var old NativeReceipt
	e := a.Store.get(ctx, key, &old)
	if e == nil {
		if fingerprint(old) != fingerprint(r) {
			return errors.New("native terminal receipt identity changed")
		}
	}
	if e != nil && !errors.Is(e, ErrMissing) {
		return e
	}
	if errors.Is(e, ErrMissing) {
		if e = a.Store.Record(ctx, key, r, nil); e != nil && !errors.Is(e, ErrStale) {
			return e
		}
	}

	if r.Cluster != "" && len(r.StartedBy) >= 36 {
		key = taskTokenKey(r.Cluster, r.Definition, r.StartedBy)
		e = a.Store.Record(ctx, key, r, nil)
		if errors.Is(e, ErrStale) {
			var prior NativeReceipt
			if e = a.Store.get(ctx, key, &prior); e != nil {
				return e
			}
			if prior.ARN != r.ARN {
				return errors.New("multiple tasks share one native launch identity")
			}
			return nil
		}
	}
	return e
}
func (a *AWS) receipt(ctx context.Context, arn string) (NativeReceipt, bool, error) {
	var r NativeReceipt
	e := a.Store.get(ctx, nativeKey(arn), &r)
	if errors.Is(e, ErrMissing) {
		return r, false, nil
	}
	return r, e == nil, e
}
func taskReceipt(t et.Task) NativeReceipt {
	r := NativeReceipt{Group: aws.ToString(t.Group), ARN: aws.ToString(t.TaskArn), Cluster: aws.ToString(t.ClusterArn), Definition: aws.ToString(t.TaskDefinitionArn), StartedBy: aws.ToString(t.StartedBy), Status: "STOPPED", Succeeded: len(t.Containers) > 0}
	for _, c := range t.Containers {
		if c.ExitCode == nil || aws.ToInt32(c.ExitCode) != 0 {
			r.Succeeded = false
		}
	}
	return r
}

// NativeEvent is invoked only by EventBridge through a private IAM target, never
// the browser. An event is a trigger to ask AWS, never evidence for closing a
// registration: each registration the event names is settled by the same rule
// Pause applies (settleExecution, settleTask). One that an event fails to
// close stays open harmlessly; Pause's own pass asks AWS again.
func (a *AWS) NativeEvent(ctx context.Context, event events.CloudWatchEvent) error {
	switch event.Source {
	case "aws.ecs":
		var t et.Task
		if json.Unmarshal(event.Detail, &t) != nil || aws.ToString(t.TaskArn) == "" {
			return errors.New("invalid ECS terminal event")
		}
		if aws.ToString(t.LastStatus) != "STOPPED" {
			return errors.New("ECS task event is not terminal")
		}
		var failures []error
		startedBy := aws.ToString(t.StartedBy)
		if len(startedBy) >= 36 {
			// Schema provisioning reads this end of a task it launched with a
			// launch token, after ECS may have forgotten the task.
			failures = append(failures, a.retainNative(ctx, taskReceipt(t)))
		}
		if group := aws.ToString(t.Group); group != "" {
			// Workflow tasks carry their execution ARN as Group.
			w, open, e := a.Store.Barrier().Writer(ctx, maintenance.ExecutionWriterID(group))
			if e == nil && open && w.LaunchState != "prepared" {
				e = matchesExecution(w, group)
				if e == nil {
					_, e = a.settleExecution(ctx, w, &t, nil)
				}
			}
			failures = append(failures, e)
		}
		if len(startedBy) >= 36 {
			// Only a launch token can name a directly launched task's registration.
			writers, e := a.Store.Barrier().TaskWriters(ctx)
			failures = append(failures, e)
			for _, w := range writers {
				if w.Kind == "ecs-request" && w.LaunchState != "prepared" && len(w.Token) >= 36 && w.Token[:36] == startedBy {
					_, e = a.settleTask(ctx, w, &t)
					failures = append(failures, e)
				}
			}
		}
		return joinFailures(failures...)
	case "aws.states":
		var d struct {
			ExecutionARN string `json:"executionArn"`
			Status       string `json:"status"`
			RedriveCount int32  `json:"redriveCount"`
		}
		if json.Unmarshal(event.Detail, &d) != nil || d.ExecutionARN == "" {
			return errors.New("invalid execution terminal event")
		}
		switch d.Status {
		case "SUCCEEDED", "FAILED", "TIMED_OUT", "ABORTED":
		default:
			return errors.New("execution event is not terminal")
		}
		w, open, e := a.Store.Barrier().Writer(ctx, maintenance.ExecutionWriterID(d.ExecutionARN))
		if e != nil || !open || w.LaunchState == "prepared" {
			return e
		}
		if e = matchesExecution(w, d.ExecutionARN); e != nil {
			return e
		}
		_, e = a.settleExecution(ctx, w, nil, &d.RedriveCount)
		return e
	}
	return errors.New("unsupported native event source")
}

func matchesExecution(w maintenance.Writer, execution string) error {
	if w.Kind != "sfn" || w.Native != execution {
		return fmt.Errorf("registration %s does not belong to workflow %s; inspect it in the lifecycle table", w.ID, execution)
	}
	return nil
}

// settleExecution applies the rule to a workflow registration: it is closed
// when AWS's current answer shows nothing running under it. A RUNNING or
// PENDING_REDRIVE execution is left alone, and so is one Step Functions does
// not show while its launch is recent. Otherwise its tasks (Group is the
// execution ARN) are read from the review cluster: with none running the
// registration is finished, and a task still running is stopped. A redrive
// reuses the ARN and Group, so the status is read again right before each
// stop and before finishing. What a finished registration does and does not
// fence is in docs/browser-upgrades.md.
//
// stopped is the task of a STOPPED event: in the review cluster it counts as
// stopped even while DescribeTasks lags. redrive is the redrive count of a
// Step Functions end event: a read showing an earlier run, or this run still
// running, lags and is an error so that the event is delivered again; a read
// of a later run makes the event stale, and nothing is done.
func (a *AWS) settleExecution(ctx context.Context, w maintenance.Writer, stopped *et.Task, redrive *int32) (bool, error) {
	execution := w.Native
	first, exists, e := a.execution(ctx, execution)
	if e != nil {
		return false, statusUnreadable(execution, e)
	}
	if !exists && (w.LaunchState == "pending" || w.LaunchState == "uncertain") {
		return false, fmt.Errorf("Step Functions reports no execution %s, and the reply to its launch was lost, so MAR cannot tell whether it started; registration %s stays open. Inspect that registration and its saved launch_request in the lifecycle table", execution, w.ID)
	}
	if !exists && recent(w) {
		// Step Functions may not show the execution yet. An end event does
		// not wait for it: Pause's own re-check settles the registration.
		return false, nil
	}
	if exists && redrive != nil && aws.ToInt32(first.RedriveCount) > *redrive {
		return false, nil
	}
	if exists && redrive != nil && aws.ToInt32(first.RedriveCount) < *redrive {
		return false, fmt.Errorf("Step Functions still reports an earlier run of workflow %s than its end event; the event is delivered again", execution)
	}
	if exists && !running(first.Status) && !ended(first.Status) {
		return false, unknownStatus(execution, first.Status)
	}
	if exists && running(first.Status) {
		if redrive != nil {
			return false, fmt.Errorf("Step Functions still reports workflow %s running after its end event; the event is delivered again", execution)
		}
		return false, nil
	}
	failed := func(action string, e error) error {
		return fmt.Errorf("could not %s for workflow %s, which has ended (%s); Pause finishes it once ECS answers. Start the update again; if this repeats, check ECS and the lifecycle roles' ecs:ListTasks, ecs:DescribeTasks and ecs:StopTask permissions", action, execution, SafeDiagnostic(e))
	}
	cluster, e := a.reviewCluster(ctx)
	if e != nil {
		return false, fmt.Errorf("could not find the review cluster for workflow %s (%s); Pause finishes it once the cluster is known. Start the update again; if this repeats, check the SSM parameter /multi-agent-reviewer/hosted/outputs and the lifecycle roles' ssm:GetParameter permission", execution, SafeDiagnostic(e))
	}
	skip := a.eventTask(stopped, cluster)
	tasks, incomplete, later, e := a.tasksOf(ctx, cluster, skip, func(t et.Task) bool { return aws.ToString(t.Group) == execution })
	if e != nil {
		return false, failed("read the review cluster's tasks", e)
	}
	open := incomplete || later
	var stop []string
	for _, t := range tasks {
		arn := aws.ToString(t.TaskArn)
		if aws.ToString(t.LastStatus) == "STOPPED" {
			continue
		}
		open = true
		if aws.ToString(t.DesiredStatus) != "STOPPED" {
			stop = append(stop, arn)
		}
	}
	if !open {
		// A redrive can start while the cluster is read, before ECS lists its
		// first task.
		if same, e := a.unchanged(ctx, execution, exists, first); !same {
			return false, e
		}
		return a.finish(ctx, w)
	}
	if len(stop) == 0 {
		return false, nil
	}
	reason := "MAR: workflow " + execution[strings.LastIndex(execution, ":")+1:] + " has ended"
	var failures []error
	for _, arn := range stop {
		same, e := a.unchanged(ctx, execution, exists, first)
		if !same {
			failures = append(failures, e)
			break
		}
		logctx.StopTaskRequested(ctx, "workflow_ended", arn)
		if _, e := a.ECS.StopTask(ctx, &ecs.StopTaskInput{Cluster: aws.String(cluster), Task: aws.String(arn), Reason: aws.String(reason)}); e != nil {
			failures = append(failures, failed("stop task "+arn, e))
		}
	}
	return false, joinFailures(failures...)
}

// settleTask applies the rule to a directly launched task registration
// (ecs-request; ecs from earlier releases, whose Native is the task ARN). A
// task that is running is legitimate work: it is waited for, never stopped.
// ECS not showing the task finishes the registration only once its launch is
// no longer recent.
// stopped is the task of a STOPPED event, counted as stopped if it is in the
// registration's cluster.
func (a *AWS) settleTask(ctx context.Context, w maintenance.Writer, stopped *et.Task) (bool, error) {
	cluster, arn := w.Native, w.TaskARN
	if w.Kind == "ecs" {
		c, e := a.reviewCluster(ctx)
		if e != nil {
			return false, fmt.Errorf("could not find the review cluster for task registration %s (%s); check the SSM parameter /multi-agent-reviewer/hosted/outputs and the lifecycle roles' ssm:GetParameter permission", w.ID, SafeDiagnostic(e))
		}
		cluster, arn = c, w.Native
	}
	failed := func(action string, e error) error {
		return fmt.Errorf("could not %s for task registration %s (%s); Pause finishes it once ECS answers. Start the update again; if this repeats, check ECS and the lifecycle roles' ecs:ListTasks and ecs:DescribeTasks permissions", action, w.ID, SafeDiagnostic(e))
	}
	skip := a.eventTask(stopped, cluster)
	if arn != "" {
		// A known ARN confirms the launch whatever launch_state says: ECS
		// returned it, or the task recorded it at entry once DescribeTasks
		// matched its launch token (AuthorizeTask). So a task that ECS no
		// longer has has ended, and the registration is finished.
		if skip == arn {
			return a.finish(ctx, w)
		}
		described, missing, e := a.describeTasks(ctx, cluster, []string{arn})
		if e != nil {
			return false, failed("describe task "+arn, e)
		}
		if len(missing) > 0 {
			listed, e := a.clusterTasks(ctx, cluster)
			if e != nil {
				return false, failed("list the cluster's tasks", e)
			}
			for _, id := range listed {
				if id == arn {
					return false, failed("describe task "+arn, errors.New("ECS lists but cannot describe "+arn))
				}
			}
			if recent(w) {
				// Unless the launch is so recent that ECS may not show the
				// task yet.
				return false, nil
			}
			return a.finish(ctx, w) // ECS no longer has it.
		}
		if aws.ToString(described[0].LastStatus) != "STOPPED" {
			return false, nil
		}
		return a.finish(ctx, w)
	}
	if len(w.Token) < 36 {
		return false, fmt.Errorf("task registration %s has no launch token", w.ID)
	}
	ours := func(t et.Task) bool {
		return aws.ToString(t.StartedBy) == w.Token[:36] && aws.ToString(t.TaskDefinitionArn) == w.Definition
	}
	if skip != "" && !ours(*stopped) {
		skip = ""
	}
	if skip != "" {
		// ECS named this launch's task (one RunTask under one client token).
		// Keep its identity before reading the cluster, so that a later pass
		// settles it by ARN even if this read fails and ECS then forgets the
		// task.
		if e := a.Store.Barrier().TaskLaunched(ctx, w.ID, skip); e != nil {
			return false, e
		}
	}
	tasks, incomplete, later, e := a.tasksOf(ctx, cluster, skip, ours)
	if e != nil {
		return false, failed("read the cluster's tasks", e)
	}
	found := map[string]bool{}
	if skip != "" {
		found[skip] = true
	}
	open := incomplete || later
	for _, t := range tasks {
		id := aws.ToString(t.TaskArn)
		if !found[id] && aws.ToString(t.LastStatus) != "STOPPED" {
			open = true
		}
		found[id] = true
	}
	if len(found) == 1 && !incomplete {
		// ECS showed this launch's one task (one RunTask under one client
		// token), on the first listing or a later one, and described every
		// task it listed. Keep the task's identity, also while it runs: a later
		// pass then describes it by ARN after it has left the listings, and
		// once the registration is finished an exact re-entry of its launch
		// returns this ARN instead of launching again.
		for id := range found {
			if e := a.Store.Barrier().TaskLaunched(ctx, w.ID, id); e != nil {
				return false, e
			}
		}
	}
	if open {
		return false, nil
	}
	if len(found) == 0 && (w.LaunchState == "pending" || w.LaunchState == "uncertain") {
		return false, fmt.Errorf("ECS shows no task launched by registration %s (cluster %s, task definition %s), and the reply to its launch was lost, so MAR cannot tell whether it started; the registration stays open. Inspect it and its saved launch_request in the lifecycle table", w.ID, cluster, w.Definition)
	}
	if len(found) == 0 && recent(w) {
		return false, nil // ECS may not show the task yet.
	}
	return a.finish(ctx, w)
}

// unchanged reads a workflow's status again and reports whether it is still the
// same ended run the first read showed (first is nil when Step Functions had
// nothing by that ARN). A failed read or an unknown status is an error.
func (a *AWS) unchanged(ctx context.Context, execution string, exists bool, first *sfn.DescribeExecutionOutput) (bool, error) {
	now, stillExists, e := a.execution(ctx, execution)
	if e != nil {
		return false, statusUnreadable(execution, e)
	}
	if stillExists && !running(now.Status) && !ended(now.Status) {
		return false, unknownStatus(execution, now.Status)
	}
	if stillExists != exists || stillExists && (running(now.Status) || aws.ToInt32(now.RedriveCount) != aws.ToInt32(first.RedriveCount)) {
		return false, nil
	}
	return true, nil
}

// launchVisibility is MAR's cutoff for believing that AWS has no launch it
// accepted. It is the backoff ECS recommends for reads after RunTask, "up to
// about five minutes" (RunTask API reference), not a guarantee; Step Functions
// documents DescribeExecution as eventually consistent without a figure, so
// the same cutoff serves both. A launch AWS still does not show after it is
// treated as ended, and its tasks are then refused.
const launchVisibility = 5 * time.Minute

// recent reports that AWS accepted w's launch so recently that its answer
// that it has no such execution or task may not be final yet. Such an
// absence is not believed: the registration stays open, and Pause asks again.
// Time is never evidence that something ended. The bound runs from when MAR
// learned that AWS accepted the launch (launched_at: the launcher received
// AWS's reply, or the task's ARN was recorded), which is no earlier
// than AWS accepted it; a registration without it (written by an earlier
// release) uses started, written when the launch was registered. A
// registration with neither reads as 1970 and so counts as old.
func recent(w maintenance.Writer) bool {
	return time.Since(time.Unix(max(w.Started, w.LaunchedAt), 0)) < launchVisibility
}

func (a *AWS) finish(ctx context.Context, w maintenance.Writer) (bool, error) {
	if e := a.Store.Barrier().Finish(ctx, w.ID); e != nil {
		return false, e
	}
	return true, nil
}

// execution reads a workflow's current status. exists is false when Step
// Functions has nothing by that ARN: it ended and is past retention, its
// state machine was replaced, or a recent launch is not visible yet.
func (a *AWS) execution(ctx context.Context, arn string) (out *sfn.DescribeExecutionOutput, exists bool, err error) {
	out, err = a.SFN.DescribeExecution(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(arn)})
	var gone *st.ExecutionDoesNotExist
	switch {
	case errors.As(err, &gone):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	case out == nil:
		return nil, false, errors.New("empty Step Functions response")
	}
	return out, true, nil
}

func running(s st.ExecutionStatus) bool {
	return s == st.ExecutionStatusRunning || s == st.ExecutionStatusPendingRedrive
}
func ended(s st.ExecutionStatus) bool {
	switch s {
	case st.ExecutionStatusSucceeded, st.ExecutionStatusFailed, st.ExecutionStatusTimedOut, st.ExecutionStatusAborted:
		return true
	}
	return false
}
func unknownStatus(arn string, s st.ExecutionStatus) error {
	return fmt.Errorf("Step Functions reports workflow %s in status %q, which MAR does not know as running or ended; its registration stays open. Inspect the workflow in Step Functions", arn, string(s))
}

// eventTask is the ARN of a STOPPED event's task if that task is in cluster
// (a name or ARN), and "" otherwise.
func (a *AWS) eventTask(stopped *et.Task, cluster string) string {
	if stopped == nil || aws.ToString(stopped.ClusterArn) != clusterARN(a.Config.Region, a.Cache.Account, cluster) {
		return ""
	}
	return aws.ToString(stopped.TaskArn)
}

// statusUnreadable is the owner-visible failure to read a workflow's status.
func statusUnreadable(arn string, e error) error {
	return fmt.Errorf("could not read the status of workflow %s (%s); Pause finishes it once Step Functions answers. Start the update again; if this repeats, check Step Functions and the lifecycle roles' states:DescribeExecution permission", arn, SafeDiagnostic(e))
}

// tasksOf reads the cluster's tasks from ECS now and returns those for which
// ours is true. skip, the task of the STOPPED event being handled, is neither
// described nor returned. A task that ECS reports MISSING is gone only if a
// second listing no longer shows it. incomplete reports that the second
// listing showed a task, not in the first, that ECS could not describe, so
// tasks may lack one of ours; later reports that it showed a task of ours that
// the first did not. Either keeps the caller's registration open for this pass.
func (a *AWS) tasksOf(ctx context.Context, cluster, skip string, ours func(et.Task) bool) (tasks []et.Task, incomplete, later bool, err error) {
	listed, e := a.clusterTasks(ctx, cluster)
	if e != nil {
		return nil, false, false, e
	}
	var first []string
	for _, arn := range listed {
		if arn != skip {
			first = append(first, arn)
		}
	}
	described, missing, e := a.describeTasks(ctx, cluster, first)
	if e != nil {
		return nil, false, false, e
	}
	if len(missing) > 0 {
		again, e := a.clusterTasks(ctx, cluster)
		if e != nil {
			return nil, false, false, e
		}
		seen, present := map[string]bool{skip: true}, map[string]bool{}
		for _, arn := range first {
			seen[arn] = true
		}
		var fresh []string
		for _, arn := range again {
			present[arn] = true
			if !seen[arn] {
				fresh = append(fresh, arn)
			}
		}
		var still []string
		for _, arn := range missing {
			if present[arn] {
				still = append(still, arn)
			}
		}
		if len(still) > 0 {
			return nil, false, false, errors.New("ECS lists but cannot describe " + strings.Join(still, ", "))
		}
		more, unknown, e := a.describeTasks(ctx, cluster, fresh)
		if e != nil {
			return nil, false, false, e
		}
		incomplete = len(unknown) > 0
		for _, t := range more {
			if ours(t) {
				later = true
			}
		}
		described = append(described, more...)
	}
	for _, t := range described {
		if ours(t) {
			tasks = append(tasks, t)
		}
	}
	return tasks, incomplete, later, nil
}

// describeTasks describes the tasks in batches of 100. Every task must be
// accounted for: one that ECS reports MISSING is returned in missing; any
// other failure, or a task the reply omits, is an error.
func (a *AWS) describeTasks(ctx context.Context, cluster string, arns []string) (tasks []et.Task, missing []string, err error) {
	for start := 0; start < len(arns); start += 100 {
		batch := arns[start:min(start+100, len(arns))]
		out, e := a.ECS.DescribeTasks(ctx, &ecs.DescribeTasksInput{Cluster: aws.String(cluster), Tasks: batch})
		if e == nil && out == nil {
			e = errors.New("empty ECS response")
		}
		if e != nil {
			return nil, nil, e
		}
		var problems []string
		accounted := map[string]bool{}
		for _, f := range out.Failures {
			arn := aws.ToString(f.Arn)
			accounted[arn] = true
			if aws.ToString(f.Reason) == "MISSING" {
				missing = append(missing, arn)
				continue
			}
			problems = append(problems, fmt.Sprintf("ECS reported %s for %s", aws.ToString(f.Reason), arn))
		}
		for _, t := range out.Tasks {
			accounted[aws.ToString(t.TaskArn)] = true
		}
		for _, arn := range batch {
			if !accounted[arn] {
				problems = append(problems, "ECS did not describe "+arn)
			}
		}
		if len(problems) > 0 {
			return nil, nil, errors.New(strings.Join(problems, "; "))
		}
		tasks = append(tasks, out.Tasks...)
	}
	return tasks, missing, nil
}

// clusterTasks lists the cluster's tasks: desired RUNNING first, then desired
// STOPPED (which includes tasks still stopping), so a task whose desired
// status changes between the two listings is seen in one of them.
func (a *AWS) clusterTasks(ctx context.Context, cluster string) ([]string, error) {
	var arns []string
	seen := map[string]bool{}
	for _, status := range []et.DesiredStatus{et.DesiredStatusRunning, et.DesiredStatusStopped} {
		in := &ecs.ListTasksInput{Cluster: aws.String(cluster), DesiredStatus: status}
		for {
			out, e := a.ECS.ListTasks(ctx, in)
			if e == nil && out == nil {
				e = errors.New("empty ECS response")
			}
			if e != nil {
				return nil, e
			}
			for _, arn := range out.TaskArns {
				if !seen[arn] {
					seen[arn] = true
					arns = append(arns, arn)
				}
			}
			if aws.ToString(out.NextToken) == "" {
				break
			}
			in.NextToken = out.NextToken
		}
	}
	return arns, nil
}

// reviewCluster is the cluster every registered workflow (reviews and
// model-catalog refreshes) launches its tasks in.
func (a *AWS) reviewCluster(ctx context.Context) (string, error) {
	if cluster := os.Getenv("MAR_LIFECYCLE_CLUSTER"); cluster != "" {
		return cluster, nil
	}
	var hosted struct {
		Cluster string `json:"clusterName"`
	}
	if e := a.parameter(ctx, "/multi-agent-reviewer/hosted/outputs", &hosted); e != nil {
		return "", e
	}
	if hosted.Cluster == "" {
		return "", errors.New("hosted outputs name no review cluster")
	}
	return hosted.Cluster, nil
}

// observeStoppedTask reports whether a schema provisioning task has stopped,
// from its retained receipt or, while ECS still has the task, from ECS.
func (a *AWS) observeStoppedTask(ctx context.Context, cluster, arn string) (NativeReceipt, bool, error) {
	if r, ok, e := a.receipt(ctx, arn); e != nil || ok {
		return r, ok, e
	}
	out, e := a.ECS.DescribeTasks(ctx, &ecs.DescribeTasksInput{Cluster: aws.String(cluster), Tasks: []string{arn}})
	if e != nil {
		return NativeReceipt{}, false, e
	}
	if out == nil || len(out.Failures) > 0 || len(out.Tasks) != 1 {
		return NativeReceipt{}, false, errors.New("native task termination has no retained receipt; inspect the saved launch identity")
	}
	if aws.ToString(out.Tasks[0].LastStatus) != "STOPPED" {
		return NativeReceipt{}, false, nil
	}
	r := taskReceipt(out.Tasks[0])
	r.ARN = arn
	return r, true, nil
}
func clusterARN(region, account, cluster string) string {
	if strings.HasPrefix(cluster, "arn:") {
		return cluster
	}
	return "arn:aws:ecs:" + region + ":" + account + ":cluster/" + cluster
}
