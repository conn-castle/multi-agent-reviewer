package recovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	et "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	st "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/taskproof"
)

const retainedTask = "arn:aws:ecs:us-east-1:123456789012:task/cluster/retained"

var stoppedInjected = errors.New("service unavailable")

type historyPage struct {
	out *sfn.GetExecutionHistoryOutput
	err error
}
type stoppedExecutions struct {
	status        st.ExecutionStatus
	describeErr   error
	pages         map[string]historyPage
	historyTokens []string
}

func (s *stoppedExecutions) DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	return &sfn.DescribeExecutionOutput{Status: s.status}, s.describeErr
}
func (s *stoppedExecutions) GetExecutionHistory(_ context.Context, in *sfn.GetExecutionHistoryInput, _ ...func(*sfn.Options)) (*sfn.GetExecutionHistoryOutput, error) {
	token := aws.ToString(in.NextToken)
	s.historyTokens = append(s.historyTokens, token)
	p, ok := s.pages[token]
	if !ok {
		return nil, fmt.Errorf("unexpected history token %q", token)
	}
	return p.out, p.err
}

type listPage struct {
	out *ecs.ListTasksOutput
	err error
}
type stoppedTasks struct {
	pages     map[string]listPage
	describe  func(*ecs.DescribeTasksInput) (*ecs.DescribeTasksOutput, error)
	lists     []string
	describes [][]string
}

func (s *stoppedTasks) ListTasks(_ context.Context, in *ecs.ListTasksInput, _ ...func(*ecs.Options)) (*ecs.ListTasksOutput, error) {
	key := string(in.DesiredStatus) + ":" + aws.ToString(in.NextToken)
	s.lists = append(s.lists, key)
	p, ok := s.pages[key]
	if !ok {
		return nil, fmt.Errorf("unexpected list token %q", key)
	}
	return p.out, p.err
}
func (s *stoppedTasks) DescribeTasks(_ context.Context, in *ecs.DescribeTasksInput, _ ...func(*ecs.Options)) (*ecs.DescribeTasksOutput, error) {
	s.describes = append(s.describes, append([]string(nil), in.Tasks...))
	return s.describe(in)
}
func submitted(output, resource string, truncated bool) st.HistoryEvent {
	return st.HistoryEvent{TaskSubmittedEventDetails: &st.TaskSubmittedEventDetails{ResourceType: aws.String(resource), Output: aws.String(output), OutputDetails: &st.HistoryEventExecutionDataDetails{Truncated: truncated}}}
}
func succeeded(output string, truncated bool) st.HistoryEvent {
	return st.HistoryEvent{TaskSucceededEventDetails: &st.TaskSucceededEventDetails{ResourceType: aws.String("ecs"), Output: aws.String(output), OutputDetails: &st.HistoryEventExecutionDataDetails{Truncated: truncated}}}
}
func stoppedServices() (*stoppedExecutions, *stoppedTasks) {
	ex := &stoppedExecutions{status: st.ExecutionStatusSucceeded, pages: map[string]historyPage{"": {out: &sfn.GetExecutionHistoryOutput{Events: []st.HistoryEvent{
		submitted(`{"TaskArn":"`+retainedTask+`"}`, "ecs", false),
		succeeded(`{"TaskArn":"`+retainedTask+`","LastStatus":"STOPPED","DesiredStatus":"STOPPED","StoppedAt":1}`, false),
	}}}}}
	tasks := &stoppedTasks{pages: map[string]listPage{"RUNNING:": {out: &ecs.ListTasksOutput{}}, "STOPPED:": {out: &ecs.ListTasksOutput{}}}, describe: func(in *ecs.DescribeTasksInput) (*ecs.DescribeTasksOutput, error) {
		out := &ecs.DescribeTasksOutput{}
		for _, arn := range in.Tasks {
			out.Tasks = append(out.Tasks, et.Task{TaskArn: aws.String(arn), LastStatus: aws.String("STOPPED")})
		}
		return out, nil
	}}
	return ex, tasks
}
func inventory(tasks *stoppedTasks, task et.Task) {
	tasks.pages["RUNNING:"] = listPage{out: &ecs.ListTasksOutput{TaskArns: []string{"inventory"}}}
	tasks.describe = func(*ecs.DescribeTasksInput) (*ecs.DescribeTasksOutput, error) {
		return &ecs.DescribeTasksOutput{Tasks: []et.Task{task}}, nil
	}
}
func taskRequest(status string, entries ...[]et.KeyValuePair) et.Task {
	task := et.Task{LastStatus: aws.String(status), Overrides: &et.TaskOverride{}}
	for _, env := range entries {
		task.Overrides.ContainerOverrides = append(task.Overrides.ContainerOverrides, et.ContainerOverride{Environment: env})
	}
	return task
}
func requestEnv(name, value string) []et.KeyValuePair {
	return []et.KeyValuePair{{Name: aws.String(name), Value: aws.String(value)}}
}

