package reviewstatus

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
)

func TestConsolidationRetryProbeBindsAggregateBeforeAnyModelStarted(t *testing.T) {
	for _, stored := range []bool{false, true} {
		mode := "fixture roster"
		if stored {
			mode = "stored execution input"
		}
		t.Run(mode, func(t *testing.T) {
			for _, tc := range []struct {
				name   string
				change func(map[string]any, map[string]any, *ConsolidationRetryProbe)
			}{
				{"proven pre-start pull", nil},
				{"task started", func(task, _ map[string]any, _ *ConsolidationRetryProbe) { task["StartedAt"] = 1789184801158 }},
				{"container started", func(task, _ map[string]any, _ *ConsolidationRetryProbe) {
					task["Containers"].([]any)[0].(map[string]any)["StartedAt"] = 1789184801158
				}},
				{"container exited", func(task, _ map[string]any, _ *ConsolidationRetryProbe) {
					task["Containers"].([]any)[0].(map[string]any)["ExitCode"] = 0
				}},
				{"wrong image", func(task, _ map[string]any, _ *ConsolidationRetryProbe) {
					task["Containers"].([]any)[0].(map[string]any)["Image"] = "different-image"
				}},
				{"wrong task definition", func(task, _ map[string]any, _ *ConsolidationRetryProbe) { task["TaskDefinitionArn"] = "other:1" }},
				{"wrong cluster", func(task, _ map[string]any, _ *ConsolidationRetryProbe) { task["ClusterArn"] = "other-cluster" }},
				{"not a pull failure", func(task, _ map[string]any, _ *ConsolidationRetryProbe) { task["StoppedReason"] = "OutOfMemoryError" }},
				{"wrong run", func(_, req map[string]any, _ *ConsolidationRetryProbe) { req["run_id"] = "otherrun00000001" }},
				{"wrong bucket", func(_, req map[string]any, _ *ConsolidationRetryProbe) { req["bucket"] = "other-bucket" }},
				{"wrong repository", func(_, req map[string]any, _ *ConsolidationRetryProbe) { req["repository"] = "other/repository" }},
				{"wrong PR", func(_, req map[string]any, _ *ConsolidationRetryProbe) { req["pull_number"] = 8 }},
				{"wrong generation", func(_, req map[string]any, _ *ConsolidationRetryProbe) {
					req["normalization_attempt_id"] = "othernorm0000001"
				}},
				{"wrong stored input path", func(_, req map[string]any, _ *ConsolidationRetryProbe) {
					req["stored_input_path"] = "recovery/2/execution-input.json"
				}},
				{"wrong fixture flag", func(_, req map[string]any, _ *ConsolidationRetryProbe) { req["fixture"] = stored }},
				{"wrong publication flag", func(_, req map[string]any, _ *ConsolidationRetryProbe) { req["skip_github"] = stored }},
				{"unexpected native recovery metadata", func(_, req map[string]any, _ *ConsolidationRetryProbe) {
					req["recovery"] = map[string]any{"generation": 1}
				}},
				{"wrong input descriptor or roster", func(_, req map[string]any, _ *ConsolidationRetryProbe) {
					if stored {
						req["stored_input"].(map[string]any)["sha256"] = strings.Repeat("b", 64)
					} else {
						req["providers"].([]any)[0].(map[string]any)["provider_attempt_id"] = "otherattempt0001"
					}
				}},
				{"wrong input size or instance", func(_, req map[string]any, _ *ConsolidationRetryProbe) {
					if stored {
						req["stored_input"].(map[string]any)["size_bytes"] = 101
					} else {
						req["providers"].([]any)[0].(map[string]any)["reviewer_id"] = "other-instance"
					}
				}},
				{"mixed input forms", func(_, req map[string]any, _ *ConsolidationRetryProbe) {
					if stored {
						req["providers"] = []any{map[string]any{"provider": "codex", "provider_attempt_id": "codexattempt0001"}}
					} else {
						req["stored_input"] = map[string]any{"size_bytes": 100, "sha256": strings.Repeat("a", 64)}
					}
				}},
				{"duplicate host request", func(task, _ map[string]any, _ *ConsolidationRetryProbe) {
					override := task["Overrides"].(map[string]any)["ContainerOverrides"].([]any)[0].(map[string]any)
					override["Environment"] = []any{map[string]any{"Name": "MAR_CLOUD_REQUEST", "Value": "{}"}, map[string]any{"Name": "MAR_CLOUD_REQUEST", "Value": "{}"}}
				}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					h := newHarness(t)
					if stored {
						h.input.StoredInput = &manifests.FixedObjectIdentity{SizeBytes: 100, SHA256: strings.Repeat("a", 64)}
						h.input.StoredInputPath = "recovery/1/execution-input.json"
					}
					raw, _ := json.Marshal(h.input)
					h.execution.description.Input = aws.String(string(raw))
					probe := &ConsolidationRetryProbe{Task: StageRetryProbe{ClusterARN: "cluster", TaskDefinitionARN: "normalize:1", Image: "image@sha256:" + strings.Repeat("a", 64)}, Fixture: !stored, SkipGitHub: !stored}
					request := cloudstage.ConsolidateRequest{RunID: runID, Bucket: h.input.Bucket, Repository: h.input.Repository, PullNumber: 7, ConsolidationAttemptID: normID, StoredInput: h.input.StoredInput, StoredInputPath: h.input.StoredInputPath, Fixture: !stored, SkipGitHub: !stored}
					if !stored {
						request.Providers = h.input.Providers
					}
					raw, _ = json.Marshal(request)
					var req map[string]any
					json.Unmarshal(raw, &req)
					task := map[string]any{"TaskArn": taskARN, "ClusterArn": probe.Task.ClusterARN, "TaskDefinitionArn": probe.Task.TaskDefinitionARN, "CreatedAt": 1789184759913, "StoppedAt": 1789184824142, "StopCode": "TaskFailedToStart", "StoppedReason": "CannotPullContainerError: PRIVATE_DIAGNOSTIC", "Containers": []any{map[string]any{"Name": "host", "Image": probe.Task.Image, "LastStatus": "STOPPED"}}, "Overrides": map[string]any{"ContainerOverrides": []any{map[string]any{"Name": "host", "Environment": []any{map[string]any{"Name": "MAR_CLOUD_REQUEST", "Value": ""}}}}}}
					if tc.change != nil {
						tc.change(task, req, probe)
					}
					raw, _ = json.Marshal(req)
					task["Overrides"].(map[string]any)["ContainerOverrides"].([]any)[0].(map[string]any)["Environment"].([]any)[0].(map[string]any)["Value"] = string(raw)
					raw, _ = json.Marshal(task)
					probe.TaskFailure = &TaskFailure{Error: "States.TaskFailed", Cause: string(raw)}
					logs := captureLogs(t)
					result, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN, Consolidation: probe})
					if err != nil || result.ConsolidationRetry == nil || *result.ConsolidationRetry != (tc.change == nil) || result.Branch != nil || result.Status != "" {
						t.Fatalf("aggregate verdict=%+v error=%v", result, err)
					}
					if h.requests != 0 || strings.Contains(logs.String(), "PRIVATE_DIAGNOSTIC") {
						t.Fatal("probe contacted GitHub or exposed private cause")
					}
					for key := range h.store.objects {
						if !strings.Contains(key, "/status/timing/") {
							t.Fatalf("probe committed a terminal artifact: %s", key)
						}
					}
				})
			}
		})
	}
}

