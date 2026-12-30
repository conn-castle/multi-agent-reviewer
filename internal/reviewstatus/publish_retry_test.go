package reviewstatus

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
)

func TestPublicationRetryProbeBindsFrozenRequestBeforePublication(t *testing.T) {
	testAggregateRetryProbe(t, "finalize")
}

func testAggregateRetryProbe(t *testing.T, stage string) {
	publish := stage == "finalize"
	for _, stored := range []bool{false, true} {
		mode := "fixture roster"
		if stored {
			mode = "stored execution input"
		}
		t.Run(mode, func(t *testing.T) {
			for _, tc := range []struct {
				name   string
				change func(map[string]any, map[string]any)
			}{
				{"proven pre-start pull", nil},
				{"field from another stage", func(_, req map[string]any) {
					if publish {
						req["agent"] = "codex"
					} else {
						req["redrive_count"] = 1
					}
				}},
				{"missing native failure", func(task, _ map[string]any) { delete(task, "StopCode") }},
				{"application failure", func(task, _ map[string]any) { task["StopCode"] = "EssentialContainerExited" }},
				{"missing creation time", func(task, _ map[string]any) { delete(task, "CreatedAt") }},
				{"missing stopped time", func(task, _ map[string]any) { delete(task, "StoppedAt") }},
				{"missing task ARN", func(task, _ map[string]any) { delete(task, "TaskArn") }},
				{"multiple containers", func(task, _ map[string]any) {
					task["Containers"] = append(task["Containers"].([]any), map[string]any{"Name": "other"})
				}},
				{"missing stored descriptor or roster", func(_, req map[string]any) {
					delete(req, "stored_input")
					delete(req, "providers")
				}},
				{"task started", func(task, _ map[string]any) { task["StartedAt"] = 1789184801158 }},
				{"container started", func(task, _ map[string]any) {
					task["Containers"].([]any)[0].(map[string]any)["StartedAt"] = 1789184801158
				}},
				{"container exited", func(task, _ map[string]any) {
					task["Containers"].([]any)[0].(map[string]any)["ExitCode"] = 0
				}},
				{"wrong image", func(task, _ map[string]any) {
					task["Containers"].([]any)[0].(map[string]any)["Image"] = "different-image"
				}},
				{"wrong task definition", func(task, _ map[string]any) { task["TaskDefinitionArn"] = "other:1" }},
				{"wrong cluster", func(task, _ map[string]any) { task["ClusterArn"] = "other-cluster" }},
				{"not a pull failure", func(task, _ map[string]any) { task["StoppedReason"] = "OutOfMemoryError" }},
				{"wrong run", func(_, req map[string]any) { req["run_id"] = "otherrun00000001" }},
				{"wrong bucket", func(_, req map[string]any) { req["bucket"] = "other-bucket" }},
				{"wrong repository", func(_, req map[string]any) { req["repository"] = "other/repository" }},
				{"wrong PR", func(_, req map[string]any) { req["pull_number"] = 8 }},
				{"wrong generation", func(_, req map[string]any) {
					req["normalization_attempt_id"] = "othernorm0000001"
				}},
				{"wrong stored input path", func(_, req map[string]any) {
					req["stored_input_path"] = "recovery/2/execution-input.json"
				}},
				{"wrong fixture flag", func(_, req map[string]any) { req["fixture"] = stored }},
				{"wrong publication flag", func(_, req map[string]any) { req["skip_github"] = stored }},
				{"unexpected native recovery metadata", func(_, req map[string]any) {
					req["recovery"] = map[string]any{"generation": 1}
				}},
				{"wrong input descriptor or roster", func(_, req map[string]any) {
					if stored {
						req["stored_input"].(map[string]any)["sha256"] = strings.Repeat("b", 64)
					} else {
						req["providers"].([]any)[0].(map[string]any)["provider_attempt_id"] = "otherattempt0001"
					}
				}},
				{"wrong input size or instance", func(_, req map[string]any) {
					if stored {
						req["stored_input"].(map[string]any)["size_bytes"] = 101
					} else {
						req["providers"].([]any)[0].(map[string]any)["reviewer_id"] = "other-instance"
					}
				}},
				{"mixed input forms", func(_, req map[string]any) {
					if stored {
						req["providers"] = []any{map[string]any{"provider": "codex", "provider_attempt_id": "codexattempt0001"}}
					} else {
						req["stored_input"] = map[string]any{"size_bytes": 100, "sha256": strings.Repeat("a", 64)}
					}
				}},
				{"duplicate host request", func(task, _ map[string]any) {
					override := task["Overrides"].(map[string]any)["ContainerOverrides"].([]any)[0].(map[string]any)
					override["Environment"] = []any{map[string]any{"Name": "MAR_CLOUD_REQUEST", "Value": "{}"}, map[string]any{"Name": "MAR_CLOUD_REQUEST", "Value": "{}"}}
				}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					h := newHarness(t)
					if stored {
						h.input.StoredInput = &manifests.FixedObjectIdentity{SizeBytes: 100, SHA256: strings.Repeat("a", 64)}
						h.input.StoredInputPath = "recovery/1/execution-input.json"
						if publish {
							h.input.Recovery = &cloudstage.RecoveryReference{Generation: 1, RequestedBy: 42, OriginalInput: *h.input.StoredInput, PreviousInput: manifests.ObjectIdentity{Path: "execution-input.json", SizeBytes: 100, SHA256: strings.Repeat("a", 64)}}
						}
					}
					h.r.Recovery = func(context.Context, string) (reviewprogress.Recovery, error) {
						t.Fatal("probe read supersession")
						return reviewprogress.Recovery{}, nil
					}
					raw, _ := json.Marshal(h.input)
					h.execution.description.Input = aws.String(string(raw))
					probe := &ConsolidationRetryProbe{Task: StageRetryProbe{ClusterARN: "cluster", TaskDefinitionARN: stage + ":1", Image: "image@sha256:" + strings.Repeat("a", 64)}, Fixture: !stored, SkipGitHub: !stored}
					event := Event{ExecutionARN: executionARN}
					var providers []cloudstage.ProviderWork
					if !stored {
						providers = h.input.Providers
					}
					if publish {
						event.Publish = probe
						raw, _ = json.Marshal(cloudstage.PublishRequest{
							RunID: runID, Bucket: h.input.Bucket, Repository: h.input.Repository, PullNumber: 7, ConsolidationAttemptID: normID,
							StoredInput: h.input.StoredInput, StoredInputPath: h.input.StoredInputPath, Providers: providers, Fixture: !stored, SkipGitHub: !stored,
						})
					} else {
						event.Consolidation = probe
						raw, _ = json.Marshal(cloudstage.ConsolidateRequest{
							RunID: runID, Bucket: h.input.Bucket, Repository: h.input.Repository, PullNumber: 7, ConsolidationAttemptID: normID,
							StoredInput: h.input.StoredInput, StoredInputPath: h.input.StoredInputPath, Providers: providers, Fixture: !stored, SkipGitHub: !stored,
						})
					}
					var req map[string]any
					if err := json.Unmarshal(raw, &req); err != nil {
						t.Fatal(err)
					}
					var task map[string]any
					if publish {
						// Retained native ECS shape: StartedAt and ExitCode are absent.
						// Replace only identities/request with this controlled execution.
						native, err := os.ReadFile("../launchreconcile/testdata/live-task-failed-to-start.json")
						if err != nil {
							t.Fatal(err)
						}
						if err := json.Unmarshal(native, &task); err != nil {
							t.Fatal(err)
						}
					} else {
						task = map[string]any{
							"CreatedAt": 1789184759913, "StoppedAt": 1789184824142, "StopCode": "TaskFailedToStart",
							"Containers": []any{map[string]any{"Name": "host", "LastStatus": "STOPPED"}},
							"Overrides":  map[string]any{"ContainerOverrides": []any{map[string]any{"Name": "host", "Environment": []any{map[string]any{"Name": "MAR_CLOUD_REQUEST", "Value": ""}}}}},
						}
					}
					task["TaskArn"] = taskARN
					task["ClusterArn"] = probe.Task.ClusterARN
					task["TaskDefinitionArn"] = probe.Task.TaskDefinitionARN
					task["Containers"].([]any)[0].(map[string]any)["Image"] = probe.Task.Image
					task["StoppedReason"] = "CannotPullContainerError: PRIVATE_DIAGNOSTIC"
					if tc.change != nil {
						tc.change(task, req)
					}
					raw, _ = json.Marshal(req)
					task["Overrides"].(map[string]any)["ContainerOverrides"].([]any)[0].(map[string]any)["Environment"].([]any)[0].(map[string]any)["Value"] = string(raw)
					raw, _ = json.Marshal(task)
					probe.TaskFailure = &TaskFailure{Error: "States.TaskFailed", Cause: string(raw)}
					logs := logctxtest.Capture(t, "reviewstatus")
					result, err := h.r.ReportResult(context.Background(), event)
					retry := result.ConsolidationRetry
					if publish {
						retry = result.PublicationRetry
					}
					if err != nil || retry == nil || *retry != (tc.change == nil) || result.Branch != nil || result.Status != "" {
						t.Fatalf("aggregate verdict=%+v error=%v", result, err)
					}
					if h.requests != 0 || strings.Contains(logs.String(), "PRIVATE_DIAGNOSTIC") {
						t.Fatal("probe contacted GitHub or exposed private cause")
					}
					if len(h.store.Objects) != 0 {
						t.Fatalf("retry probe wrote objects: %v", h.store.Objects)
					}
				})
			}
		})
	}
}

