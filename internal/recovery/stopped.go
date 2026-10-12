package recovery

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	et "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	st "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
	"github.com/conn-castle/multi-agent-reviewer/internal/taskproof"
)

type Tasks interface {
	ListTasks(context.Context, *ecs.ListTasksInput, ...func(*ecs.Options)) (*ecs.ListTasksOutput, error)
	DescribeTasks(context.Context, *ecs.DescribeTasksInput, ...func(*ecs.Options)) (*ecs.DescribeTasksOutput, error)
}

// Stopped demands successful workflow termination plus explicit ECS stop proof.
// Unknown, timed-out, aborted, expired-history and missing task records fail closed.
// Scan active cluster tasks as well, covering a launch whose response was lost.
// StopEvidence supplies a trusted immutable source alongside historical/live proof.
type StopEvidence struct {
	Store  artifacts.Store
	Bucket string
}

func Stopped(ctx context.Context, api reviewstatus.Executions, tasks Tasks, cluster, arn, run string, evidence ...StopEvidence) error {
	ex, err := api.DescribeExecution(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(arn)})
	if err != nil {
		return artifacts.ServiceFailure(ctx, "StepFunctions", "DescribeExecution", arn, err)
	}
	if ex.Status != st.ExecutionStatusSucceeded {
		return failure.New("previous workflow is not confirmed successfully stopped; operator investigation required")
	}
	arns, stopped, err := retainedTasks(ctx, api, arn)
	if err != nil {
		return err
	}
	if len(arns) == 0 {
		return failure.New("previous workflow has no retained ECS task identities")
	}
	var proofErrors []error
	for task := range arns {
		if stopped[task] {
			continue
		}
		for _, source := range evidence {
			if source.Store == nil {
				continue
			}
			if err := taskproof.Confirm(ctx, source.Store, source.Bucket, cluster, task, arn); err == nil {
				stopped[task] = true
				break
			} else {
				proofErrors = append(proofErrors, err)
			}
		}
	}
	if err := confirmStopped(ctx, tasks, cluster, arns, stopped); err != nil {
		if len(proofErrors) > 0 {
			return failure.Wrap("previous ECS task is not confirmed stopped; retained STOPPED evidence unavailable", errors.Join(append([]error{err}, proofErrors...)...))
		}
		return err
	}
	for _, desired := range []et.DesiredStatus{et.DesiredStatusRunning, et.DesiredStatusStopped} {
		if err := noActiveTask(ctx, tasks, cluster, desired, run); err != nil {
			return err
		}
	}
	return nil
}

func retainedTasks(ctx context.Context, api reviewstatus.Executions, arn string) (map[string]bool, map[string]bool, error) {
	arns := map[string]bool{}
	stopped := map[string]bool{}
	var next *string
	for {
		page, err := api.GetExecutionHistory(ctx, &sfn.GetExecutionHistoryInput{ExecutionArn: aws.String(arn), IncludeExecutionData: aws.Bool(true), MaxResults: 1000, NextToken: next})
		if err != nil {
			return nil, nil, artifacts.ServiceFailure(ctx, "StepFunctions", "GetExecutionHistory", arn, err)
		}
		for _, e := range page.Events {
			if d := e.TaskSucceededEventDetails; d != nil && strings.Contains(aws.ToString(d.ResourceType), "ecs") {
				obj, err := taskOutput(d.Output, d.OutputDetails, "task completion history is truncated", "task completion history is invalid")
				if err != nil {
					return nil, nil, err
				}
				collectStopped(obj, stopped)
			}
			if d := e.TaskSubmittedEventDetails; d != nil && strings.Contains(aws.ToString(d.ResourceType), "ecs") {
				obj, err := taskOutput(d.Output, d.OutputDetails, "task history is truncated", "task launch history is invalid")
				if err != nil {
					return nil, nil, err
				}
				collectTaskARNs(obj, arns)
			}
		}
		next = page.NextToken
		if next == nil || *next == "" {
			break
		}
	}
	return arns, stopped, nil
}

