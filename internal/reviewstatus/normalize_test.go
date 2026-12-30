package reviewstatus

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

const taskARN = "arn:aws:ecs:us-east-1:123456789012:task/review/0123456789abcdef0123456789abcdef"

func normalizationKey(provider string) string {
	return "runs/" + runID + "/" + manifests.NormalizeResultPath(provider, normID)
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "reviewstatus"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

func branchEvent(provider, attempt string, failure *TaskFailure) Event {
	return Event{ExecutionARN: executionARN, Normalization: &NormalizationReport{ReviewerID: provider, Provider: provider, ProviderAttemptID: attempt, TaskFailure: failure}}
}

func TestBranchNormalizationResultIsDerivedFromArtifacts(t *testing.T) {
	const cause = `{"TaskArn":"` + taskARN + `","StopCode":"TaskFailedToStart","StoppedReason":"PRIVATE_CAUSE_DETAIL"}`
	for _, tc := range []struct {
		name    string
		setup   func(*harness)
		failure *TaskFailure
		want    manifests.NormalizationStatus
	}{
		{"recorded", func(h *harness) { h.provider(0, "success"); h.normalization(0, nil) }, nil, manifests.NormalizationRecorded},
		{"native failure skips Normalize", func(h *harness) { h.provider(0, "native_failed") }, nil, manifests.NormalizationSkippedNativeFailure},
		{"committed Normalize failure", func(h *harness) {
			h.provider(0, "success")
			h.normalization(0, &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "extract", Message: "finding tool was not finished"})
		}, nil, manifests.NormalizationFailed},
		// A task that exited without a manifest is never an empty extraction.
		{"missing manifest", func(h *harness) { h.provider(0, "success") }, nil, manifests.NormalizationFailed},
		{"branch status reads the manifest before document revalidation", func(h *harness) {
			h.provider(0, "success")
			normalized := h.normalization(0, nil)
			doc, err := testevidence.ReadGzip[manifests.NormalizeResult](h.objects[normalized.ManifestPath])
			if err != nil {
				h.t.Fatal(err)
			}
			doc.Findings = []byte(`{"version":"source-extraction.v4"}`)
			doc.Manifest.NormalizationOutput.SizeBytes, doc.Manifest.NormalizationOutput.SHA256 = artifacts.HashBytes(doc.Findings)
			h.objects[normalized.ManifestPath] = testevidence.Gzip(h.t, doc)

			ctx, bucket := h.t.Context(), h.input.Bucket
			run, err := stage.LoadPreparedRun(ctx, h.store, bucket, runID)
			if err != nil {
				h.t.Fatal(err)
			}
			p := h.input.Providers[0]
			provider, err := stage.LoadProviderAttempt(ctx, h.store, bucket, runID, stage.ProviderAttemptIdentity{
				ReviewerID: p.ReviewerID, Provider: p.Provider, AttemptID: p.ProviderAttemptID,
			})
			if err != nil {
				h.t.Fatal(err)
			}
			_, err = stage.LoadNormalization(ctx, h.store, bucket, run, provider, normID)
			var loadErr *stage.NormalizationLoadError
			if !errors.As(err, &loadErr) || loadErr.Reason != stage.NormalizationInvalid {
				h.t.Fatalf("full read accepted the wrong-version document: %v", err)
			}
		}, nil, manifests.NormalizationRecorded},
		{"launch failure", func(h *harness) { h.provider(0, "success") }, &TaskFailure{Error: "States.TaskFailed", Cause: cause}, manifests.NormalizationFailed},
		{"late task failure keeps committed success", func(h *harness) { h.provider(0, "success"); h.normalization(0, nil) }, &TaskFailure{Error: "States.Timeout", Cause: ""}, manifests.NormalizationRecorded},
		{"failed native has nothing to record", func(h *harness) { h.provider(0, "native_failed") }, &TaskFailure{Error: "States.TaskFailed", Cause: cause}, manifests.NormalizationSkippedNativeFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			tc.setup(h)
			logs := captureLogs(t)
			providerBefore := string(h.objects[manifests.ReviewResultPath("codex", "codex", "codexattempt0001")])
			result := invokeBudgetedBranch(t, h, branchEvent("codex", "codexattempt0001", tc.failure))
			want := BranchResult{ReviewerID: "codex", Provider: "codex", ProviderAttemptID: "codexattempt0001", Reconciliation: ReconciliationRecorded, Normalization: tc.want}
			if result.Branch == nil || *result.Branch != want || result.RunID != runID || result.Status != "" {
				t.Fatalf("branch result = %+v", result)
			}
			if h.requests != 0 {
				t.Fatal("branch reporting must not depend on GitHub")
			}
			// The native completion record is never rewritten by normalization reporting.
			if string(h.objects[manifests.ReviewResultPath("codex", "codex", "codexattempt0001")]) != providerBefore {
				t.Fatal("Normalize reporting changed the native outcome")
			}
			if strings.Contains(logs.String(), "PRIVATE_CAUSE_DETAIL") || (tc.want != manifests.NormalizationRecorded) != strings.Contains(logs.String(), `"msg":"review_normalize_branch"`) {
				t.Fatalf("unsafe or missing branch log: %s", logs.String())
			}
			raw, recorded := h.store.Objects[normalizationKey("codex")]
			if tc.name == "launch failure" {
				raw = h.store.Objects["runs/"+runID+"/"+manifests.NormalizeResultPath("codex", normID)]
				doc, err := manifests.ReadNormalizeResult(bytes.NewReader(raw))
				m := doc.Manifest
				if err != nil || m.RecordedBy != "orchestration" || m.Classification != string(reviewer.LaunchFailed) {
					t.Fatalf("launch failure not recorded: %v %s", err, raw)
				}
				evidence := h.store.Objects["runs/"+runID+"/"+m.LaunchEvidence.Path]
				if err := manifests.VerifyNormalizationLaunchEvidence(evidence, m); err != nil {
					t.Fatal(err)
				}
				var e manifests.NormalizationLaunchEvidence
				_ = json.Unmarshal(evidence, &e)
				if e.TaskARN != taskARN || e.ExecutionARN != executionARN || e.Error != "States.TaskFailed" || e.ConsolidationAttemptID != normID || e.ProviderAttemptID != "codexattempt0001" {
					t.Fatalf("launch evidence lost identity: %s", evidence)
				}
				if !strings.Contains(logs.String(), `"task_arn":"`+taskARN+`"`) {
					t.Fatal("task ARN missing from branch log")
				}
			}
			if tc.want == manifests.NormalizationSkippedNativeFailure && recorded {
				t.Fatal("skipped Normalize wrote a record")
			}
			unit := logbudget.NormalizeStatus
			if tc.want == manifests.NormalizationRecorded && tc.failure == nil {
				unit = logbudget.NormalizeRecorded
			}
			logbudgettest.Check(t, unit, logs.Bytes())
		})
	}
}