// Preparation retries only for the execution's own original request. Every
// proof of a task that never started is shared with the probes above.
func TestPreparationRetryProbeBindsOriginalRequest(t *testing.T) {
	for name, change := range map[string]func(*cloudstage.PrepareRequest){
		"":                   func(*cloudstage.PrepareRequest) {},
		"wrong run":          func(r *cloudstage.PrepareRequest) { r.RunID = "otherrun00000001" },
		"wrong pull request": func(r *cloudstage.PrepareRequest) { r.PullNumber = 8 },
		"wrong roster":       func(r *cloudstage.PrepareRequest) { r.Providers = r.Providers[:1] },
		"recovery":           func(r *cloudstage.PrepareRequest) { r.Recovery = &cloudstage.RecoveryReference{Generation: 1} },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			raw, _ := json.Marshal(h.input)
			h.execution.description.Input = aws.String(string(raw))
			request := h.input
			change(&request)
			raw, _ = json.Marshal(request)
			task := StageRetryProbe{ClusterARN: "cluster", TaskDefinitionARN: "prepare:1", Image: "image"}
			cause, _ := json.Marshal(map[string]any{
				"TaskArn": taskARN, "ClusterArn": task.ClusterARN, "TaskDefinitionArn": task.TaskDefinitionARN, "LastStatus": "STOPPED",
				"StopCode": "TaskFailedToStart", "StoppedReason": "CannotPullContainerError: PRIVATE_DIAGNOSTIC", "CreatedAt": 1789184801158, "StoppedAt": 1789184811158,
				"Containers": []any{map[string]any{"Name": "host", "Image": task.Image, "LastStatus": "STOPPED"}},
				"Overrides":  map[string]any{"ContainerOverrides": []any{map[string]any{"Name": "host", "Environment": []any{map[string]any{"Name": "MAR_CLOUD_REQUEST", "Value": string(raw)}}}}},
			})
			logs := logctxtest.Capture(t, "reviewstatus")
			result, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN, Preparation: &PreparationRetryProbe{Task: task, TaskFailure: &TaskFailure{Error: "States.TaskFailed", Cause: string(cause)}}})
			if err != nil || result.PreparationRetry == nil || *result.PreparationRetry != (name == "") {
				t.Fatalf("preparation verdict=%+v error=%v", result, err)
			}
			if h.requests != 0 || strings.Contains(logs.String(), "PRIVATE_DIAGNOSTIC") {
				t.Fatal("probe contacted GitHub or exposed private cause")
			}
		})
	}
}

