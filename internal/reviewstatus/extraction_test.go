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
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

const taskARN = "arn:aws:ecs:us-east-1:123456789012:task/review/0123456789abcdef0123456789abcdef"

func extractionKey(provider string) string {
	return "runs/" + runID + "/" + manifests.ExtractionAttemptPath(provider, normID)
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
	return Event{ExecutionARN: executionARN, Extraction: &ExtractionReport{ReviewerID: provider, Provider: provider, ProviderAttemptID: attempt, TaskFailure: failure}}
}

func TestBranchExtractionResultIsDerivedFromArtifacts(t *testing.T) {
	const cause = `{"TaskArn":"` + taskARN + `","StopCode":"TaskFailedToStart","StoppedReason":"PRIVATE_CAUSE_DETAIL"}`
	for _, tc := range []struct {
		name    string
		setup   func(*harness)
		failure *TaskFailure
		want    manifests.ExtractionStatus
	}{
		{"recorded", func(h *harness) { h.provider(0, "success"); h.extraction(0, nil) }, nil, manifests.ExtractionRecorded},
		{"native failure skips extraction", func(h *harness) { h.provider(0, "native_failed") }, nil, manifests.ExtractionSkippedNativeFailure},
		{"committed extraction failure", func(h *harness) {
			h.provider(0, "success")
			h.extraction(0, &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "extract", Message: "finding tool was not finished"})
		}, nil, manifests.ExtractionFailed},
		// A task that exited without a manifest is never an empty extraction.
		{"missing manifest", func(h *harness) { h.provider(0, "success") }, nil, manifests.ExtractionFailed},
		{"corrupt extraction document", func(h *harness) {
			h.provider(0, "success")
			h.extraction(0, nil)
			h.store.objects["runs/"+runID+"/"+manifests.ExtractionPath("codex", normID, manifests.ExtractionOutputName)] = []byte(`{"version":"source-extraction.v4"}`)
		}, nil, manifests.ExtractionFailed},
		{"corrupt manifest", func(h *harness) {
			h.provider(0, "success")
			h.extraction(0, nil)
			h.store.objects[extractionKey("codex")] = []byte(`{"schema_version":"extraction-attempt-manifest.v1"}`)
		}, nil, manifests.ExtractionFailed},
		{"launch failure", func(h *harness) { h.provider(0, "success") }, &TaskFailure{Error: "States.TaskFailed", Cause: cause}, manifests.ExtractionFailed},
		{"late task failure keeps committed success", func(h *harness) { h.provider(0, "success"); h.extraction(0, nil) }, &TaskFailure{Error: "States.Timeout", Cause: ""}, manifests.ExtractionRecorded},
		{"failed native has nothing to record", func(h *harness) { h.provider(0, "native_failed") }, &TaskFailure{Error: "States.TaskFailed", Cause: cause}, manifests.ExtractionSkippedNativeFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			tc.setup(h)
			logs := captureLogs(t)
			providerBefore := string(h.objects[manifests.ProviderAttemptPath("codex", "codexattempt0001")])
			result := invokeBudgetedBranch(t, h, branchEvent("codex", "codexattempt0001", tc.failure))
			want := BranchResult{ReviewerID: "codex", Provider: "codex", ProviderAttemptID: "codexattempt0001", Reconciliation: ReconciliationRecorded, Extraction: tc.want}
			if result.Branch == nil || *result.Branch != want || result.RunID != runID || result.Status != "" {
				t.Fatalf("branch result = %+v", result)
			}
			if h.requests != 0 {
				t.Fatal("branch reporting must not depend on GitHub")
			}
			// The native completion record is never rewritten by extraction reporting.
			if string(h.objects[manifests.ProviderAttemptPath("codex", "codexattempt0001")]) != providerBefore {
				t.Fatal("extraction reporting changed the native outcome")
			}
			if strings.Contains(logs.String(), "PRIVATE_CAUSE_DETAIL") || (tc.want != manifests.ExtractionRecorded) != strings.Contains(logs.String(), `"msg":"review_extraction_branch"`) {
				t.Fatalf("unsafe or missing branch log: %s", logs.String())
			}
			raw, recorded := h.store.objects[extractionKey("codex")]
			if tc.name == "launch failure" {
				m, err := manifests.DecodeExtractionAttempt(raw)
				if err != nil || m.RecordedBy != "orchestration" || m.Classification != string(reviewer.LaunchFailed) {
					t.Fatalf("launch failure not recorded: %v %s", err, raw)
				}
				evidence := h.store.objects["runs/"+runID+"/"+m.LaunchEvidence.Path]
				if err := manifests.VerifyExtractionLaunchEvidence(evidence, m); err != nil {
					t.Fatal(err)
				}
				var e manifests.ExtractionLaunchEvidence
				_ = json.Unmarshal(evidence, &e)
				if e.TaskARN != taskARN || e.ExecutionARN != executionARN || e.Error != "States.TaskFailed" || e.NormalizationAttemptID != normID || e.ProviderAttemptID != "codexattempt0001" {
					t.Fatalf("launch evidence lost identity: %s", evidence)
				}
				if !strings.Contains(logs.String(), `"task_arn":"`+taskARN+`"`) {
					t.Fatal("task ARN missing from branch log")
				}
			}
			if tc.want == manifests.ExtractionSkippedNativeFailure && recorded {
				t.Fatal("skipped extraction wrote a record")
			}
			logbudgettest.Check(t, logbudget.ExtractStatus, logs.Bytes())
		})
	}
}