type stoppedCase struct {
	name, want string
	cause      error
	setup      func(*stoppedExecutions, *stoppedTasks)
	check      func(*testing.T, *stoppedExecutions, *stoppedTasks)
}

func stoppedCases() []stoppedCase {
	cases := []stoppedCase{
		{name: "describe error", cause: stoppedInjected, setup: func(ex *stoppedExecutions, _ *stoppedTasks) { ex.describeErr = stoppedInjected }},
		{name: "running workflow", want: "previous workflow is not confirmed successfully stopped", setup: func(ex *stoppedExecutions, _ *stoppedTasks) { ex.status = st.ExecutionStatusRunning }},
		{name: "failed workflow", want: "previous workflow is not confirmed successfully stopped", setup: func(ex *stoppedExecutions, _ *stoppedTasks) { ex.status = st.ExecutionStatusFailed }},
		{name: "history error", cause: stoppedInjected, setup: func(ex *stoppedExecutions, _ *stoppedTasks) { ex.pages[""] = historyPage{err: stoppedInjected} }},
		{name: "completion truncated", want: "task completion history is truncated", setup: func(ex *stoppedExecutions, _ *stoppedTasks) {
			ex.pages[""].out.Events = []st.HistoryEvent{succeeded("{", true)}
		}},
		{name: "completion invalid", want: "task completion history is invalid", setup: func(ex *stoppedExecutions, _ *stoppedTasks) {
			ex.pages[""].out.Events = []st.HistoryEvent{succeeded("{", false)}
		}},
		{name: "submitted truncated", want: "task history is truncated", setup: func(ex *stoppedExecutions, _ *stoppedTasks) {
			ex.pages[""].out.Events = []st.HistoryEvent{submitted("{", "ecs", true)}
		}},
		{name: "submitted invalid", want: "task launch history is invalid", setup: func(ex *stoppedExecutions, _ *stoppedTasks) {
			ex.pages[""].out.Events = []st.HistoryEvent{submitted("{", "ecs", false)}
		}},
		{name: "non ECS ignored", setup: func(ex *stoppedExecutions, _ *stoppedTasks) {
			ex.pages[""].out.Events = append(ex.pages[""].out.Events, submitted("{", "lambda", true), st.HistoryEvent{TaskSucceededEventDetails: &st.TaskSucceededEventDetails{ResourceType: aws.String("lambda"), Output: aws.String("{")}})
		}},
		{name: "nil output details", setup: func(ex *stoppedExecutions, _ *stoppedTasks) {
			ex.pages[""].out.Events[0].TaskSubmittedEventDetails.OutputDetails = nil
			ex.pages[""].out.Events[1].TaskSucceededEventDetails.OutputDetails = nil
		}},
		{name: "history second page", setup: func(ex *stoppedExecutions, _ *stoppedTasks) {
			ex.pages["p2"] = historyPage{out: &sfn.GetExecutionHistoryOutput{Events: ex.pages[""].out.Events[:1], NextToken: aws.String("")}}
			ex.pages[""] = historyPage{out: &sfn.GetExecutionHistoryOutput{NextToken: aws.String("p2")}}
		}, check: func(t *testing.T, ex *stoppedExecutions, tasks *stoppedTasks) {
			if !reflect.DeepEqual(ex.historyTokens, []string{"", "p2"}) || !reflect.DeepEqual(tasks.describes, [][]string{{retainedTask}}) {
				t.Fatalf("tokens=%v describes=%v", ex.historyTokens, tasks.describes)
			}
		}},
		{name: "empty history token", setup: func(ex *stoppedExecutions, _ *stoppedTasks) { ex.pages[""].out.NextToken = aws.String("") }, check: func(t *testing.T, ex *stoppedExecutions, _ *stoppedTasks) {
			if len(ex.historyTokens) != 1 {
				t.Fatal(ex.historyTokens)
			}
		}},
		{name: "no identities", want: "previous workflow has no retained ECS task identities", setup: func(ex *stoppedExecutions, _ *stoppedTasks) { ex.pages[""].out.Events = nil }},
		{name: "succeeded error precedes submitted", want: "task completion history is truncated", setup: func(ex *stoppedExecutions, _ *stoppedTasks) {
			e := succeeded("{", true)
			e.TaskSubmittedEventDetails = submitted("{", "ecs", false).TaskSubmittedEventDetails
			ex.pages[""].out.Events = []st.HistoryEvent{e}
		}},
		{name: "page one error precedes page two", want: "task launch history is invalid", setup: func(ex *stoppedExecutions, _ *stoppedTasks) {
			ex.pages[""] = historyPage{out: &sfn.GetExecutionHistoryOutput{Events: []st.HistoryEvent{submitted("{", "ecs", false)}, NextToken: aws.String("p2")}}
			ex.pages["p2"] = historyPage{err: stoppedInjected}
		}, check: func(t *testing.T, ex *stoppedExecutions, _ *stoppedTasks) {
			if !reflect.DeepEqual(ex.historyTokens, []string{""}) {
				t.Fatal(ex.historyTokens)
			}
		}},
		{name: "list error", cause: stoppedInjected, setup: func(_ *stoppedExecutions, tasks *stoppedTasks) {
			tasks.pages["RUNNING:"] = listPage{err: stoppedInjected}
		}},
		{name: "inventory describe error", cause: stoppedInjected, setup: func(_ *stoppedExecutions, tasks *stoppedTasks) {
			inventory(tasks, et.Task{})
			tasks.describe = func(*ecs.DescribeTasksInput) (*ecs.DescribeTasksOutput, error) { return nil, stoppedInjected }
		}},
		{name: "150 tasks batched", setup: func(_ *stoppedExecutions, tasks *stoppedTasks) {
			var arns []string
			for i := 0; i < 150; i++ {
				arns = append(arns, fmt.Sprintf("task-%03d", i))
			}
			tasks.pages["RUNNING:"] = listPage{out: &ecs.ListTasksOutput{TaskArns: arns}}
		}, check: func(t *testing.T, _ *stoppedExecutions, tasks *stoppedTasks) {
			if len(tasks.describes) != 2 || len(tasks.describes[0]) != 100 || len(tasks.describes[1]) != 50 {
				t.Fatal(tasks.describes)
			}
		}},
		{name: "inventory missing task", want: "active task inventory is incomplete", setup: func(_ *stoppedExecutions, tasks *stoppedTasks) {
			inventory(tasks, et.Task{})
			tasks.describe = func(*ecs.DescribeTasksInput) (*ecs.DescribeTasksOutput, error) {
				return &ecs.DescribeTasksOutput{}, nil
			}
		}},
		{name: "inventory failure", want: "active task inventory is incomplete", setup: func(_ *stoppedExecutions, tasks *stoppedTasks) {
			inventory(tasks, et.Task{})
			tasks.describe = func(*ecs.DescribeTasksInput) (*ecs.DescribeTasksOutput, error) {
				return &ecs.DescribeTasksOutput{Tasks: []et.Task{{}}, Failures: []et.Failure{{}}}, nil
			}
		}},
		{name: "list second page and status order", setup: func(_ *stoppedExecutions, tasks *stoppedTasks) {
			tasks.pages["RUNNING:"] = listPage{out: &ecs.ListTasksOutput{NextToken: aws.String("p2")}}
			tasks.pages["RUNNING:p2"] = listPage{out: &ecs.ListTasksOutput{TaskArns: []string{"second"}, NextToken: aws.String("")}}
		}, check: func(t *testing.T, _ *stoppedExecutions, tasks *stoppedTasks) {
			if !reflect.DeepEqual(tasks.lists, []string{"RUNNING:", "RUNNING:p2", "STOPPED:"}) || !reflect.DeepEqual(tasks.describes, [][]string{{"second"}}) {
				t.Fatalf("lists=%v describes=%v", tasks.lists, tasks.describes)
			}
		}},
		{name: "invalid request", want: "active task request is invalid", setup: func(_ *stoppedExecutions, tasks *stoppedTasks) {
			inventory(tasks, taskRequest("RUNNING", requestEnv("MAR_CLOUD_REQUEST", "{")))
		}},
		{name: "same run running", want: "a previous task for this review is still active", setup: func(_ *stoppedExecutions, tasks *stoppedTasks) {
			inventory(tasks, taskRequest("RUNNING", requestEnv("MAR_CLOUD_REQUEST", `{"run_id":"`+runID+`"}`)))
		}},
		{name: "same run stopped", setup: func(_ *stoppedExecutions, tasks *stoppedTasks) {
			inventory(tasks, taskRequest("STOPPED", requestEnv("MAR_CLOUD_REQUEST", `{"run_id":"`+runID+`"}`)))
		}},
		{name: "other run running", setup: func(_ *stoppedExecutions, tasks *stoppedTasks) {
			inventory(tasks, taskRequest("RUNNING", requestEnv("MAR_CLOUD_REQUEST", `{"run_id":"another"}`)))
		}},
		{name: "other env ignored", setup: func(_ *stoppedExecutions, tasks *stoppedTasks) {
			inventory(tasks, taskRequest("RUNNING", requestEnv("OTHER", "{")))
		}},
		{name: "no overrides", setup: func(_ *stoppedExecutions, tasks *stoppedTasks) {
			inventory(tasks, et.Task{LastStatus: aws.String("RUNNING")})
		}},
		{name: "later container invalid after other run", want: "active task request is invalid", setup: func(_ *stoppedExecutions, tasks *stoppedTasks) {
			inventory(tasks, taskRequest("RUNNING", requestEnv("MAR_CLOUD_REQUEST", `{"run_id":"another"}`), requestEnv("MAR_CLOUD_REQUEST", "{")))
		}},
		{name: "later container same run after other run", want: "a previous task for this review is still active", setup: func(_ *stoppedExecutions, tasks *stoppedTasks) {
			inventory(tasks, taskRequest("RUNNING", requestEnv("MAR_CLOUD_REQUEST", `{"run_id":"another"}`), requestEnv("MAR_CLOUD_REQUEST", `{"run_id":"`+runID+`"}`)))
		}},
	}
	for _, mode := range []string{"error", "failures", "zero", "wrong ARN", "running", "stopped"} {
		tc := stoppedCase{name: "retained " + mode, setup: func(ex *stoppedExecutions, tasks *stoppedTasks) {
			ex.pages[""].out.Events = ex.pages[""].out.Events[:1]
			tasks.describe = func(*ecs.DescribeTasksInput) (*ecs.DescribeTasksOutput, error) {
				out := &ecs.DescribeTasksOutput{Tasks: []et.Task{{TaskArn: aws.String(retainedTask), LastStatus: aws.String("STOPPED")}}}
				switch mode {
				case "error":
					return nil, stoppedInjected
				case "failures":
					out.Failures = []et.Failure{{}}
				case "zero":
					out.Tasks = nil
				case "wrong ARN":
					out.Tasks[0].TaskArn = aws.String("wrong")
				case "running":
					out.Tasks[0].LastStatus = aws.String("RUNNING")
				}
				return out, nil
			}
		}}
		if mode == "error" {
			tc.cause = stoppedInjected
		} else if mode != "stopped" {
			tc.want = "previous ECS task is not confirmed stopped"
		}
		cases = append(cases, tc)
	}
	return cases
}
func TestStoppedCharacterization(t *testing.T) {
	for _, tc := range stoppedCases() {
		t.Run(tc.name, func(t *testing.T) {
			ex, tasks := stoppedServices()
			tc.setup(ex, tasks)
			err := Stopped(context.Background(), ex, tasks, "cluster", originalARN, runID)
			if tc.cause != nil {
				if !errors.Is(err, tc.cause) {
					t.Fatalf("err=%v want cause=%v", err, tc.cause)
				}
			} else if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("err=%v want=%q", err, tc.want)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if tc.check != nil {
				tc.check(t, ex, tasks)
			}
		})
	}
}