func TestBranchNormalizationRetriesOnlyProvenPrestartPull(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.provider(0, "success")
	probe := &NormalizationRetryProbe{
		ClusterARN:        "arn:aws:ecs:us-east-1:123456789012:cluster/review",
		TaskDefinitionARN: "arn:aws:ecs:us-east-1:123456789012:task-definition/extract:1",
		Image:             "123456789012.dkr.ecr.us-east-1.amazonaws.com/images@sha256:" + strings.Repeat("a", 64),
	}
	request, _ := json.Marshal(map[string]any{
		"run_id": runID, "bucket": h.input.Bucket, "provider": "codex", "reviewer_id": "codex",
		"provider_attempt_id": "codexattempt0001", "normalization_attempt_id": normID, "fixture": false,
	})
	cause, _ := json.Marshal(map[string]any{
		"TaskArn": taskARN, "ClusterArn": probe.ClusterARN, "TaskDefinitionArn": probe.TaskDefinitionARN,
		"CreatedAt": 1789184759913, "StoppedAt": 1789184824142, "StopCode": "TaskFailedToStart",
		"StoppedReason": "CannotPullContainerError: image manifest unavailable",
		"Containers":    []any{map[string]any{"Name": "host", "Image": probe.Image, "LastStatus": "STOPPED"}},
		"Overrides":     map[string]any{"ContainerOverrides": []any{map[string]any{"Name": "host", "Environment": []any{map[string]any{"Name": "MAR_CLOUD_REQUEST", "Value": string(request)}}}}},
	})
	event := branchEvent("codex", "codexattempt0001", &TaskFailure{Error: "States.TaskFailed", Cause: string(cause)})
	event.Normalization.RetryProbe = probe
	logs := captureLogs(t)
	result := invokeBudgetedBranch(t, h, event)
	if result.NormalizationRetry == nil || !*result.NormalizationRetry || result.Branch != nil {
		t.Fatalf("pre-start retry verdict = %+v", result)
	}
	if _, recorded := h.store.Objects[normalizationKey("codex")]; recorded {
		t.Fatal("retry probe recorded a terminal Normalize failure")
	}
	if h.requests != 0 {
		t.Fatal("retry probe contacted GitHub")
	}

	logbudgettest.Check(t, logbudget.NormalizeRetry, logs.Bytes())

	// A started normalization that exited non-zero is probed too, and refused.
	cause, _ = json.Marshal(map[string]any{
		"TaskArn": taskARN, "ClusterArn": probe.ClusterARN, "TaskDefinitionArn": probe.TaskDefinitionARN,
		"CreatedAt": 1789184759913, "StartedAt": 1789184771234, "StoppedAt": 1789184824142, "StopCode": "EssentialContainerExited",
		"StoppedReason": "Essential container in task exited",
		"Containers":    []any{map[string]any{"Name": "host", "Image": probe.Image, "LastStatus": "STOPPED", "ExitCode": 1}},
		"Overrides":     map[string]any{"ContainerOverrides": []any{map[string]any{"Name": "host", "Environment": []any{map[string]any{"Name": "MAR_CLOUD_REQUEST", "Value": string(request)}}}}},
	})
	event = branchEvent("codex", "codexattempt0001", &TaskFailure{Error: "States.TaskFailed", Cause: string(cause)})
	event.Normalization.RetryProbe = probe
	logs.Reset()
	result = invokeBudgetedBranch(t, h, event)
	if result.NormalizationRetry == nil || *result.NormalizationRetry || result.Branch != nil {
		t.Fatalf("started-task retry verdict = %+v", result)
	}
	logbudgettest.Check(t, logbudget.NormalizeRetry, logs.Bytes())
}

