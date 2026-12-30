package reviewstatus

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifactstest"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// oneRecord decodes the production handler's JSON log lines and returns the
// single record with msg.
func oneRecord(t *testing.T, logs *bytes.Buffer, msg string) map[string]any {
	t.Helper()
	var found []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("log line is not JSON: %s", line)
		}
		if record["msg"] == msg {
			found = append(found, record)
		}
	}
	if len(found) != 1 {
		t.Fatalf("want one %s record, got %d: %s", msg, len(found), logs)
	}
	return found[0]
}

func TestJoinDiagnosticsThroughReporter(t *testing.T) {
	branch := func(i int, reconciliation, normalization string) string {
		ids := [][2]string{{"codex", "codexattempt0001"}, {"claude", "claudeattempt001"}}
		return `{"reviewer_id":"` + ids[i][0] + `","provider":"` + ids[i][0] + `","provider_attempt_id":"` + ids[i][1] + `","reconciliation":"` + reconciliation + `","extraction":"` + normalization + `"}`
	}
	with := func(result, field, value string) string {
		return strings.Replace(result, `"}`, `","`+field+`":"`+value+`"}`, 1)
	}
	reportFailed := with(branch(1, "recorded", "failed"), "extraction_report_error", "Lambda.ServiceException")
	unreconciledTimeout := with(branch(1, "unreconciled", "skipped_native_failure"), "unreconciled_error", "States.Timeout")
	// want holds reconciliation, normalization, invalid_reason, report error and
	// unreconciled error per instance.
	for _, tc := range []struct {
		name, decision, results string
		want                    [][5]string
		errorLevel              bool
	}{
		{"complete", "passed", `[` + branch(0, "recorded", "recorded") + `,` + branch(1, "recorded", "skipped_native_failure") + `]`, [][5]string{{"recorded", "recorded"}, {"recorded", "skipped_native_failure"}}, false},
		// A failed normalization stays a normalization outcome; the native branch was still reconciled.
		{"Normalize failed", "passed", `[` + branch(0, "recorded", "failed") + `,` + branch(1, "recorded", "recorded") + `]`, [][5]string{{"recorded", "failed"}, {"recorded", "recorded"}}, false},
		{"blocked", "blocked", `[` + branch(0, "recorded", "recorded") + `,` + branch(1, "unreconciled", "skipped_native_failure") + `]`, [][5]string{{"recorded", "recorded"}, {"unreconciled", "skipped_native_failure"}}, true},
		// The workflow names why the branch is unreconciled; only the error name survives.
		{"unreconciled cause", "blocked", `[` + branch(0, "recorded", "recorded") + `,` + unreconciledTimeout + `]`, [][5]string{{"recorded", "recorded"}, {"unreconciled", "skipped_native_failure", "", "", "States.Timeout"}}, true},
		{"unreconciled cause needs unreconciled", "blocked", `[` + with(branch(0, "recorded", "recorded"), "unreconciled_error", "States.Timeout") + `,` + with(branch(1, "unreconciled", "skipped_native_failure"), "unreconciled_error", "not a name") + `]`, [][5]string{{"invalid", "invalid", "invalid_unreconciled_error"}, {"invalid", "invalid", "invalid_unreconciled_error"}}, true},
		{"missing", "blocked", `[` + branch(0, "recorded", "recorded") + `]`, [][5]string{{"recorded", "recorded"}, {"missing", "missing"}}, true},
		{"bare booleans", "blocked", `[true,false]`, [][5]string{{"invalid", "invalid", "undecodable"}, {"invalid", "invalid", "undecodable"}}, true},
		{"swapped identity", "blocked", `[` + branch(1, "recorded", "recorded") + `,` + branch(0, "recorded", "recorded") + `]`, [][5]string{{"invalid", "invalid", "identity_mismatch"}, {"invalid", "invalid", "identity_mismatch"}}, true},
		// The gate checks only type, count and reconciliation; a passed decision
		// with an instance the reporter rejects is still a contract failure.
		{"passed with foreign attempt", "passed", `[` + branch(0, "recorded", "recorded") + `,` + strings.Replace(branch(1, "recorded", "recorded"), "claudeattempt001", "claudeattempt009", 1) + `]`, [][5]string{{"recorded", "recorded"}, {"invalid", "invalid", "identity_mismatch"}}, true},
		{"passed with missing instance", "passed", `[` + branch(0, "recorded", "recorded") + `]`, [][5]string{{"recorded", "recorded"}, {"missing", "missing"}}, true},
		{"unreconciled cannot extract", "blocked", `[` + branch(0, "unreconciled", "recorded") + `,` + branch(1, "recorded", "bogus") + `]`, [][5]string{{"invalid", "invalid", "invalid_status_combination"}, {"invalid", "invalid", "invalid_status_combination"}}, true},
		// A branch whose status report failed stays failed and names the error.
		{"report error", "passed", `[` + branch(0, "recorded", "recorded") + `,` + reportFailed + `]`, [][5]string{{"recorded", "recorded"}, {"recorded", "failed", "", "Lambda.ServiceException"}}, false},
		{"report error cannot claim success", "blocked", `[` + with(branch(0, "recorded", "recorded"), "extraction_report_error", "Lambda.ServiceException") + `,` + reportFailed + `]`, [][5]string{{"invalid", "invalid", "invalid_report_error"}, {"recorded", "failed", "", "Lambda.ServiceException"}}, true},
		{"malformed", "blocked", `[null,{"secret":"PRIVATE_PAYLOAD"}]`, [][5]string{{"invalid", "invalid", "identity_mismatch"}, {"invalid", "invalid", "undecodable"}}, true},
		{"extra", "blocked", `[` + branch(0, "recorded", "recorded") + `,` + branch(1, "recorded", "recorded") + `,false]`, [][5]string{{"recorded", "recorded"}, {"recorded", "recorded"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			store := &evidenceStore{Store: artifactstest.Store{Objects: map[string][]byte{}}}
			h.r.Evidence = store
			var committedNormalizeKey string
			if tc.name == "Normalize failed" {
				work := h.input.Providers[0]
				commit := manifests.NormalizeResult{
					Manifest: manifests.NormalizationAttempt{
						SchemaVersion: manifests.NormalizationAttemptSchema, RunID: runID,
						Provider: work.Provider, ProviderAttemptID: work.ProviderAttemptID, ConsolidationAttemptID: normID,
						Outcome: "failed", Classification: "native_failed",
						StartedAt: "2026-11-20T00:00:00Z", CompletedAt: "2026-11-20T00:00:00Z",
					},
					Measurements: telemetry.UnstartedMeasurements(),
				}
				body, err := manifests.EncodeNormalizeResult(commit)
				if err != nil {
					t.Fatal(err)
				}
				committedNormalizeKey = artifacts.RunPrefix(runID) + "/" + manifests.NormalizeResultPath(work.ReviewerKey(), normID)
				store.Objects[committedNormalizeKey] = body
			}
			storedObjects := len(store.Objects)
			logs := captureDebugLogs(t)
			var event Event
			if err := json.Unmarshal([]byte(`{"execution_arn":"`+executionARN+`","join":{"decision":"`+tc.decision+`","results":`+tc.results+`}}`), &event); err != nil {
				t.Fatal(err)
			}
			ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "join-request"})
			if _, err := logctxtest.Invoke(t, ctx, logctx.Lambda(h.r.Report), event); err != nil {
				t.Fatal(err)
			}
			if len(store.Objects) != storedObjects || strings.Contains(logs.String(), "PRIVATE_PAYLOAD") {
				t.Fatalf("status writes=%v or unsafe logs", store.Objects)
			}
			record := oneRecord(t, logs, "review_join")
			raw, err := json.Marshal(oneRecord(t, logs, "review_join_instances")["instances"])
			if err != nil {
				t.Fatal(err)
			}
			var instances []joinInstanceDiagnostic
			if err := json.Unmarshal(raw, &instances); err != nil || len(instances) != len(tc.want) {
				t.Fatalf("instances=%s err=%v", raw, err)
			}
			for i, want := range tc.want {
				got := instances[i]
				work := h.input.Providers[i]
				normalizeKey := artifacts.RunPrefix(runID) + "/" + manifests.NormalizeResultPath(work.ReviewerKey(), normID)
				if i == 0 && committedNormalizeKey != "" {
					normalizeKey = committedNormalizeKey
				}
				if got.Reconciliation != want[0] || got.Normalization != want[1] || got.InvalidReason != want[2] ||
					got.ReportError != want[3] || got.UnreconciledError != want[4] || got.ReviewerID != work.ReviewerKey() ||
					got.Provider != work.Provider || got.AttemptID != work.ProviderAttemptID ||
					got.Manifest != artifacts.RunPrefix(runID)+"/"+manifests.ReviewResultPath(work.Provider, work.ReviewerKey(), work.ProviderAttemptID) ||
					got.NormalizationManifest != normalizeKey {
					t.Fatalf("instance %d=%+v", i, got)
				}
			}
			wantLevel := "INFO"
			if tc.errorLevel {
				wantLevel = "ERROR"
				if tc.decision == "passed" {
					wantLevel = "WARN"
				}
			}
			for field, want := range map[string]any{"level": wantLevel, "run_id": runID, "execution_arn": executionARN,
				"lambda_request_id": "join-request", "decision": tc.decision, "expected_count": float64(2),
				"received_count": float64(len(event.Join.Results))} {
				if record[field] != want {
					t.Fatalf("%s=%v want %v: %v", field, record[field], want, record)
				}
			}

		})
	}
}