func TestEarlyCompletionRecoveryUsesRetainedStoppedDespiteLiveMissing(t *testing.T) {
	for _, kind := range []string{"full report", "full report without code", "full report without code and legacy", "full report with unknown code", "full report with unknown code and legacy", "invalid full report", "invalid full and valid legacy", "full report and legacy", "pending recorder with live stop", "trusted stopped", "trusted v2 report", "v2 task failed to start", "v2 without stop time", "v2 without stop code", "unknown version", "contradictory v2", "null v2 fact", "unknown v2 field", "duplicate v2 field", "missed event", "wrong group", "active inventory"} {
		t.Run(kind, func(t *testing.T) {
			ex, tasks := stoppedServices()
			ex.pages[""].out.Events[1] = succeeded(`{"task_arn":"`+retainedTask+`","stage":"review","committed_result_sha256":"small-callback-payload"}`, false)
			tasks.describe = func(*ecs.DescribeTasksInput) (*ecs.DescribeTasksOutput, error) {
				return &ecs.DescribeTasksOutput{Failures: []et.Failure{{Arn: aws.String(retainedTask), Reason: aws.String("MISSING")}}}, nil
			}
			store := &memory{objects: map[string][]byte{}}
			group := originalARN
			if kind == "wrong group" {
				group = "other-execution"
			}
			if kind == "trusted stopped" || kind == "wrong group" || kind == "active inventory" || kind == "invalid full and valid legacy" || kind == "full report and legacy" ||
				kind == "full report without code and legacy" || kind == "full report with unknown code and legacy" {
				receipt := taskproof.Stopped{Version: "ecs-stopped.v1", Cluster: "cluster", Task: retainedTask, Group: group,
					Definition: "arn:aws:ecs:us-east-1:123456789012:task-definition/native:1", StoppedAt: time.Now().Add(-4 * time.Hour), StopCode: "EssentialContainerExited"}
				body, err := json.Marshal(receipt)
				if err != nil {
					t.Fatal(err)
				}
				store.objects[taskproof.Key(retainedTask)] = body
			}
			switch kind {
			case "full report", "full report without code", "full report without code and legacy", "full report with unknown code", "full report with unknown code and legacy", "invalid full report", "invalid full and valid legacy", "full report and legacy":
				report := taskproof.StopReport{SchemaVersion: taskproof.StopReportSchema, Cluster: "cluster", Task: retainedTask, Group: group,
					Definition: "arn:aws:ecs:us-east-1:123456789012:task-definition/native:1", StoppedAt: time.Now().Add(-4 * time.Hour),
					StopCode: aws.String("EssentialContainerExited"), Unavailable: map[string]string{
						"exit_code": "not_reported", "stopped_reason": "not_reported", "container_reason": "not_reported",
						"created_at": "not_reported", "pull_started_at": "not_reported", "pull_stopped_at": "not_reported",
						"started_at": "not_reported", "stopping_at": "not_reported",
					}}
				if kind == "full report without code" || kind == "full report without code and legacy" {
					report.StopCode = nil
					report.Unavailable["stop_code"] = "not_reported"
				}
				if kind == "full report with unknown code" || kind == "full report with unknown code and legacy" {
					report.StopCode = aws.String("FutureStopCode")
				}
				if kind == "invalid full report" || kind == "invalid full and valid legacy" {
					report.Group = "another-execution"
				}
				body, err := json.Marshal(report)
				if err != nil {
					t.Fatal(err)
				}
				store.objects[taskproof.ReportKey(retainedTask)] = body
			case "trusted stopped", "wrong group", "active inventory":
			case "pending recorder with live stop":
				tasks.describe = func(*ecs.DescribeTasksInput) (*ecs.DescribeTasksOutput, error) {
					return &ecs.DescribeTasksOutput{Tasks: []et.Task{{TaskArn: aws.String(retainedTask), LastStatus: aws.String("STOPPED")}}}, nil
				}
			case "missed event":
			default:
				raw := `{"schema_version":"ecs-stopped.v2","cluster_arn":"cluster","task_arn":"` + retainedTask + `","group":"` + group +
					`","task_definition_arn":"arn:aws:ecs:us-east-1:123456789012:task-definition/native:1","exit_code":0,` +
					`"stop_code":"EssentialContainerExited","created_at":"2026-11-20T13:00:00Z","pull_started_at":"2026-11-20T13:01:00Z",` +
					`"pull_stopped_at":"2026-11-20T13:02:00Z","started_at":"2026-11-20T13:03:00Z","stopping_at":"2026-11-20T13:04:00Z",` +
					`"stopped_at":"2026-11-20T13:05:00Z","unavailable":{"stopped_reason":"withheld","container_reason":"not_reported"}}`
				switch kind {
				case "v2 task failed to start":
					raw = `{"schema_version":"ecs-stopped.v2","cluster_arn":"cluster","task_arn":"` + retainedTask + `","group":"` + group +
						`","task_definition_arn":"arn:aws:ecs:us-east-1:123456789012:task-definition/native:1","stop_code":"TaskFailedToStart",` +
						`"created_at":"2026-11-20T13:00:00Z","stopped_at":"2026-11-20T13:05:00Z","unavailable":{"exit_code":"not_reported",` +
						`"stopped_reason":"withheld","container_reason":"not_reported","pull_started_at":"not_reported",` +
						`"pull_stopped_at":"not_reported","started_at":"not_reported","stopping_at":"not_reported"}}`
				case "v2 without stop time":
					raw = strings.Replace(raw, `,"stopped_at":"2026-11-20T13:05:00Z","unavailable":{`, `,"unavailable":{"stopped_at":"not_reported",`, 1)
				case "v2 without stop code":
					raw = strings.Replace(raw, `"stop_code":"EssentialContainerExited",`, ``, 1)
					raw = strings.Replace(raw, `"unavailable":{`, `"unavailable":{"stop_code":"not_reported",`, 1)
				case "unknown version":
					raw = strings.Replace(raw, "ecs-stopped.v2", "ecs-stopped.v3", 1)
				case "contradictory v2":
					raw = strings.Replace(raw, `"exit_code":0`, `"container_reason":"out_of_memory","exit_code":0`, 1)
				case "null v2 fact":
					raw = strings.Replace(raw, `"exit_code":0`, `"exit_code":null`, 1)
				case "unknown v2 field":
					raw = strings.Replace(raw, `"exit_code":0`, `"something_else":0,"exit_code":0`, 1)
				case "duplicate v2 field":
					raw = strings.Replace(raw, `"exit_code":0`, `"exit_code":1,"exit_code":0`, 1)
				}
				store.objects[taskproof.Key(retainedTask)] = []byte(raw)
			}
			if kind == "active inventory" {
				inventory(tasks, taskRequest("RUNNING", requestEnv("MAR_CLOUD_REQUEST", `{"run_id":"`+runID+`"}`)))
			}
			err := Stopped(context.Background(), ex, tasks, "cluster", originalARN, runID, StopEvidence{Store: store, Bucket: "mar-dev-bucket"})
			wantStopped := kind == "full report" || kind == "full report without code and legacy" || kind == "full report with unknown code and legacy" || kind == "full report and legacy" || kind == "pending recorder with live stop" || kind == "trusted stopped" || kind == "trusted v2 report" || kind == "v2 task failed to start"
			if (err == nil) != wantStopped {
				t.Fatalf("recovery error=%v", err)
			}
			if !wantStopped && kind != "active inventory" && !strings.Contains(err.Error(), "retained STOPPED evidence unavailable") {
				t.Fatalf("explicit stop refusal missing: %v", err)
			}
		})
	}
}