func taskOutput(output *string, details *st.HistoryEventExecutionDataDetails, truncated, invalid string) (any, error) {
	if details != nil && details.Truncated {
		return nil, failure.New(truncated)
	}
	var obj any
	if json.Unmarshal([]byte(aws.ToString(output)), &obj) != nil {
		return nil, failure.New(invalid)
	}
	return obj, nil
}

func confirmStopped(ctx context.Context, tasks Tasks, cluster string, arns, stopped map[string]bool) error {
	for arn := range arns {
		if stopped[arn] {
			continue
		}
		out, err := tasks.DescribeTasks(ctx, &ecs.DescribeTasksInput{Cluster: aws.String(cluster), Tasks: []string{arn}})
		if err != nil {
			return artifacts.ServiceFailure(ctx, "ECS", "DescribeTasks", cluster, err)
		}
		if len(out.Failures) != 0 || len(out.Tasks) != 1 || aws.ToString(out.Tasks[0].TaskArn) != arn || aws.ToString(out.Tasks[0].LastStatus) != "STOPPED" {
			return failure.New("previous ECS task is not confirmed stopped")
		}
	}
	return nil
}

func noActiveTask(ctx context.Context, tasks Tasks, cluster string, desired et.DesiredStatus, run string) error {
	var next *string
	for {
		out, err := tasks.ListTasks(ctx, &ecs.ListTasksInput{Cluster: aws.String(cluster), DesiredStatus: desired, NextToken: next})
		if err != nil {
			return artifacts.ServiceFailure(ctx, "ECS", "ListTasks", cluster, err)
		}
		for start := 0; start < len(out.TaskArns); start += 100 {
			batch := out.TaskArns[start:min(start+100, len(out.TaskArns))]
			details, err := tasks.DescribeTasks(ctx, &ecs.DescribeTasksInput{Cluster: aws.String(cluster), Tasks: batch})
			if err != nil {
				return artifacts.ServiceFailure(ctx, "ECS", "DescribeTasks", cluster, err)
			}
			if len(details.Failures) > 0 || len(details.Tasks) != len(batch) {
				return failure.New("active task inventory is incomplete")
			}
			for _, t := range details.Tasks {
				if err := activeRequest(t, run); err != nil {
					return err
				}
			}
		}
		next = out.NextToken
		if next == nil || *next == "" {
			break
		}
	}
	return nil
}

func activeRequest(t et.Task, run string) error {
	// DescribeTasks omits overrides when a task has none.
	if t.Overrides == nil {
		return nil
	}
	for _, container := range t.Overrides.ContainerOverrides {
		for _, v := range container.Environment {
			if aws.ToString(v.Name) != "MAR_CLOUD_REQUEST" {
				continue
			}
			var req struct {
				RunID string `json:"run_id"`
			}
			if json.Unmarshal([]byte(aws.ToString(v.Value)), &req) != nil {
				return failure.New("active task request is invalid")
			}
			if req.RunID == run && aws.ToString(t.LastStatus) != "STOPPED" {
				return failure.New("a previous task for this review is still active")
			}
		}
	}
	return nil
}
func collectTaskARNs(v any, out map[string]bool) {
	switch x := v.(type) {
	case map[string]any:
		for k, v := range x {
			if strings.EqualFold(k, "taskArn") {
				if s, ok := v.(string); ok && strings.Contains(s, ":task/") {
					out[s] = true
				}
			}
			collectTaskARNs(v, out)
		}
	case []any:
		for _, v := range x {
			collectTaskARNs(v, out)
		}
	}
}

func collectStopped(v any, out map[string]bool) {
	switch x := v.(type) {
	case map[string]any:
		if arn, ok := x["TaskArn"].(string); ok && strings.Contains(arn, ":task/") && x["LastStatus"] == "STOPPED" && x["DesiredStatus"] == "STOPPED" && x["StoppedAt"] != nil {
			out[arn] = true
		}
		for _, v := range x {
			collectStopped(v, out)
		}
	case []any:
		for _, v := range x {
			collectStopped(v, out)
		}
	}
}
