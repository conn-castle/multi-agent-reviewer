package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsarn "github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	et "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	st "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/taskproof"
)

// NativeReceipt is retained without TTL, independently of ECS/SFN retention.
// Only the retained native-event adapter can write this partition.
type NativeReceipt struct {
	ARN, Cluster, Definition, StartedBy, Status string
	Group                                       string
	Attempts                                    []NativeAttempt
	CoverageVersion                             int
	Input                                       string
	Tasks                                       []string
	Scheduled                                   int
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
func (a *AWS) retainTask(ctx context.Context, t et.Task) error {
	if aws.ToString(t.LastStatus) != "STOPPED" || aws.ToString(t.TaskArn) == "" {
		return errors.New("task has no terminal native receipt")
	}
	r := NativeReceipt{Group: aws.ToString(t.Group), ARN: aws.ToString(t.TaskArn), Cluster: aws.ToString(t.ClusterArn), Definition: aws.ToString(t.TaskDefinitionArn), StartedBy: aws.ToString(t.StartedBy), Status: "STOPPED", Succeeded: len(t.Containers) > 0}
	for _, c := range t.Containers {
		if c.ExitCode == nil || aws.ToInt32(c.ExitCode) != 0 {
			r.Succeeded = false
		}
	}
	return a.retainNative(ctx, r)
}

// NativeEvent is invoked only by EventBridge through a private IAM target, never
// the browser. Terminal execution history is captured while SFN still retains it.
func (a *AWS) NativeEvent(ctx context.Context, event events.CloudWatchEvent) error {
	switch event.Source {
	case "aws.ecs":
		var t et.Task
		if json.Unmarshal(event.Detail, &t) != nil {
			return errors.New("invalid ECS terminal event")
		}
		if e := a.retainTask(ctx, t); e != nil {
			return e
		}
		return a.reapNativeWriters(ctx)
	case "aws.states":
		var d struct {
			ExecutionARN string `json:"executionArn"`
			Status       string `json:"status"`
		}
		if json.Unmarshal(event.Detail, &d) != nil || d.ExecutionARN == "" {
			return errors.New("invalid execution terminal event")
		}
		switch d.Status {
		case "SUCCEEDED", "FAILED", "TIMED_OUT", "ABORTED":
		default:
			return errors.New("execution event is not terminal")
		}
		r := NativeReceipt{ARN: d.ExecutionARN, Status: d.Status, Succeeded: d.Status == "SUCCEEDED", CoverageVersion: 1}
		in := &sfn.GetExecutionHistoryInput{ExecutionArn: aws.String(r.ARN), IncludeExecutionData: aws.Bool(true), MaxResults: 1000}
		var history []st.HistoryEvent
		for {
			out, e := a.SFN.GetExecutionHistory(ctx, in)
			if e != nil {
				return e
			}
			if out == nil {
				return errors.New("execution history is empty")
			}
			history = append(history, out.Events...)
			if aws.ToString(out.NextToken) == "" {
				break
			}
			in.NextToken = out.NextToken
		}
		if e := r.projectHistory(history); e != nil {
			return e
		}
		if e := a.retainNative(ctx, r); e != nil {
			return e
		}
		return a.reapNativeWriters(ctx)
	}
	return errors.New("unsupported native event source")
}
func (a *AWS) executionTerminated(ctx context.Context, arn string) (bool, error) {
	r, found, e := a.receipt(ctx, arn)
	if e != nil {
		return false, e
	}
	if !found {
		out, e := a.SFN.DescribeExecution(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(arn)})
		if e != nil {
			return false, e
		}
		if out == nil {
			return false, errors.New("execution identity is missing")
		}
		if out.Status == st.ExecutionStatusRunning || out.Status == st.ExecutionStatusPendingRedrive {
			return false, nil
		}
		detail, _ := json.Marshal(map[string]string{"executionArn": arn, "status": string(out.Status)})
		if e = a.NativeEvent(ctx, events.CloudWatchEvent{Source: "aws.states", Detail: detail}); e != nil {
			return false, e
		}
		r, _, e = a.receipt(ctx, arn)
		if e != nil {
			return false, e
		}
	}
	return a.executionTasksStopped(ctx, r, true)
}