func invokeBudgetedBranch(t *testing.T, h *harness, event Event) Result {
	t.Helper()
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: logbudget.RequestID})
	raw, err := logctxtest.Invoke(t, ctx, logctx.LambdaWithStart(h.r.ReportResult), event)
	var result Result
	if err != nil || json.Unmarshal(raw, &result) != nil {
		t.Fatalf("branch response = %s, %v", raw, err)
	}
	return result
}

func TestBranchNormalizationReportFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event Event
		setup func(*harness)
	}{
		{"branch outside execution", branchEvent("codex", "otherattempt0001", nil), func(h *harness) { h.provider(0, "success") }},
		{"reviewer mismatch", Event{ExecutionARN: executionARN, Normalization: &NormalizationReport{ReviewerID: "claude", Provider: "codex", ProviderAttemptID: "codexattempt0001"}}, func(h *harness) { h.provider(0, "success") }},
		{"combined with join", Event{ExecutionARN: executionARN, Join: &JoinObservation{Decision: "passed"}, Normalization: &NormalizationReport{ReviewerID: "codex", Provider: "codex", ProviderAttemptID: "codexattempt0001"}}, func(h *harness) { h.provider(0, "success") }},
		{"unverifiable native", branchEvent("codex", "codexattempt0001", nil), func(h *harness) {
			h.provider(0, "success")
			h.objects[manifests.ReviewResultPath("codex", "codex", "codexattempt0001")] = []byte("tampered")
		}},
		{"launch failure cannot be recorded", branchEvent("codex", "codexattempt0001", &TaskFailure{Error: "States.TaskFailed"}), func(h *harness) {
			h.provider(0, "success")
			h.store.fail = true
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			tc.setup(h)
			result, err := h.r.ReportResult(context.Background(), tc.event)
			if err == nil || result.Branch != nil {
				t.Fatalf("must fail without a branch result: %+v %v", result, err)
			}
			if _, ok := h.store.Objects[normalizationKey("codex")]; ok {
				t.Fatal("failed report wrote an Normalize record")
			}
			if h.requests != 0 {
				t.Fatal("branch reporting must not update GitHub")
			}
		})
	}
}