type stopProofServiceFailure struct {
	*memory
	err      error
	failRead bool
	calls    []string
}

func (s *stopProofServiceFailure) ExactObjectExists(ctx context.Context, bucket, key string) (bool, error) {
	s.calls = append(s.calls, "probe "+key)
	if key == taskproof.ReportKey(retainedTask) {
		if s.failRead {
			return true, nil
		}
		return false, s.err
	}
	return s.memory.ExactObjectExists(ctx, bucket, key)
}

func (s *stopProofServiceFailure) GetExact(ctx context.Context, bucket, key string, w io.Writer, max int64) (int64, string, error) {
	s.calls = append(s.calls, "read "+key)
	if key == taskproof.ReportKey(retainedTask) {
		return 0, "", s.err
	}
	return s.memory.GetExact(ctx, bucket, key, w, max)
}

func TestStoppedRefusesFullReportServiceFailureDespiteLegacyReceipt(t *testing.T) {
	fullKey := taskproof.ReportKey(retainedTask)
	for _, tc := range []struct {
		name     string
		failRead bool
		calls    []string
	}{
		{name: "probe", calls: []string{"probe " + fullKey}},
		{name: "read after successful probe", failRead: true, calls: []string{"probe " + fullKey, "read " + fullKey}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ex, tasks := stoppedServices()
			ex.pages[""].out.Events[1] = succeeded(`{"task_arn":"`+retainedTask+`","stage":"review","committed_result_sha256":"small-callback-payload"}`, false)
			tasks.describe = func(*ecs.DescribeTasksInput) (*ecs.DescribeTasksOutput, error) {
				return &ecs.DescribeTasksOutput{Failures: []et.Failure{{Arn: aws.String(retainedTask), Reason: aws.String("MISSING")}}}, nil
			}
			receipt := taskproof.Stopped{Version: "ecs-stopped.v1", Cluster: "cluster", Task: retainedTask, Group: originalARN,
				Definition: "arn:aws:ecs:us-east-1:123456789012:task-definition/native:1", StoppedAt: time.Now().Add(-4 * time.Hour),
				StopCode: "EssentialContainerExited"}
			store := &stopProofServiceFailure{
				memory: &memory{objects: map[string][]byte{taskproof.Key(retainedTask): encoded(receipt)}},
				err:    &smithy.GenericAPIError{Code: "SlowDown"}, failRead: tc.failRead,
			}
			err := Stopped(t.Context(), ex, tasks, "cluster", originalARN, runID, StopEvidence{Store: store, Bucket: "mar-dev-bucket"})
			if !errors.Is(err, store.err) || !strings.Contains(err.Error(), "retained STOPPED evidence unavailable") {
				t.Fatalf("wanted explicit refusal with the service failure, got %v", err)
			}
			if !reflect.DeepEqual(store.calls, tc.calls) {
				t.Fatalf("proof requests = %v, want %v", store.calls, tc.calls)
			}
		})
	}
}