func (a *AWS) stoppedTask(ctx context.Context, cluster, arn string) (NativeReceipt, bool, error) {
	return a.observeStoppedTask(ctx, cluster, arn, true)
}
func (a *AWS) observeStoppedTask(ctx context.Context, cluster, arn string, persist bool) (NativeReceipt, bool, error) {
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
	if !persist {
		t := out.Tasks[0]
		r := NativeReceipt{Group: aws.ToString(t.Group), ARN: arn, Cluster: aws.ToString(t.ClusterArn), Definition: aws.ToString(t.TaskDefinitionArn), StartedBy: aws.ToString(t.StartedBy), Status: "STOPPED", Succeeded: len(t.Containers) > 0}
		for _, c := range t.Containers {
			if c.ExitCode == nil || aws.ToInt32(c.ExitCode) != 0 {
				r.Succeeded = false
			}
		}
		return r, true, nil
	}
	if e = a.retainTask(ctx, out.Tasks[0]); e != nil {
		return NativeReceipt{}, false, e
	}
	r, ok, e := a.receipt(ctx, arn)
	return r, ok, e
}
func clusterARN(region, account, cluster string) string {
	if strings.HasPrefix(cluster, "arn:") {
		return cluster
	}
	return "arn:aws:ecs:" + region + ":" + account + ":cluster/" + cluster
}

// Terminal events retire registrations promptly, independent of an update.
// Missing receipts remain registered; absence is never termination evidence.
func (a *AWS) reapNativeWriters(ctx context.Context) error {
	writers, e := a.Store.Barrier().Writers(ctx)
	if e != nil {
		return e
	}
	for _, w := range writers {
		done := false
		switch w.Kind {
		case "sfn":
			r, ok, e := a.receipt(ctx, w.Native)
			if e != nil {
				return e
			}
			if !ok {
				continue
			}
			done, e = a.executionTasksStopped(ctx, r, false)
			if e != nil {
				return e
			}
		case "ecs-request":
			var r NativeReceipt
			e := a.Store.get(ctx, taskTokenKey(clusterARN(a.Config.Region, a.Cache.Account, w.Native), w.Definition, w.Token), &r)
			if e != nil && !errors.Is(e, ErrMissing) {
				return e
			}
			done = e == nil
			if done {
				if e = a.Store.Barrier().TaskLaunched(ctx, w.ID, r.ARN); e != nil {
					return e
				}
			}
		}
		if done {
			if e = a.Store.Barrier().Finish(ctx, w.ID); e != nil {
				return e
			}
		}
	}
	return nil
}

// A private helper's before-effect request is retained in the operation. Its
// authoritative rejection receipt is independent of control revision so a
// concurrent Cancel cannot lose a no-launch response.
type taskRejection struct{ Request, Code string }

func (a *AWS) retainTaskRejection(ctx context.Context, request, code string) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	record := taskRejection{Request: request, Code: code}
	e := a.Store.Record(cleanup, "native-rejection/"+fingerprint(request), record, nil)
	if !errors.Is(e, ErrStale) {
		return e
	}
	var old taskRejection
	if e = a.Store.get(cleanup, "native-rejection/"+fingerprint(request), &old); e != nil {
		return e
	}
	if old != record {
		return errors.New("native rejection receipt differs from retained request")
	}
	return nil
}
func (a *AWS) taskLaunchRejected(ctx context.Context, request string) (bool, error) {
	var record taskRejection
	e := a.Store.get(ctx, "native-rejection/"+fingerprint(request), &record)
	if errors.Is(e, ErrMissing) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	if record.Request != request || record.Code == "" {
		return false, errors.New("native rejection receipt identity is invalid")
	}
	return true, nil
}

// NativeAttempt preserves the upper bound and provenance of each ECS API attempt.
// A missing/truncated payload is never interpreted as a no-task response.
type NativeAttempt struct {
	ID      int64
	Count   int
	NoTasks bool
	Tasks   []string
}