func TestFixtureJoinReportsVerdictWithoutGitHubReporting(t *testing.T) {
	h := newHarness(t)
	for i := range h.input.Providers {
		h.input.Providers[i].ProductOutcome = "success"
	}
	raw, _ := json.Marshal(h.input)
	h.execution.description.Input = aws.String(string(raw))
	logs := captureLogs(t)
	event := Event{ExecutionARN: executionARN, FixtureJoin: true, Join: &JoinObservation{Decision: "blocked", Results: []json.RawMessage{
		json.RawMessage(`{"reviewer_id":"codex","provider":"codex","provider_attempt_id":"codexattempt0001","reconciliation":"recorded","extraction":"recorded"}`),
		json.RawMessage(`{"reviewer_id":"claude","provider":"claude","provider_attempt_id":"claudeattempt001","reconciliation":"unreconciled","extraction":"skipped_native_failure","unreconciled_error":"ReconciliationFailed.invalid_request"}`),
	}}}
	result, err := h.r.ReportResult(context.Background(), event)
	if err != nil || result.Status != "recorded" || h.requests != 0 || len(h.checks) != 0 {
		t.Fatalf("fixture join result=%+v err=%v GitHub requests=%d", result, err, h.requests)
	}
	if record := oneRecord(t, logs, "review_join"); record["level"] != "ERROR" {
		t.Fatalf("fixture join record=%v", record)
	}
	if len(h.store.Objects) != 0 {
		t.Fatalf("fixture join wrote objects: %v", h.store.Objects)
	}
	h = newHarness(t)
	if _, err := h.r.ReportResult(context.Background(), event); reviewer.Classify(err) != reviewer.InvalidRequest {
		t.Fatalf("live execution accepted as fixture: %v", err)
	}
}