// A launch failure that could not be recorded leaves no durable branch
// evidence; its Error says so, with the branch identity and recording cause.
func TestUnrecordedLaunchFailureIsABranchError(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.provider(0, "success")
	h.store.fail = true
	logs := captureLogs(t)
	cause := `{"TaskArn":"` + logbudget.TaskARN + `","Detail":"PRIVATE_CAUSE_DETAIL"}`
	if _, err := h.r.ReportResult(context.Background(), branchEvent("codex", "codexattempt0001", &TaskFailure{Error: "States.TaskFailed", Cause: cause})); err == nil {
		t.Fatal("unrecorded launch failure reported success")
	}
	record := oneRecord(t, logs, "review_normalize_branch")
	if record["level"] != "ERROR" || record["task_failure"] != true || record["failure_recorded"] != false ||
		record["record_failure"] == nil || record["record_failure"] == "" || record["task_arn"] != logbudget.TaskARN ||
		record["workflow_error"] != "States.TaskFailed" || record["derivation_failed"] != nil || strings.Contains(logs.String(), "PRIVATE_CAUSE_DETAIL") {
		t.Fatalf("branch record = %v", record)
	}
}

func TestCheckReportsNormalizationSeparatelyFromNativeOutcome(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.provider(0, "success")
	h.normalization(0, nil)
	h.provider(1, "success")
	// The claude normalization task failed to launch; reporting records it.
	if _, err := h.r.ReportResult(context.Background(), branchEvent("claude", "claudeattempt001", &TaskFailure{Error: "ECS.AmazonECSException", Cause: "capacity unavailable"})); err != nil {
		t.Fatal(err)
	}
	h.normalized("invalid_output")
	h.execution.description.Status = types.ExecutionStatusSucceeded
	h.execution.history = []types.HistoryEvent{entered(1, "Finalize"), ended(2, 1, types.HistoryEventTypeTaskSucceeded)}
	c := h.report(t)
	for _, want := range []string{"**codex:** finished successfully", "**codex Normalize:** finished successfully", "**claude:** finished successfully", "**claude Normalize (Codex):** stopped without saving a result", "The Normalize task stopped before it could report what went wrong"} {
		if !strings.Contains(c.Output.Summary, want) {
			t.Fatalf("missing %q:\n%s", want, c.Output.Summary)
		}
	}
	// The workflow cannot tell a task that never started from one that
	// crashed after starting, so the Check must not claim it could not start.
	if strings.Contains(c.Output.Summary, "could not start") {
		t.Fatalf("orchestration-recorded Normalize claimed a launch failure:\n%s", c.Output.Summary)
	}
	if c.Conclusion != "failure" {
		t.Fatalf("Normalize failure hidden: %+v", c)
	}
}