func TestBranchExtractionRetriesOnlyProvenPrestartPull(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.provider(0, "success")
	probe := &ExtractionRetryProbe{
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
	event.Extraction.RetryProbe = probe
	logs := captureLogs(t)
	result := invokeBudgetedBranch(t, h, event)
	if result.ExtractionRetry == nil || !*result.ExtractionRetry || result.Branch != nil {
		t.Fatalf("pre-start retry verdict = %+v", result)
	}
	if _, recorded := h.store.objects[extractionKey("codex")]; recorded {
		t.Fatal("retry probe recorded a terminal extraction failure")
	}
	if h.requests != 0 {
		t.Fatal("retry probe contacted GitHub")
	}

	logbudgettest.Check(t, logbudget.ExtractRetry, logs.Bytes())

	// A started extraction that exited non-zero is probed too, and refused.
	cause, _ = json.Marshal(map[string]any{
		"TaskArn": taskARN, "ClusterArn": probe.ClusterARN, "TaskDefinitionArn": probe.TaskDefinitionARN,
		"CreatedAt": 1789184759913, "StartedAt": 1789184771234, "StoppedAt": 1789184824142, "StopCode": "EssentialContainerExited",
		"StoppedReason": "Essential container in task exited",
		"Containers":    []any{map[string]any{"Name": "host", "Image": probe.Image, "LastStatus": "STOPPED", "ExitCode": 1}},
		"Overrides":     map[string]any{"ContainerOverrides": []any{map[string]any{"Name": "host", "Environment": []any{map[string]any{"Name": "MAR_CLOUD_REQUEST", "Value": string(request)}}}}},
	})
	event = branchEvent("codex", "codexattempt0001", &TaskFailure{Error: "States.TaskFailed", Cause: string(cause)})
	event.Extraction.RetryProbe = probe
	logs.Reset()
	result = invokeBudgetedBranch(t, h, event)
	if result.ExtractionRetry == nil || *result.ExtractionRetry || result.Branch != nil {
		t.Fatalf("started-task retry verdict = %+v", result)
	}
	logbudgettest.Check(t, logbudget.ExtractRetry, logs.Bytes())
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

func TestBranchExtractionReportFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event Event
		setup func(*harness)
	}{
		{"branch outside execution", branchEvent("codex", "otherattempt0001", nil), func(h *harness) { h.provider(0, "success") }},
		{"reviewer mismatch", Event{ExecutionARN: executionARN, Extraction: &ExtractionReport{ReviewerID: "claude", Provider: "codex", ProviderAttemptID: "codexattempt0001"}}, func(h *harness) { h.provider(0, "success") }},
		{"combined with join", Event{ExecutionARN: executionARN, Join: &JoinObservation{Decision: "passed"}, Extraction: &ExtractionReport{ReviewerID: "codex", Provider: "codex", ProviderAttemptID: "codexattempt0001"}}, func(h *harness) { h.provider(0, "success") }},
		{"unverifiable native", branchEvent("codex", "codexattempt0001", nil), func(h *harness) {
			h.provider(0, "success")
			h.objects[manifests.ProviderOutputPath("codex", "codexattempt0001")] = []byte("tampered")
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
			if _, ok := h.store.objects[extractionKey("codex")]; ok {
				t.Fatal("failed report wrote an extraction record")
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
	record := oneRecord(t, logs, "review_extraction_branch")
	if record["level"] != "ERROR" || record["task_failure"] != true || record["failure_recorded"] != false ||
		record["record_failure"] == nil || record["record_failure"] == "" || record["task_arn"] != logbudget.TaskARN ||
		record["workflow_error"] != "States.TaskFailed" || record["derivation_failed"] != nil || strings.Contains(logs.String(), "PRIVATE_CAUSE_DETAIL") {
		t.Fatalf("branch record = %v", record)
	}
}

func TestCheckReportsExtractionSeparatelyFromNativeOutcome(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.provider(0, "success")
	h.extraction(0, nil)
	h.provider(1, "success")
	// The claude extraction task failed to launch; reporting records it.
	if _, err := h.r.ReportResult(context.Background(), branchEvent("claude", "claudeattempt001", &TaskFailure{Error: "ECS.AmazonECSException", Cause: "capacity unavailable"})); err != nil {
		t.Fatal(err)
	}
	h.normalized("invalid_output")
	h.execution.description.Status = types.ExecutionStatusSucceeded
	h.execution.history = []types.HistoryEvent{entered(1, "Finalize"), ended(2, 1, types.HistoryEventTypeTaskSucceeded)}
	c := h.report(t)
	for _, want := range []string{"**codex:** finished successfully", "**codex extraction:** finished successfully", "**claude:** finished successfully", "**claude extraction:** ended without a completion record", "Recorded by the workflow after the extraction task ended"} {
		if !strings.Contains(c.Output.Summary, want) {
			t.Fatalf("missing %q:\n%s", want, c.Output.Summary)
		}
	}
	// The workflow cannot tell a task that never started from one that
	// crashed after starting, so the Check must not claim it could not start.
	if strings.Contains(c.Output.Summary, "could not start") {
		t.Fatalf("orchestration-recorded extraction claimed a launch failure:\n%s", c.Output.Summary)
	}
	if c.Conclusion != "failure" {
		t.Fatalf("extraction failure hidden: %+v", c)
	}
}

func TestRetainedCredentialSourceReportsInvalidExtraction(t *testing.T) {
	for _, tc := range []struct{ name, credential string }{
		{"plain", `"url": "postgres://admin:hunter2@db"`},
		{"escaped", `"url": "postgres:\/\/admin:hunter2@db"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			h.provider(0, "success")
			h.extraction(0, nil)
			h.provider(1, "native_failed")
			// Rebind a previously successful extraction to a retained native
			// source with credential-bearing context. No current model call or
			// CommitExtraction can produce this historical successful record.
			p := h.input.Providers[0]
			body := append(nativeBody(p.Provider), []byte("\n"+tc.credential+"\n")...)
			providerPath := manifests.ProviderAttemptPath(p.Provider, p.ProviderAttemptID)
			provider, err := manifests.DecodeProviderAttempt(h.objects[providerPath])
			if err != nil {
				t.Fatal(err)
			}
			provider.NativeOutput.SizeBytes, provider.NativeOutput.SHA256 = artifacts.HashBytes(body)
			h.objects[manifests.ProviderOutputPath(p.Provider, p.ProviderAttemptID)] = body
			h.put(providerPath, provider)
			id := stage.ExtractionIdentity{RunID: runID, ReviewerID: p.ReviewerID, Provider: p.Provider, ProviderAttemptID: p.ProviderAttemptID, NormalizationAttemptID: normID}
			work, err := stage.PrepareExtraction(context.Background(), h.store, h.input.Bucket, id)
			if err != nil {
				t.Fatal(err)
			}
			m, err := manifests.DecodeExtractionAttempt(h.store.objects[extractionKey(p.Provider)])
			if err != nil {
				t.Fatal(err)
			}
			m.Input = work.Input
			outputKey := "runs/" + runID + "/" + manifests.ExtractionPath(p.Provider, normID, m.ExtractionOutput.Path)
			var doc normalize.FindingDocument
			if err := json.Unmarshal(h.store.objects[outputKey], &doc); err != nil {
				t.Fatal(err)
			}
			doc.SourceSHA256 = provider.NativeOutput.SHA256
			doc.Selections = append(doc.Selections, normalize.FindingSelection{ID: "entry-2", Kind: "context", Start: len(nativeBody(p.Provider)), End: len(body), Reason: "Native conclusion."})
			doc.NextID = 3
			rawDoc, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			h.store.objects[outputKey] = rawDoc
			m.ExtractionOutput.SizeBytes, m.ExtractionOutput.SHA256 = artifacts.HashBytes(rawDoc)
			rawManifest, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := manifests.DecodeExtractionAttempt(rawManifest); err != nil {
				t.Fatal(err)
			}
			h.store.objects[extractionKey(p.Provider)] = rawManifest
			run, err := stage.LoadRunManifest(context.Background(), h.store, h.input.Bucket, runID)
			if err != nil {
				t.Fatal(err)
			}
			providers, err := stage.LoadProviderAttempts(context.Background(), h.store, h.input.Bucket, runID, []stage.ProviderAttemptIdentity{{ReviewerID: p.ReviewerID, Provider: p.Provider, AttemptID: p.ProviderAttemptID}})
			if err != nil {
				t.Fatal(err)
			}
			_, err = stage.LoadExtraction(context.Background(), h.store, h.input.Bucket, run, providers[0], normID)
			var load *stage.ExtractionLoadError
			var rejected *reviewer.Error
			if !errors.As(err, &load) || load.Reason != stage.ExtractionInvalid || load.ReviewerKey != id.ReviewerKey() || load.Classification != reviewer.CredentialDetected || !errors.As(err, &rejected) || rejected.DiscardedSHA256 != provider.NativeOutput.SHA256 || rejected.Phase != "extract" {
				t.Fatalf("retained fixture did not fail through both credential-source contracts: %v", err)
			}
			if strings.Contains(err.Error(), "hunter2") {
				t.Fatal("credential in extraction load error prose")
			}
			logs := captureLogs(t)
			result, err := h.r.ReportResult(context.Background(), branchEvent(p.Provider, p.ProviderAttemptID, nil))
			if err != nil || result.Branch == nil || result.Branch.Extraction != manifests.ExtractionFailed || result.Branch.Reconciliation != ReconciliationRecorded {
				t.Fatalf("invalid source became a reporting error instead of failed extraction: result=%+v err=%v", result, err)
			}
			if !strings.Contains(logs.String(), `"reason":"invalid"`) || !strings.Contains(logs.String(), `"classification":"invalid_manifest"`) || strings.Contains(logs.String(), `"derivation_failed":true`) {
				t.Fatal("branch did not record an invalid extraction")
			}
			if !bytes.Equal(h.store.objects[extractionKey(p.Provider)], rawManifest) {
				t.Fatal("status reporting rewrote the retained extraction")
			}
			h.execution.description.Status = types.ExecutionStatusFailed
			check := h.report(t)
			if check.Conclusion != "failure" || !strings.Contains(check.Output.Summary, "**codex extraction:** invalid completion record") || strings.Contains(check.Output.Summary, "artifact transfer failed") {
				t.Fatalf("invalid source misreported in Check: %+v", check)
			}
			if record := oneRecord(t, logs, "review_evidence_unavailable"); record["level"] != "ERROR" || record["evidence"] != "extraction" ||
				record["classification"] != "invalid_manifest" || record["reviewer_id"] != id.ReviewerKey() {
				t.Fatalf("evidence record = %v", record)
			}
			if strings.Contains(logs.String(), "hunter2") || strings.Contains(check.Output.Summary, "hunter2") {
				t.Fatal("credential in operational status prose")
			}
			for _, raw := range h.store.objects {
				if bytes.Contains(raw, []byte("hunter2")) {
					t.Fatal("credential copied into extraction/status artifacts")
				}
			}
		})
	}
}

func TestCheckExtractionProgressAndInvalidRecords(t *testing.T) {
	iteration := func(id int64, index int32) types.HistoryEvent {
		return types.HistoryEvent{Id: id, Type: types.HistoryEventTypeMapIterationStarted, MapIterationStartedEventDetails: &types.MapIterationEventDetails{Index: index}}
	}
	extract := func(id, previous int64) types.HistoryEvent {
		return types.HistoryEvent{Id: id, PreviousEventId: previous, Type: types.HistoryEventTypeTaskStateEntered, StateEnteredEventDetails: &types.StateEnteredEventDetails{Name: aws.String("ReviewMachineExtract")}}
	}
	t.Run("running while sibling still reviews", func(t *testing.T) {
		h := newHarness(t)
		h.prepared()
		h.provider(0, "success")
		h.execution.history = []types.HistoryEvent{iteration(1, 0), iteration(2, 1), extract(3, 1), entered(4, "ClaudeReview")}
		c := h.report(t)
		if c.Status != "in_progress" || !strings.Contains(c.Output.Summary, "**codex extraction:** running") || !strings.Contains(c.Output.Summary, "**claude:** running") {
			t.Fatalf("progress = %s", c.Output.Summary)
		}
	})
	t.Run("extraction task failed without record", func(t *testing.T) {
		h := newHarness(t)
		h.prepared()
		h.provider(0, "success")
		h.execution.history = []types.HistoryEvent{iteration(1, 0), extract(2, 1), ended(3, 2, types.HistoryEventTypeTaskFailed)}
		c := h.report(t)
		if !strings.Contains(c.Output.Summary, "**codex extraction:** failed") {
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
				h.execution.history = []types.HistoryEvent{iteration(1, 0), extract(2, 1), ended(3, 2, types.HistoryEventTypeTaskFailed), {
					Id: 4, PreviousEventId: 3, Type: typ,
					StateEnteredEventDetails: &types.StateEnteredEventDetails{Name: aws.String("ReviewMachine" + state)},
				}}
				c := h.report(t)
				if c.Status != "in_progress" || !strings.Contains(c.Output.Summary, "**codex extraction:** running") {
					t.Fatalf("recovery progress = %s", c.Output.Summary)
				}
				if typ == types.HistoryEventTypeTaskStateEntered {
					h.execution.history = append(h.execution.history, ended(5, 4, types.HistoryEventTypeTaskFailed))
					if c = h.report(t); !strings.Contains(c.Output.Summary, "**codex extraction:** failed") {
						t.Fatalf("failed retry = %s", c.Output.Summary)
					}
				}
				h.extraction(0, nil)
				if c = h.report(t); !strings.Contains(c.Output.Summary, "**codex extraction:** finished successfully") {
					t.Fatalf("committed recovery = %s", c.Output.Summary)
				}
			})
		}
	})
	t.Run("retry probe alone does not admit recovery", func(t *testing.T) {
		h := newHarness(t)
		h.prepared()
		h.provider(0, "success")
		h.execution.history = []types.HistoryEvent{iteration(1, 0), extract(2, 1), ended(3, 2, types.HistoryEventTypeTaskFailed), {
			Id: 4, PreviousEventId: 3, Type: types.HistoryEventTypeTaskStateEntered,
			StateEnteredEventDetails: &types.StateEnteredEventDetails{Name: aws.String("ReviewMachineExtractRetryProbe1")},
		}, ended(5, 4, types.HistoryEventTypeTaskSucceeded)}
		if c := h.report(t); !strings.Contains(c.Output.Summary, "**codex extraction:** failed") {
			t.Fatalf("probe progress = %s", c.Output.Summary)
		}
	})
	t.Run("corrupt record", func(t *testing.T) {
		h := newHarness(t)
		h.prepared()
		h.provider(0, "success")
		h.extraction(0, nil)
		h.store.objects["runs/"+runID+"/"+manifests.ExtractionPath("codex", normID, manifests.ExtractionCallLogName)] = []byte("[]\n\n")
		h.execution.description.Status = types.ExecutionStatusFailed
		c := h.report(t)
		if c.Conclusion != "failure" || !strings.Contains(c.Output.Summary, "**codex extraction:** invalid completion record") {
			t.Fatalf("summary = %s", c.Output.Summary)
		}
	})
	t.Run("unreadable store is a reporting error", func(t *testing.T) {
		h := newHarness(t)
		h.prepared()
		h.provider(0, "success")
		h.r.Evidence = &unreadableStore{h.store}
		err := h.r.Report(context.Background(), Event{ExecutionARN: executionARN})
		if err == nil || len(h.checks) != 1 || !strings.Contains(h.checks[0].Output.Summary, "**codex extraction:** artifact transfer failed") {
			t.Fatalf("err=%v checks=%+v", err, h.checks)
		}
	})
}

// A storage failure while reading a committed extraction record says nothing
// about the record. The branch report fails as a retryable artifact-transfer
// reporting error (never a failed branch result or invalid_manifest), and the
// Check shows the transfer failure instead of an invalid record.
func TestExtractionStorageFailureIsARetryableReportingError(t *testing.T) {
	setup := func(t *testing.T) *harness {
		h := newHarness(t)
		h.prepared()
		h.provider(0, "success")
		h.extraction(0, nil)
		h.r.Evidence = &throttledStore{evidenceStore: h.store, key: extractionKey("codex")}
		return h
	}
	t.Run("branch", func(t *testing.T) {
		h := setup(t)
		logs := captureLogs(t)
		result, err := h.r.ReportResult(context.Background(), branchEvent("codex", "codexattempt0001", nil))
		var classified *reviewer.Error
		if !errors.As(err, &classified) || classified.Classification != reviewer.ArtifactTransfer || classified.Message != "extraction record could not be read from storage" || result.Branch != nil {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		record := oneRecord(t, logs, "review_extraction_branch")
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
		if !strings.Contains(summary, "**codex extraction:** artifact transfer failed") || strings.Contains(summary, "invalid completion record") {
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

// A native output proven absent is evidence MAR cannot accept, not a
// storage failure: under the status role's prefix-conditioned ListBucket
// grant its read is a 403 that rides along with the proof, and the report
// fails as invalid output naming what is missing instead of asking to inspect
// S3 access and being retried.
func TestProvenMissingNativeOutputIsNotATransferFailure(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.provider(0, "success")
	delete(h.objects, manifests.ProviderOutputPath("codex", "codexattempt0001"))
	h.r.Evidence = &deniedAbsentStore{listedStore{evidenceStore: h.store}}
	captureLogs(t)
	result, err := h.r.ReportResult(context.Background(), branchEvent("codex", "codexattempt0001", nil))
	if result.Branch != nil || !errors.Is(err, stage.ErrMissing) {
		t.Fatalf("result=%+v err=%v", result.Branch, err)
	}
	var classified *reviewer.Error
	if !errors.As(err, &classified) || classified.Classification != reviewer.InvalidOutput || classified.Phase != "evidence" ||
		classified.Message != "provider attempt could not be verified: native source is missing" {
		t.Fatalf("classification = %+v", classified)
	}
}

// deniedAbsentStore answers a verified read of an absent key with the 403
// S3 returns under a prefix-conditioned ListBucket grant.
type deniedAbsentStore struct{ listedStore }

func (s *deniedAbsentStore) GetVerified(ctx context.Context, bucket, key string, dest io.Writer, size int64, sum string) error {
	if _, ok := s.get(key); !ok {
		return artifacts.ServiceFailure(ctx, "S3", "GetObject", key, forbidden{})
	}
	return s.evidenceStore.GetVerified(ctx, bucket, key, dest, size, sum)
}

type forbidden struct{}

func (forbidden) Error() string                 { return "PRIVATE_SDK_TEXT" }
func (forbidden) ErrorCode() string             { return "AccessDenied" }
func (forbidden) ErrorMessage() string          { return "PRIVATE_SDK_TEXT" }
func (forbidden) ErrorFault() smithy.ErrorFault { return smithy.FaultClient }
func (forbidden) HTTPStatusCode() int           { return 403 }

type unreadableStore struct{ *evidenceStore }

func (s *unreadableStore) GetExact(context.Context, string, string, io.Writer, int64) (int64, string, error) {
	return 0, "", errors.New("access denied")
}

func TestFidelityWarningsAreVisibleWithoutFailingOrLeakingReasons(t *testing.T) {
	const reason = "PRIVATE_REASON the comment claims a crash the source only suspects"
	setup := func(t *testing.T) (*harness, []manifests.FidelityWarningRecord) {
		h := newHarness(t)
		h.prepared()
		h.provider(0, "success")
		codex := h.extraction(0, nil)
		h.provider(1, "success")
		claude := h.extraction(1, nil)
		link := func(r stage.ExtractionResult) manifests.LinkedObject {
			return manifests.LinkedObject{Path: r.ManifestPath, SizeBytes: r.ManifestSize, SHA256: r.ManifestSHA256}
		}
		warnings := []manifests.FidelityWarningRecord{
			{FindingID: "codex-entry-1", Provider: "codex", ProviderAttemptID: "codexattempt0001", Extraction: link(codex), GroupRepresentative: "codex-entry-1", Selected: true, Reason: reason},
			{FindingID: "claude-entry-1", Provider: "claude", ProviderAttemptID: "claudeattempt001", Extraction: link(claude), GroupRepresentative: "codex-entry-1", Reason: reason},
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
		for _, want := range []string{"**Fidelity warnings:** 2 advisory", "codex-entry-1 from codex: published comment", "claude-entry-1 from claude: grouped duplicate, not the published comment", "retained privately for run"} {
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
			if damage == "missing" {
				delete(h.objects, manifests.NormalizationWarningsPath(normID))
			} else {
				h.objects[manifests.NormalizationWarningsPath(normID)] = bytes.Replace(h.objects[manifests.NormalizationWarningsPath(normID)], []byte("codex-entry-1"), []byte("codex-entry-9"), 1)
			}
			logs := captureLogs(t)
			// The workflow's own final report, after Finalize succeeded but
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
			// Committed grouping referenced the record, so a missing one is
			// lost evidence like a corrupt one.
			want := map[string]string{"corrupt": "invalid_manifest", "missing": "missing_outcome"}[damage]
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

func TestInProgressExtractionAbsenceLogsNoServiceFailure(t *testing.T) {
	iteration := types.HistoryEvent{Id: 1, Type: types.HistoryEventTypeMapIterationStarted, MapIterationStartedEventDetails: &types.MapIterationEventDetails{Index: 0}}
	setup := func(t *testing.T, deny bool) *harness {
		h := newHarness(t)
		h.prepared()
		h.provider(0, "success")
		// The codex review succeeded and Extract has not written its record.
		h.r.Evidence = &listedStore{evidenceStore: h.store, deny: map[string]bool{extractionKey("codex"): deny}}
		h.execution.history = []types.HistoryEvent{iteration, entered(2, "ClaudeReview")}
		return h
	}
	t.Run("absent record is pending without an error record", func(t *testing.T) {
		h := setup(t, false)
		logs := captureLogs(t)
		c := h.report(t)
		if c.Status != "in_progress" || !strings.Contains(c.Output.Summary, "**codex extraction:**") || strings.Contains(c.Output.Summary, "**codex extraction:** artifact transfer failed") {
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
		if len(h.checks) != 1 || !strings.Contains(h.checks[0].Output.Summary, "**codex extraction:** artifact transfer failed") {
			t.Fatalf("denied listing was reported as absence: %+v", h.checks)
		}
	})
}

func TestFidelityWarningsAbsenceIsProvenByExactListing(t *testing.T) {
	warningsKey := "runs/" + runID + "/" + manifests.NormalizationWarningsPath(normID)
	setup := func(t *testing.T, deny bool) *harness {
		h := newHarness(t)
		h.prepared()
		h.provider(0, "success")
		h.extraction(0, nil)
		h.provider(1, "success")
		h.extraction(1, nil)
		h.normalized("success")
		delete(h.objects, manifests.NormalizationWarningsPath(normID))
		h.r.Evidence = &listedStore{evidenceStore: h.store, deny: map[string]bool{warningsKey: deny}}
		h.execution.description.Status = types.ExecutionStatusSucceeded
		h.execution.history = []types.HistoryEvent{entered(1, "Finalize"), ended(2, 1, types.HistoryEventTypeTaskSucceeded)}
		return h
	}
	t.Run("absent", func(t *testing.T) {
		c := setup(t, false).report(t)
		if c.Conclusion != "failure" || !strings.Contains(c.Output.Summary, "**Fidelity warnings record:** failed to record a completion outcome") {
			t.Fatalf("absent record was not reported missing: %+v", c)
		}
	})
	t.Run("denied listing is a failure, not absence", func(t *testing.T) {
		h := setup(t, true)
		err := h.r.Report(context.Background(), Event{ExecutionARN: executionARN})
		if d, ok := artifacts.ServiceDetails(err); !ok || d.Operation != "ListObjectsV2" || d.Code != "AccessDenied" {
			t.Fatalf("denied listing was hidden: %v", err)
		}
		if len(h.checks) != 1 || !strings.Contains(h.checks[0].Output.Summary, "**Fidelity warnings record:** artifact transfer failed") {
			t.Fatalf("denied listing was reported as absence: %+v", h.checks)
		}
	})
}

// The Check update that follows one branch's native review also returns that
// branch's verified native outcome. Only a committed failure lets the workflow
// skip extraction; unverifiable evidence returns no outcome and never fails
// the Check update, so the extraction task's own guard decides.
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
				h.objects[manifests.ProviderAttemptPath("codex", "codexattempt0001")] = []byte(`{"outcome":"failed"}`)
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
			// decides whether extraction is skipped.
			verified := strings.Count(logs.String(), `"msg":"native_outcome_verified"`)
			if strings.Contains(logs.String(), `"msg":"work_skipped"`) || verified != 0 {
				t.Fatalf("native outcome logs: %s", logs)
			}
		})
	}
	h := newHarness(t)
	h.prepared()
	for name, event := range map[string]Event{
		"unknown branch":  {ExecutionARN: executionARN, ProviderBranch: &BranchIdentity{ReviewerID: "codex", Provider: "codex", ProviderAttemptID: "otherattempt0001"}},
		"with extraction": {ExecutionARN: executionARN, ProviderBranch: &codex, Extraction: &ExtractionReport{ReviewerID: "codex", Provider: "codex", ProviderAttemptID: "codexattempt0001"}},
	} {
		if _, err := h.r.ReportResult(context.Background(), event); reviewer.Classify(err) != reviewer.InvalidRequest {
			t.Errorf("%s: err=%v", name, err)
		}
	}
}