// A join whose reporting stops before retention must still leave its gate
// decision in the logs.
func TestJoinDecisionLoggedWhenReportingStopsBeforeRetention(t *testing.T) {
	for _, tc := range []struct {
		reason string
		mutate func(*harness, *Event)
	}{
		{"outside_workflow", func(_ *harness, e *Event) {
			e.ExecutionARN = "arn:aws:states:us-east-1:999999999999:execution:other:test"
		}},
		{"describe_failed", func(h *harness, _ *Event) {
			h.r.SFN = failingDescribe{h.execution}
		}},
		{"invalid_input", func(h *harness, _ *Event) { h.r.Bucket = "another-bucket" }},
		{"combined_with_extraction", func(_ *harness, e *Event) {
			e.Normalization = &NormalizationReport{ReviewerID: "codex", Provider: "codex", ProviderAttemptID: "codexattempt0001"}
		}},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			store := &evidenceStore{Store: artifactstest.Store{Objects: map[string][]byte{}}}
			h.r.Evidence = store
			event := Event{ExecutionARN: executionARN, Join: &JoinObservation{Decision: "passed", Results: []json.RawMessage{json.RawMessage(`true`), json.RawMessage(`true`)}}}
			tc.mutate(h, &event)
			logs := captureLogs(t)
			ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "join-request"})
			if _, err := logctxtest.Invoke(t, ctx, logctx.Lambda(h.r.Report), event); err == nil {
				t.Fatal("reporting unexpectedly succeeded")
			}
			record := oneRecord(t, logs, "review_join_unretained")
			if record["level"] != map[bool]string{true: "INFO", false: "ERROR"}[tc.reason == "outside_workflow"] || record["reason"] != tc.reason || record["decision"] != "passed" || record["received_count"] != float64(2) ||
				record["execution_arn"] != event.ExecutionARN || record["lambda_request_id"] != "join-request" {
				t.Fatalf("unretained join record is incomplete: %v", record)
			}
			for key := range store.Objects {
				if strings.Contains(key, "/status/join/") {
					t.Fatalf("join was retained after %s", tc.reason)
				}
			}
		})
	}
}