func TestCheckNormalizationProgressAndInvalidRecords(t *testing.T) {
	iteration := func(id int64, index int32) types.HistoryEvent {
		return types.HistoryEvent{Id: id, Type: types.HistoryEventTypeMapIterationStarted, MapIterationStartedEventDetails: &types.MapIterationEventDetails{Index: index}}
	}
	normalize := func(id, previous int64) types.HistoryEvent {
		return types.HistoryEvent{Id: id, PreviousEventId: previous, Type: types.HistoryEventTypeTaskStateEntered, StateEnteredEventDetails: &types.StateEnteredEventDetails{Name: aws.String("ReviewMachineExtract")}}
	}
	t.Run("running while sibling still reviews", func(t *testing.T) {
		h := newHarness(t)
		h.prepared()
		h.provider(0, "success")
		h.execution.history = []types.HistoryEvent{iteration(1, 0), iteration(2, 1), normalize(3, 1), entered(4, "ClaudeReview1")}
		c := h.report(t)
		if c.Status != "in_progress" || !strings.Contains(c.Output.Summary, "**codex Normalize:** running") || !strings.Contains(c.Output.Summary, "**claude:** running") {
			t.Fatalf("progress = %s", c.Output.Summary)
		}
	})
	t.Run("Normalize task failed without record", func(t *testing.T) {
		h := newHarness(t)
		h.prepared()
		h.provider(0, "success")
		h.execution.history = []types.HistoryEvent{iteration(1, 0), normalize(2, 1), ended(3, 2, types.HistoryEventTypeTaskFailed)}
		c := h.report(t)
		if !strings.Contains(c.Output.Summary, "**codex Normalize:** failed") {
			t.Fatalf("summary = %s", c.Output.Summary)
		}
	})
	t.Run("guarded retry lifecycle", func(t *testing.T) {
		// These are the public Step Functions states emitted after a pull
		// failure, including the waits which prove that recovery was admitted.
		for _, state := range []string{"ExtractRetryWait1", "ExtractRetry2", "ExtractRetryWait2", "ExtractRetry3"} {
			t.Run(state, func(t *testing.T) {
				h := newHarness(t)
				h.prepared()
				h.provider(0, "success")
				typ := types.HistoryEventTypeTaskStateEntered
				if strings.Contains(state, "Wait") {
					typ = types.HistoryEventTypeWaitStateEntered
				}
				h.execution.history = []types.HistoryEvent{iteration(1, 0), normalize(2, 1), ended(3, 2, types.HistoryEventTypeTaskFailed), {
					Id: 4, PreviousEventId: 3, Type: typ,
					StateEnteredEventDetails: &types.StateEnteredEventDetails{Name: aws.String("ReviewMachine" + state)},
				}}
				c := h.report(t)
				if c.Status != "in_progress" || !strings.Contains(c.Output.Summary, "**codex Normalize:** running") {
					t.Fatalf("recovery progress = %s", c.Output.Summary)
				}
				if typ == types.HistoryEventTypeTaskStateEntered {
					h.execution.history = append(h.execution.history, ended(5, 4, types.HistoryEventTypeTaskFailed))
					if c = h.report(t); !strings.Contains(c.Output.Summary, "**codex Normalize:** failed") {
						t.Fatalf("failed retry = %s", c.Output.Summary)
					}
				}
				h.normalization(0, nil)
				if c = h.report(t); !strings.Contains(c.Output.Summary, "**codex Normalize:** finished successfully") {
					t.Fatalf("committed recovery = %s", c.Output.Summary)
				}
			})
		}
	})
	t.Run("retry probe alone does not admit recovery", func(t *testing.T) {
		h := newHarness(t)
		h.prepared()
		h.provider(0, "success")
		h.execution.history = []types.HistoryEvent{iteration(1, 0), normalize(2, 1), ended(3, 2, types.HistoryEventTypeTaskFailed), {
			Id: 4, PreviousEventId: 3, Type: types.HistoryEventTypeTaskStateEntered,
			StateEnteredEventDetails: &types.StateEnteredEventDetails{Name: aws.String("ReviewMachineExtractRetryProbe1")},
		}, ended(5, 4, types.HistoryEventTypeTaskSucceeded)}
		if c := h.report(t); !strings.Contains(c.Output.Summary, "**codex Normalize:** failed") {
			t.Fatalf("probe progress = %s", c.Output.Summary)
		}
	})
	t.Run("corrupt record", func(t *testing.T) {
		h := newHarness(t)
		h.prepared()
		h.provider(0, "success")
		h.normalization(0, nil)
		h.store.Objects[normalizationKey("codex")] = []byte("[]\n\n")
		h.execution.description.Status = types.ExecutionStatusFailed
		c := h.report(t)
		if c.Conclusion != "failure" || !strings.Contains(c.Output.Summary, "**codex Normalize:** the saved result is damaged") {
			t.Fatalf("summary = %s", c.Output.Summary)
		}
	})
	t.Run("unreadable store is a reporting error", func(t *testing.T) {
		h := newHarness(t)
		h.prepared()
		h.provider(0, "success")
		h.r.Evidence = &unreadableStore{h.store}
		err := h.r.Report(context.Background(), Event{ExecutionARN: executionARN})
		if err == nil || len(h.checks) != 1 || !strings.Contains(h.checks[0].Output.Summary, "**codex Normalize:** MAR could not save or read this run's files in S3") {
			t.Fatalf("err=%v checks=%+v", err, h.checks)
		}
	})
}