func (r *NativeReceipt) projectHistory(history []st.HistoryEvent) error {
	previous := map[int64]int64{}
	attempts := map[int64]int{}
	sort.Slice(history, func(i, j int) bool { return history[i].Id < history[j].Id })
	for _, ev := range history {
		previous[ev.Id] = ev.PreviousEventId
		if x := ev.ExecutionStartedEventDetails; x != nil {
			r.Input = aws.ToString(x.Input)
		}
		if x := ev.TaskScheduledEventDetails; x != nil && aws.ToString(x.ResourceType) == "ecs" {
			attempt := NativeAttempt{ID: ev.Id}
			var parameters *struct {
				Count *int
			}
			if json.Unmarshal([]byte(aws.ToString(x.Parameters)), &parameters) == nil && parameters != nil {
				attempt.Count = 1 // RunTask's documented default, from valid API parameters.
				if parameters.Count != nil {
					attempt.Count = *parameters.Count
				}
			}
			attempts[ev.Id] = len(r.Attempts)
			r.Attempts = append(r.Attempts, attempt)
			r.Scheduled++
		}
		var output *string
		var details *st.HistoryEventExecutionDataDetails
		submitted, failed := false, false
		if x := ev.TaskSubmittedEventDetails; x != nil && aws.ToString(x.ResourceType) == "ecs" {
			output, details, submitted = x.Output, x.OutputDetails, true
		}
		if x := ev.TaskSubmitFailedEventDetails; x != nil && aws.ToString(x.ResourceType) == "ecs" {
			// Only the optimized integration's actual RunTask response can prove
			// capacity rejection. A named TaskSubmitFailed/timeout alone cannot.
			if aws.ToString(x.Error) == "AmazonECS.Unknown" {
				output, failed = x.Cause, true
			}
		}
		if !submitted && !failed {
			continue
		}
		parent := ev.PreviousEventId
		for parent != 0 {
			if _, ok := attempts[parent]; ok {
				break
			}
			parent = previous[parent]
		}
		index, ok := attempts[parent]
		if !ok {
			return fmt.Errorf("ECS history event %d has no scheduled attempt", ev.Id)
		}
		attempt := &r.Attempts[index]
		// GetExecutionHistory never truncates API output (only CloudWatch logs
		// can). Refuse an unexpected flag; do not infer identities elsewhere.
		if details != nil && details.Truncated {
			return fmt.Errorf("ECS submitted API payload is truncated for attempt %d; preserve maintenance and inspect execution diagnostics", attempt.ID)
		}
		var payload struct {
			Tasks []struct {
				ARN string `json:"TaskArn"`
			}
			Failures []struct{ ARN, Reason, Detail string }
		}
		if json.Unmarshal([]byte(aws.ToString(output)), &payload) != nil {
			if submitted {
				return fmt.Errorf("ECS submitted API payload is invalid for attempt %d; preserve maintenance and inspect execution diagnostics", attempt.ID)
			}
			continue
		}
		for _, task := range payload.Tasks {
			identity, parseErr := awsarn.Parse(task.ARN)
			if parseErr != nil || identity.Service != "ecs" || identity.Region == "" || identity.AccountID == "" || !strings.HasPrefix(identity.Resource, "task/") || strings.TrimPrefix(identity.Resource, "task/") == "" {
				return errors.New("execution submitted task identity is invalid")
			}
			attempt.Tasks = append(attempt.Tasks, task.ARN)
			r.Tasks = append(r.Tasks, task.ARN)
		}
		// With one requested task, an explicit failures-only response is a
		// definitive capacity rejection. Mixed or malformed responses stay held.
		failuresKnown := len(payload.Failures) > 0
		for _, failure := range payload.Failures {
			if failure.ARN == "" && failure.Reason == "" {
				failuresKnown = false
			}
		}
		attempt.NoTasks = len(payload.Tasks) == 0 && failuresKnown && attempt.Count == 1
		if submitted && !attempt.NoTasks && (attempt.Count <= 0 || len(attempt.Tasks) != attempt.Count) {
			return fmt.Errorf("ECS submitted API task identities are incomplete for attempt %d; preserve maintenance and inspect execution diagnostics", attempt.ID)
		}
	}
	return nil
}