type failingDescribe struct{ *executionStub }

func (failingDescribe) DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	return nil, &smithy.GenericAPIError{Code: "ThrottlingException", Message: "PRIVATE_RESPONSE"}
}

func TestFourReviewerJoinLogBudget(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		t.Run(map[bool]string{false: "passed", true: "blocked"}[blocked], func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			h.input.Providers = nil
			var results []BranchResult
			for _, instance := range reviewsettings.Defaults().ReviewerInstances() {
				if !instance.Reviewer.Enabled {
					continue
				}
				// A 16-character attempt ID for any provider name length.
				attempt := (instance.Provider + strings.Repeat("0", 16))[:16]
				h.input.Providers = append(h.input.Providers, cloudstage.ProviderWork{
					Provider: instance.Provider, ReviewerID: instance.ID, ProviderAttemptID: attempt,
				})
				results = append(results, BranchResult{
					Provider: instance.Provider, ReviewerID: instance.ID, ProviderAttemptID: attempt,
					Reconciliation: ReconciliationRecorded, Normalization: manifests.NormalizationRecorded,
				})
			}
			decision := "passed"
			if blocked {
				decision = "blocked"
				results[0].Reconciliation = "unreconciled"
				results[0].Normalization = manifests.NormalizationSkippedNativeFailure
			}
			input, err := json.Marshal(h.input)
			if err != nil {
				t.Fatal(err)
			}
			h.execution.description.Input = aws.String(string(input))
			branches, err := json.Marshal(results)
			if err != nil {
				t.Fatal(err)
			}
			var event Event
			if err := json.Unmarshal([]byte(`{"execution_arn":"`+executionARN+`","join":{"decision":"`+decision+`","results":`+string(branches)+`}}`), &event); err != nil {
				t.Fatal(err)
			}
			logs := captureLogs(t)
			ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: logbudget.RequestID})
			if _, err := logctxtest.Invoke(t, ctx, logctx.Lambda(h.r.Report), event); err != nil {
				t.Fatal(err)
			}
			rec := oneRecord(t, logs, "review_join")
			if rec["decision"] != decision || rec["expected_count"] != float64(len(results)) || len(h.checks) != 1 {
				t.Fatalf("join did not retain its decision or update a Check: %v", rec)
			}
			logbudgettest.Check(t, logbudget.Join, logs.Bytes())
		})
	}
}

func TestJoinRetainsInvalidReviewAndValidSibling(t *testing.T) {
	h := newHarness(t)
	first, second := h.input.Providers[0], h.input.Providers[1]
	path := manifests.ReviewResultPath(first.Provider, first.ReviewerKey(), first.ProviderAttemptID)
	h.objects[path] = []byte("invalid gzip")
	h.provider(1, "success")
	observation := JoinObservation{Decision: "passed", Results: []json.RawMessage{
		json.RawMessage(`{"reviewer_id":"codex","provider":"codex","provider_attempt_id":"codexattempt0001","reconciliation":"recorded","extraction":"recorded"}`),
		json.RawMessage(`{"reviewer_id":"claude","provider":"claude","provider_attempt_id":"claudeattempt001","reconciliation":"recorded","extraction":"recorded"}`),
	}}
	logs := captureDebugLogs(t)
	if err := h.r.logJoin(t.Context(), executionARN, h.input, observation); err != nil {
		t.Fatal(err)
	}
	if record := oneRecord(t, logs, "review_join"); record["decision"] != "passed" || record["level"] != "WARN" {
		t.Fatalf("decision changed: %v", record)
	}
	raw, err := json.Marshal(oneRecord(t, logs, "review_join_instances")["instances"])
	if err != nil {
		t.Fatal(err)
	}
	var instances []joinInstanceDiagnostic
	if err := json.Unmarshal(raw, &instances); err != nil || len(instances) != 2 {
		t.Fatalf("instances=%s err=%v", raw, err)
	}
	if instances[0].Reconciliation != "invalid" || instances[0].InvalidReason != "invalid_review_result" ||
		instances[0].Manifest != "runs/"+runID+"/"+path || instances[1].Reconciliation != "recorded" ||
		instances[1].Manifest != "runs/"+runID+"/"+manifests.ReviewResultPath(second.Provider, second.ReviewerKey(), second.ProviderAttemptID) {
		t.Fatalf("join outcomes changed: %s", raw)
	}
}