// A storage failure while reading a committed normalization record says nothing
// about the record. The branch report fails as a retryable artifact-transfer
// reporting error (never a failed branch result or invalid_manifest), and the
// Check shows the transfer failure instead of an invalid record.
func TestNormalizationStorageFailureIsARetryableReportingError(t *testing.T) {
	setup := func(t *testing.T) *harness {
		h := newHarness(t)
		h.prepared()
		h.provider(0, "success")
		h.normalization(0, nil)
		h.r.Evidence = &throttledStore{evidenceStore: h.store, key: normalizationKey("codex")}
		return h
	}
	t.Run("branch", func(t *testing.T) {
		h := setup(t)
		logs := captureLogs(t)
		result, err := h.r.ReportResult(context.Background(), branchEvent("codex", "codexattempt0001", nil))
		var classified *reviewer.Error
		if !errors.As(err, &classified) || classified.Classification != reviewer.ArtifactTransfer || classified.Message != "Normalize record could not be read from storage" || result.Branch != nil {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		record := oneRecord(t, logs, "review_normalize_branch")
		if record["level"] != "ERROR" || record["derivation_failed"] != true || record["extraction"] != "" ||
			record["reviewer_id"] != "codex" || record["provider_attempt_id"] != "codexattempt0001" || record["task_failure"] != false {
			t.Fatalf("branch record = %v", record)
		}
		if strings.Contains(logs.String(), "PRIVATE_SDK_TEXT") {
			t.Fatalf("service text leaked: %s", logs)
		}
	})
	t.Run("check", func(t *testing.T) {
		h := setup(t)
		err := h.r.Report(context.Background(), Event{ExecutionARN: executionARN})
		var classified *reviewer.Error
		if !errors.As(err, &classified) || classified.Classification != reviewer.ArtifactTransfer || len(h.checks) != 1 {
			t.Fatalf("err=%v checks=%d", err, len(h.checks))
		}
		summary := h.checks[0].Output.Summary
		if !strings.Contains(summary, "**codex Normalize:** MAR could not save or read this run's files in S3") || strings.Contains(summary, "the saved result is damaged") {
			t.Fatalf("summary = %s", summary)
		}
	})
}

// throttledStore answers GetObject of one existing key with a retryable S3
// service failure, the shape the production store returns.
type throttledStore struct {
	*evidenceStore
	key string
}

func (s *throttledStore) ExactObjectExists(_ context.Context, _, key string) (bool, error) {
	_, ok := s.get(key)
	return ok, nil
}

func (s *throttledStore) GetExact(ctx context.Context, bucket, key string, dest io.Writer, maxBytes int64) (int64, string, error) {
	if key == s.key {
		return 0, "", artifacts.ServiceFailure(ctx, "S3", "GetObject", key, &smithy.GenericAPIError{Code: "SlowDown", Message: "PRIVATE_SDK_TEXT"})
	}
	return s.evidenceStore.GetExact(ctx, bucket, key, dest, maxBytes)
}

type unreadableStore struct{ *evidenceStore }

func (s *unreadableStore) GetExact(ctx context.Context, bucket, key string, dest io.Writer, max int64) (int64, string, error) {
	if !strings.Contains(key, "/normalize/") {
		return s.evidenceStore.GetExact(ctx, bucket, key, dest, max)
	}
	return 0, "", errors.New("access denied")
}

func TestFidelityWarningsAreVisibleWithoutFailingOrLeakingReasons(t *testing.T) {
	const reason = "PRIVATE_REASON the comment claims a crash the source only suspects"
	setup := func(t *testing.T) (*harness, []manifests.FidelityWarningRecord) {
		h := newHarness(t)
		h.prepared()
		h.provider(0, "success")
		codex := h.normalization(0, nil)
		h.provider(1, "success")
		claude := h.normalization(1, nil)
		link := func(r stage.NormalizationResult) manifests.LinkedObject {
			return manifests.LinkedObject{Path: r.ManifestPath, SizeBytes: r.ManifestSize, SHA256: r.ManifestSHA256}
		}
		warnings := []manifests.FidelityWarningRecord{
			{FindingID: "codex-entry-1", Provider: "codex", ProviderAttemptID: "codexattempt0001", Normalization: link(codex), GroupRepresentative: "codex-entry-1", Selected: true, Reason: reason},
			{FindingID: "claude-entry-1", Provider: "claude", ProviderAttemptID: "claudeattempt001", Normalization: link(claude), GroupRepresentative: "codex-entry-1", Reason: reason},
		}
		h.execution.description.Status = types.ExecutionStatusSucceeded
		h.execution.history = []types.HistoryEvent{entered(1, "Finalize"), ended(2, 1, types.HistoryEventTypeTaskSucceeded)}
		return h, warnings
	}
	t.Run("warnings succeed", func(t *testing.T) {
		h, warnings := setup(t)
		h.normalized("success", warnings...)
		logs := captureLogs(t)
		c := h.report(t)
		if strings.Contains(logs.String(), `"msg":"review_report_fidelity_warnings"`) {
			t.Fatalf("verified warning count repeated in logs: %s", logs)
		}
		for _, want := range []string{"**Fidelity warnings:** 2 advisory", "codex-entry-1 from codex: published comment", "claude-entry-1 from claude: grouped duplicate, not the published comment", "saved privately for run"} {
			if !strings.Contains(c.Output.Summary, want) {
				t.Fatalf("missing %q:\n%s", want, c.Output.Summary)
			}
		}
		if c.Conclusion != "success" || strings.Contains(c.Output.Summary, "PRIVATE_REASON") || strings.Contains(logs.String(), "PRIVATE_REASON") {
			t.Fatalf("warnings failed the review or leaked reasons: %+v", c)
		}
	})
	t.Run("no warnings is not claimed as fidelity", func(t *testing.T) {
		h, _ := setup(t)
		h.normalized("success")
		logs := captureLogs(t)
		c := h.report(t)
		if c.Conclusion != "success" || strings.Contains(c.Output.Summary, "Fidelity") {
			t.Fatalf("check = %+v", c)
		}
		if strings.Contains(logs.String(), `"msg":"review_report_fidelity_warnings"`) {
			t.Fatalf("verified empty warning count repeated in logs: %s", logs)
		}
	})
	for _, damage := range []string{"corrupt", "missing"} {
		t.Run(damage+" record fails", func(t *testing.T) {
			h, warnings := setup(t)
			h.normalized("success", warnings...)
			result := h.consolidationResult()
			if damage == "missing" {
				result.Warnings = nil
			} else {
				result.Warnings = bytes.Replace(result.Warnings, []byte("codex-entry-1"), []byte("codex-entry-9"), 1)
			}
			h.objects[manifests.ConsolidateResultPath(normID)] = testevidence.Gzip(t, result)
			logs := captureLogs(t)
			// The workflow's own final report, after Publish succeeded but
			// while the execution still runs, shows the record but does not
			// log it; the report after the execution ends logs it once.
			h.execution.description.Status = types.ExecutionStatusRunning
			h.report(t)
			if strings.Contains(logs.String(), "review_evidence_unavailable") {
				t.Fatalf("running execution logged lost evidence: %s", logs)
			}
			logs.Reset()
			h.execution.description.Status = types.ExecutionStatusSucceeded
			c := h.report(t)
			if c.Conclusion != "failure" || !strings.Contains(c.Output.Summary, "**Fidelity warnings record:**") || strings.Contains(c.Output.Summary, "PRIVATE_REASON") {
				t.Fatalf("check = %+v", c)
			}
			// Committed consolidation referenced the record, so a missing one is
			// lost evidence like a corrupt one.
			want := "invalid_manifest"
			record := oneRecord(t, logs, "review_evidence_unavailable")
			if record["level"] != "ERROR" || record["evidence"] != "fidelity_warnings" || record["classification"] != want || record["run_id"] == nil ||
				strings.Contains(logs.String(), "PRIVATE_REASON") {
				t.Fatalf("evidence record = %v", record)
			}
		})
	}
}

// listedStore models the status role's prefix-conditioned ListBucket grant:
// GetObject on an absent key is denied (403), so only an exact-key listing
// proves absence. deny lists keys whose listing is itself denied.
type listedStore struct {
	*evidenceStore
	deny map[string]bool
}

func (s *listedStore) ExactObjectExists(ctx context.Context, _, key string) (bool, error) {
	if s.deny[key] {
		return false, artifacts.ServiceFailure(ctx, "S3", "ListObjectsV2", key, &smithy.GenericAPIError{Code: "AccessDenied"})
	}
	_, ok := s.get(key)
	return ok, nil
}

func (s *listedStore) GetExact(ctx context.Context, bucket, key string, dest io.Writer, maxBytes int64) (int64, string, error) {
	if _, ok := s.get(key); !ok {
		return 0, "", artifacts.ServiceFailure(ctx, "S3", "GetObject", key, &smithy.GenericAPIError{Code: "AccessDenied"})
	}
	return s.evidenceStore.GetExact(ctx, bucket, key, dest, maxBytes)
}

func TestInProgressNormalizationAbsenceLogsNoServiceFailure(t *testing.T) {
	iteration := types.HistoryEvent{Id: 1, Type: types.HistoryEventTypeMapIterationStarted, MapIterationStartedEventDetails: &types.MapIterationEventDetails{Index: 0}}
	setup := func(t *testing.T, deny bool) *harness {
		h := newHarness(t)
		h.prepared()
		h.provider(0, "success")
		// The codex review succeeded and Normalize has not written its record.
		h.r.Evidence = &listedStore{evidenceStore: h.store, deny: map[string]bool{normalizationKey("codex"): deny}}
		h.execution.history = []types.HistoryEvent{iteration, entered(2, "ClaudeReview1")}
		return h
	}
	t.Run("absent record is pending without an error record", func(t *testing.T) {
		h := setup(t, false)
		logs := captureLogs(t)
		c := h.report(t)
		if c.Status != "in_progress" || !strings.Contains(c.Output.Summary, "**codex Normalize:**") || strings.Contains(c.Output.Summary, "**codex Normalize:** MAR could not save or read this run's files in S3") {
			t.Fatalf("summary = %s", c.Output.Summary)
		}
		for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
			var record map[string]any
			if json.Unmarshal([]byte(line), &record) == nil && (record["level"] == "ERROR" || record["msg"] == "service_failure") {
				t.Fatalf("healthy in-progress report logged %s", line)
			}
		}
	})
	t.Run("denied listing is a failure, not absence", func(t *testing.T) {
		h := setup(t, true)
		err := h.r.Report(context.Background(), Event{ExecutionARN: executionARN})
		if d, ok := artifacts.ServiceDetails(err); !ok || d.Operation != "ListObjectsV2" || d.Code != "AccessDenied" {
			t.Fatalf("denied listing was hidden: %v", err)
		}
		if len(h.checks) != 1 || !strings.Contains(h.checks[0].Output.Summary, "**codex Normalize:** MAR could not save or read this run's files in S3") {
			t.Fatalf("denied listing was reported as absence: %+v", h.checks)
		}
	})
}