func (a *AWS) executionTasksStopped(ctx context.Context, r NativeReceipt, observe bool) (bool, error) {
	var historyStopped map[string]bool
	var historyErr error
	historyRead := false
	var hosted struct {
		Cluster string `json:"clusterName"`
		Bucket  string `json:"bucket"`
	}
	var hostedErr error
	hostedRead := false
	// Alternate evidence proves only termination of an already covered child.
	// It must never be promoted to a native-event receipt or launch identity.
	stopped := func(arn string) (bool, error) {
		done, liveErr := a.taskStopped(ctx, arn)
		if liveErr == nil {
			return done, nil
		}
		if !hostedRead {
			observed := hosted
			hostedErr = a.parameter(ctx, "/multi-agent-reviewer/hosted/outputs", &observed)
			hostedRead = hostedErr == nil
			if hostedRead {
				hosted = observed
			}
		}
		proofErr := hostedErr
		if proofErr == nil {
			cluster := os.Getenv("MAR_LIFECYCLE_CLUSTER")
			if cluster == "" {
				cluster = hosted.Cluster
			}
			if cluster == "" || hosted.Bucket == "" || a.S3 == nil {
				proofErr = errors.New("retained ECS STOPPED evidence binding is missing")
			} else {
				proofErr = taskproof.Confirm(ctx, &artifacts.S3{Client: a.S3}, hosted.Bucket, clusterARN(a.Config.Region, a.Cache.Account, cluster), arn, r.ARN)
				if proofErr == nil {
					return true, nil
				}
			}
		}
		if !historyRead {
			historyRead = true
			historyStopped, historyErr = a.retainedWorkflowStops(ctx, r.ARN)
		}
		if historyErr == nil && historyStopped[arn] {
			return true, nil
		}
		return false, fmt.Errorf("workflow child %s stop evidence unavailable: %w", arn, errors.Join(liveErr, proofErr, historyErr))
	}
	// Legacy receipts still need full coverage and stop proof, even SUCCEEDED.
	if r.CoverageVersion == 0 {
		if r.Scheduled != len(r.Tasks) {
			return false, errors.New("terminal execution has uncertain native task coverage; preserve maintenance and inspect retained execution diagnostics")
		}
		for _, arn := range r.Tasks {
			if observe {
				done, e := stopped(arn)
				if e != nil || !done {
					return false, e
				}
			} else {
				receipt, ok, e := a.receipt(ctx, arn)
				if e != nil || !ok || receipt.Status != "STOPPED" {
					return false, e
				}
			}
		}
		return true, nil
	}
	used := map[string]bool{}
	for _, attempt := range r.Attempts {
		if attempt.NoTasks {
			continue
		}
		ids := attempt.Tasks
		if attempt.Count <= 0 || len(ids) != attempt.Count {
			if observe {
				return false, fmt.Errorf("native ECS attempt %d has unconfirmed task coverage; preserve maintenance and inspect retained API launch evidence", attempt.ID)
			}
			return false, nil
		}
		for _, arn := range ids {
			if used[arn] {
				return false, errors.New("task identity covers more than one native attempt")
			}
			used[arn] = true
			if observe {
				done, e := stopped(arn)
				if e != nil || !done {
					return false, e
				}
			} else {
				receipt, ok, e := a.receipt(ctx, arn)
				if e != nil || !ok || receipt.Status != "STOPPED" {
					return false, e
				}
			}
		}
	}
	return true, nil
}

// Read stop proof without converting it to a native-event receipt.
func (a *AWS) retainedWorkflowStops(ctx context.Context, execution string) (map[string]bool, error) {
	stopped := map[string]bool{}
	in := &sfn.GetExecutionHistoryInput{ExecutionArn: aws.String(execution), IncludeExecutionData: aws.Bool(true), MaxResults: 1000}
	for {
		out, err := a.SFN.GetExecutionHistory(ctx, in)
		if err != nil {
			return nil, err
		}
		if out == nil {
			return nil, errors.New("execution stop history is empty")
		}
		for _, event := range out.Events {
			proof, err := taskproof.HistoryStopped(event.TaskSucceededEventDetails)
			if err != nil {
				return nil, err
			}
			for task := range proof {
				stopped[task] = true
			}
		}
		if aws.ToString(out.NextToken) == "" {
			return stopped, nil
		}
		in.NextToken = out.NextToken
	}
}