func TestJoinEvidenceFailureRemainsVisible(t *testing.T) {
	for _, decision := range []string{"passed", "blocked"} {
		t.Run(decision, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			cause := artifacts.ServiceFailure(t.Context(), "S3", "GetObject", "join-key", &smithy.GenericAPIError{Code: "SlowDown", Message: "backend secret payload"})
			h.r.ReadProviderManifest = func(context.Context, string, stage.ProviderAttemptIdentity) (stage.LoadedProviderAttempt, error) {
				return stage.LoadedProviderAttempt{}, cause
			}
			h.r.Evidence = nil
			logs := captureDebugLogs(t)
			observation := &JoinObservation{Decision: decision, Results: []json.RawMessage{
				json.RawMessage(`{"reviewer_id":"codex","provider":"codex","provider_attempt_id":"codexattempt0001","reconciliation":"recorded","extraction":"recorded"}`),
				json.RawMessage(`{"reviewer_id":"claude","provider":"claude","provider_attempt_id":"claudeattempt001","reconciliation":"recorded","extraction":"recorded"}`),
			}}
			_, err := logctxtest.Invoke(t, t.Context(), logctx.Lambda(h.r.Report), Event{ExecutionARN: executionARN, Join: observation})
			if reviewer.Classify(err) != reviewer.ArtifactTransfer || !errors.Is(err, cause) || strings.Contains(logs.String(), "backend secret payload") {
				t.Fatalf("missing or unsafe read failure: %v %s", err, logs.String())
			}
			record := oneRecord(t, logs, "review_join")
			failed := oneRecord(t, logs, "review_join_unretained")
			instances := oneRecord(t, logs, "review_join_instances")["instances"].([]any)
			wantLevel := map[string]string{"passed": "INFO", "blocked": "ERROR"}[decision]
			if record["level"] != wantLevel || record["decision"] != decision || failed["reason"] != "review_result_unverified" ||
				len(instances) != 2 || strings.Index(logs.String(), `"msg":"review_join"`) > strings.Index(logs.String(), `"msg":"review_join_unretained"`) {
				t.Fatalf("join diagnostics missing or out of order: %s", logs.String())
			}
		})
	}
}

func TestStatusRequiresManifestReader(t *testing.T) {
	config := Reporter{Read: func(context.Context, string) ([]byte, error) {
		t.Fatal("status tried the whole-object fallback")
		return nil, nil
	}}
	if _, err := NewReporter(config); err == nil || !strings.Contains(err.Error(), "provider manifest reader is not configured") {
		t.Fatalf("missing manifest reader construction error=%v", err)
	}
	// A literal Reporter must still fail before accessing any dependency.
	if _, err := config.ReportResult(t.Context(), Event{}); err == nil || !strings.Contains(err.Error(), "provider manifest reader is not configured") {
		t.Fatalf("missing manifest reader invocation error=%v", err)
	}
}

func TestJoinReportsInvalidNormalizeManifestWithoutRetry(t *testing.T) {
	h := newHarness(t)
	first := h.input.Providers[0]
	h.provider(0, "success")
	h.provider(1, "success")
	h.objects[manifests.NormalizeResultPath(first.ReviewerKey(), h.input.ConsolidationAttemptID)] = []byte("invalid gzip")
	observation := JoinObservation{Decision: "passed", Results: []json.RawMessage{
		json.RawMessage(`{"reviewer_id":"codex","provider":"codex","provider_attempt_id":"codexattempt0001","reconciliation":"recorded","extraction":"recorded"}`),
		json.RawMessage(`{"reviewer_id":"claude","provider":"claude","provider_attempt_id":"claudeattempt001","reconciliation":"recorded","extraction":"recorded"}`),
	}}
	logs := captureDebugLogs(t)
	if err := h.r.logJoin(t.Context(), executionARN, h.input, observation); err != nil {
		t.Fatalf("invalid stored prefix forced a retry: %v", err)
	}
	instances := oneRecord(t, logs, "review_join_instances")["instances"].([]any)
	bad, good := instances[0].(map[string]any), instances[1].(map[string]any)
	if bad["invalid_reason"] != "invalid_normalize_result" || bad["extraction"] != "invalid" || good["extraction"] != "recorded" {
		t.Fatalf("unexpected join instances: %+v", instances)
	}
}