func TestConsolidationGuardedRecoveryProgress(t *testing.T) {
	for _, state := range []string{"NormalizeRetryWait1", "NormalizeRetry2", "NormalizeRetryWait2", "NormalizeRetry3", "NormalizeRetryProbe1"} {
		t.Run(state, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			for i := range h.input.Providers {
				h.provider(i, "success")
				h.normalization(i, nil)
			}
			typ := types.HistoryEventTypeTaskStateEntered
			if strings.Contains(state, "Wait") {
				typ = types.HistoryEventTypeWaitStateEntered
			}
			h.execution.history = []types.HistoryEvent{entered(1, "Normalize"), ended(2, 1, types.HistoryEventTypeTaskFailed), {Id: 3, PreviousEventId: 2, Type: typ, StateEnteredEventDetails: &types.StateEnteredEventDetails{Name: aws.String("ReviewMachine" + state)}}}
			want := "running"
			if strings.Contains(state, "Probe") {
				want = "failed"
			}
			if c := h.report(t); c.Status != "in_progress" || !strings.Contains(c.Output.Summary, "**Consolidate:** "+want) {
				t.Fatalf("recovery progress=%s", c.Output.Summary)
			}
			if typ == types.HistoryEventTypeTaskStateEntered && !strings.Contains(state, "Probe") {
				h.execution.history = append(h.execution.history, ended(4, 3, types.HistoryEventTypeTaskFailed))
				if c := h.report(t); !strings.Contains(c.Output.Summary, "**Consolidate:** failed") {
					t.Fatalf("retry failure hidden: %s", c.Output.Summary)
				}
			}
		})
	}
}