// The Check update that follows one branch's native review also returns that
// branch's verified native outcome. Only a committed failure lets the workflow
// skip normalization; unverifiable evidence returns no outcome and never fails
// the Check update, so the normalization task's own guard decides.
func TestProviderReportReturnsVerifiedNativeOutcome(t *testing.T) {
	codex := BranchIdentity{ReviewerID: "codex", Provider: "codex", ProviderAttemptID: "codexattempt0001"}
	for _, tc := range []struct {
		name    string
		class   string
		corrupt bool
		want    string
	}{
		{"committed failure", "native_failed", false, "failed"},
		{"usage limit", "usage_limit", false, "failed"},
		{"success", "success", false, "success"},
		{"missing record", "", false, ""},
		{"corrupt record", "native_failed", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			h := newHarness(t)
			h.prepared()
			if tc.class != "" {
				h.provider(0, tc.class)
			}
			if tc.corrupt {
				h.objects[manifests.ReviewResultPath("codex", "codex", "codexattempt0001")] = []byte(`{"outcome":"failed"}`)
			}
			result, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN, ProviderBranch: &codex})
			if err != nil || len(h.checks) != 1 {
				t.Fatalf("Check update failed: %v checks=%d", err, len(h.checks))
			}
			if tc.want == "" {
				if result.Native != nil {
					t.Fatalf("unverified outcome returned: %+v", result.Native)
				}
				return
			}
			if result.Native == nil || result.Native.BranchIdentity != codex || result.Native.Outcome != tc.want {
				t.Fatalf("native=%+v", result.Native)
			}
			// The reporter verified a failure; the workflow, not the reporter,
			// decides whether normalization is skipped.
			verified := strings.Count(logs.String(), `"msg":"native_outcome_verified"`)
			if strings.Contains(logs.String(), `"msg":"work_skipped"`) || verified != 0 {
				t.Fatalf("native outcome logs: %s", logs)
			}
		})
	}
	h := newHarness(t)
	h.prepared()
	for name, event := range map[string]Event{
		"unknown branch": {ExecutionARN: executionARN, ProviderBranch: &BranchIdentity{ReviewerID: "codex", Provider: "codex", ProviderAttemptID: "otherattempt0001"}},
		"with Normalize": {ExecutionARN: executionARN, ProviderBranch: &codex, Normalization: &NormalizationReport{ReviewerID: "codex", Provider: "codex", ProviderAttemptID: "codexattempt0001"}},
	} {
		if _, err := h.r.ReportResult(context.Background(), event); reviewer.Classify(err) != reviewer.InvalidRequest {
			t.Errorf("%s: err=%v", name, err)
		}
	}
}