func TestPublicationGuardedRecoveryProgress(t *testing.T) {
	testGuardedRecoveryProgress(t, "Finalize", "Publish")
}

func testGuardedRecoveryProgress(t *testing.T, stage, label string) {
	publish := stage == "Finalize"
	for _, suffix := range []string{"RetryWait1", "Retry2", "RetryWait2", "Retry3", "RetryProbe1", "RetryProbe2"} {
		state := stage + suffix
		t.Run(state, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			for i := range h.input.Providers {
				h.provider(i, "success")
				h.normalization(i, nil)
			}
			if publish {
				h.normalized("success")
			}
			typ := types.HistoryEventTypeTaskStateEntered
			if strings.Contains(state, "Wait") {
				typ = types.HistoryEventTypeWaitStateEntered
			}
			h.execution.history = []types.HistoryEvent{entered(1, stage), ended(2, 1, types.HistoryEventTypeTaskFailed), {Id: 3, PreviousEventId: 2, Type: typ, StateEnteredEventDetails: &types.StateEnteredEventDetails{Name: aws.String("ReviewMachine" + state)}}}
			probe := strings.Contains(state, "Probe")
			want := "running"
			if probe {
				want = "failed"
				if publish {
					h.execution.history = append(h.execution.history, ended(4, 3, types.HistoryEventTypeTaskSucceeded))
				}
			}
			if c := h.report(t); c.Status != "in_progress" || !strings.Contains(c.Output.Summary, "**"+label+":** "+want) {
				t.Fatalf("retry progress=%+v", c)
			}
			if probe || typ != types.HistoryEventTypeTaskStateEntered {
				return
			}
			if !publish {
				h.execution.history = append(h.execution.history, ended(4, 3, types.HistoryEventTypeTaskFailed))
				if c := h.report(t); !strings.Contains(c.Output.Summary, "**Consolidate:** failed") {
					t.Fatalf("retry failure hidden: %s", c.Output.Summary)
				}
			} else {
				h.execution.history = append(h.execution.history, ended(4, 3, types.HistoryEventTypeTaskSucceeded))
				h.execution.description.Status = types.ExecutionStatusSucceeded
				if c := h.report(t); c.Status != "completed" || c.Conclusion != "success" || !strings.Contains(c.Output.Summary, "**Publish:** finished successfully") {
					t.Fatalf("retry success kept old failure=%+v", c)
				}
			}
		})
	}
}

func TestPublicationProbeRejectsMissingFailureAndMixedModes(t *testing.T) {
	for _, event := range []Event{
		{Publish: &PublicationRetryProbe{}},
		{Publish: &PublicationRetryProbe{}, Consolidation: &ConsolidationRetryProbe{}},
		{Preparation: &PreparationRetryProbe{}},
		{Preparation: &PreparationRetryProbe{}, Publish: &PublicationRetryProbe{}},
		{Preparation: &PreparationRetryProbe{}, WorkflowFailure: &WorkflowFailure{}},
		{Publish: &PublicationRetryProbe{}, Failed: true},
		{Publish: &PublicationRetryProbe{}, Normalization: &NormalizationReport{}},
		{Publish: &PublicationRetryProbe{}, CheckAction: &CheckActionRequest{}},
	} {
		h := newHarness(t)
		event.ExecutionARN = executionARN
		if _, err := h.r.ReportResult(context.Background(), event); err == nil {
			t.Fatalf("invalid probe accepted: %+v", event)
		}
		if h.requests != 0 {
			t.Fatal("invalid probe contacted GitHub")
		}
	}
}
