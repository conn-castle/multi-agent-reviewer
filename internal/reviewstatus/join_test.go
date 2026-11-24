package reviewstatus

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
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
		{"legacy boolean", "blocked", `[true,false]`, [][5]string{{"invalid", "invalid", "undecodable"}, {"invalid", "invalid", "undecodable"}}, true},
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
			store := &evidenceStore{objects: map[string][]byte{}}
			h.r.Evidence = store
			logs := captureLogs(t)
			var event Event
			if err := json.Unmarshal([]byte(`{"execution_arn":"`+executionARN+`","join":{"decision":"`+tc.decision+`","results":`+tc.results+`}}`), &event); err != nil {
				t.Fatal(err)
			}
			ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "join-request"})
			if _, err := logctxtest.Invoke(t, ctx, logctx.Lambda(h.r.Report), event); err != nil {
				t.Fatal(err)
			}
			type joinRecord struct {
				Version   string `json:"version"`
				Decision  string `json:"decision"`
				Execution string `json:"execution_arn"`
				RunID     string `json:"run_id"`
				RequestID string `json:"lambda_request_id"`
				Bucket    string `json:"bucket"`
				Expected  int    `json:"expected_count"`
				Received  int    `json:"received_count"`
				Instances []struct {
					Reconciliation        string `json:"reconciliation"`
					ReportError           string `json:"extraction_report_error"`
					UnreconciledError     string `json:"unreconciled_error"`
					InvalidReason         string `json:"invalid_reason"`
					Normalization         string `json:"extraction"`
					Manifest              string `json:"manifest"`
					NormalizationManifest string `json:"extraction_manifest"`
					Attempt               string `json:"attempt_id"`
					Reviewer              string `json:"reviewer_id"`
				} `json:"instances"`
			}
			check := func(got joinRecord, raw []byte) {
				t.Helper()
				if got.Version != "review-join.v2" || got.Decision != tc.decision || got.Execution != executionARN || got.RunID != runID || got.RequestID != "join-request" || got.Bucket != h.input.Bucket || got.Expected != 2 || got.Received != len(event.Join.Results) || len(got.Instances) != 2 {
					t.Fatalf("wrong evidence: %s", raw)
				}
				for i, want := range tc.want {
					in := got.Instances[i]
					if in.Reconciliation != want[0] || in.Normalization != want[1] || in.InvalidReason != want[2] || in.ReportError != want[3] || in.UnreconciledError != want[4] || !strings.Contains(in.Manifest, in.Attempt+"/manifest.json") ||
						in.NormalizationManifest != "runs/"+runID+"/extraction/"+in.Reviewer+"/"+normID+"/manifest.json" {
						t.Fatalf("wrong instance %d evidence: %s", i, raw)
					}
				}
				if strings.Contains(string(raw), "PRIVATE_PAYLOAD") {
					t.Fatal("raw result leaked")
				}
			}
			found := 0
			var storedKey string
			for key, raw := range store.objects {
				if !strings.Contains(key, "/status/join/") {
					continue
				}
				found++
				storedKey = key
				var got joinRecord
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatal(err)
				}
				check(got, raw)
			}
			if found != 1 || strings.Contains(logs.String(), "PRIVATE_PAYLOAD") {
				t.Fatal("missing or unsafe join evidence")
			}
			record := oneRecord(t, logs, "review_join")
			wantLevel := "INFO"
			if tc.errorLevel {
				wantLevel = "ERROR"
				if tc.decision == "passed" {
					wantLevel = "WARN"
				}
			}
			for field, want := range map[string]any{"level": wantLevel, "run_id": runID, "execution_arn": executionARN,
				"lambda_request_id": "join-request", "decision": tc.decision, "expected_count": float64(2),
				"received_count": float64(len(event.Join.Results)), "key": storedKey} {
				if record[field] != want {
					t.Fatalf("%s=%v want %v: %v", field, record[field], want, record)
				}
			}
			if _, present := record["event"]; present {
				t.Fatalf("retained join repeated its full document: %v", record)
			}
		})
	}
}

func TestFixtureJoinRetainsVerdictWithoutGitHubReporting(t *testing.T) {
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
	found := false
	for key := range h.store.objects {
		found = found || strings.Contains(key, "/status/join/")
	}
	if !found {
		t.Fatal("fixture join was not retained")
	}
	h = newHarness(t)
	if _, err := h.r.ReportResult(context.Background(), event); reviewer.Classify(err) != reviewer.InvalidRequest {
		t.Fatalf("live execution accepted as fixture: %v", err)
	}
}

func TestJoinEvidenceFailureRemainsVisible(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.r.Evidence = &evidenceStore{objects: map[string][]byte{}, failWith: artifacts.ServiceFailure(context.Background(), "S3", "PutObject", "join-key", &smithy.GenericAPIError{Code: "SlowDown", Message: "backend secret payload"})}
	logs := captureLogs(t)
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "join-request"})
	_, err := logctxtest.Invoke(t, ctx, logctx.Lambda(h.r.Report), Event{ExecutionARN: executionARN, Join: &JoinObservation{Decision: "blocked", Results: []json.RawMessage{json.RawMessage(`{"reviewer_id":"codex","provider":"codex","provider_attempt_id":"codexattempt0001","reconciliation":"unreconciled","extraction":"skipped_native_failure"}`)}}})
	var classified *reviewer.Error
	if !errors.As(err, &classified) || classified.Cause == nil || classified.Classification != reviewer.ArtifactTransfer {
		t.Fatalf("lost transfer cause: %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "join evidence could not be retained") || strings.Contains(logs.String(), "backend secret payload") {
		t.Fatalf("missing or unsafe retention failure: %v %s", err, logs.String())
	}
	// One join line, written before the upload; the failure's own line names
	// the same key and carries the document that was not stored.
	slim := oneRecord(t, logs, "review_join")
	record := oneRecord(t, logs, "review_join_storage_failed")
	if slim["event"] != nil {
		t.Fatalf("decision line repeats the document: %v", slim)
	}
	assertJoinDocument(t, record, "ERROR", "join-request")
	if slim["level"] != "ERROR" || slim["decision"] != "blocked" || slim["key"] != record["key"] || slim["lambda_request_id"] != "join-request" {
		t.Fatalf("decision line before the failed upload: %v", slim)
	}
	if record["level"] != "ERROR" || record["run_id"] != runID || record["execution_arn"] != executionARN || record["lambda_request_id"] != "join-request" ||
		!strings.HasPrefix(record["key"].(string), "runs/"+runID+"/status/join/") || record["error_code"] != "SlowDown" || record["aws_operation"] != "PutObject" {
		t.Fatalf("storage failure record is incomplete: %v", record)
	}
}

// A join that passed keeps its Info line when its upload fails; the unstored
// document is on the storage failure's Error line.
func TestPassedJoinEvidenceFailureKeepsItsLevels(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.r.Evidence = &evidenceStore{objects: map[string][]byte{}, failWith: artifacts.ServiceFailure(context.Background(), "S3", "PutObject", "join-key", &smithy.GenericAPIError{Code: "SlowDown", Message: "backend secret payload"})}
	logs := captureLogs(t)
	results := []json.RawMessage{
		json.RawMessage(`{"reviewer_id":"codex","provider":"codex","provider_attempt_id":"codexattempt0001","reconciliation":"recorded","extraction":"recorded"}`),
		json.RawMessage(`{"reviewer_id":"claude","provider":"claude","provider_attempt_id":"claudeattempt001","reconciliation":"recorded","extraction":"recorded"}`),
	}
	if _, err := logctxtest.Invoke(t, context.Background(), logctx.Lambda(h.r.Report), Event{ExecutionARN: executionARN, Join: &JoinObservation{Decision: "passed", Results: results}}); reviewer.Classify(err) != reviewer.ArtifactTransfer {
		t.Fatalf("lost transfer failure: %v", err)
	}
	slim := oneRecord(t, logs, "review_join")
	record := oneRecord(t, logs, "review_join_storage_failed")
	if slim["level"] != "INFO" || slim["decision"] != "passed" || slim["event"] != nil || slim["key"] == nil || slim["key"] != record["key"] {
		t.Fatalf("passed join line: %v", slim)
	}
	event, _ := record["event"].(map[string]any)
	instances, _ := event["instances"].([]any)
	if record["level"] != "ERROR" || event["decision"] != "passed" || event["received_count"] != float64(2) || len(instances) != 2 {
		t.Fatalf("storage failure lost the passed join's document: %v", record)
	}
	for i, want := range [][2]string{{"codex", "codexattempt0001"}, {"claude", "claudeattempt001"}} {
		got, _ := instances[i].(map[string]any)
		if got["reviewer_id"] != want[0] || got["attempt_id"] != want[1] || got["reconciliation"] != "recorded" || got["extraction"] != "recorded" {
			t.Fatalf("storage failure lost branch %d of the document: %v", i, got)
		}
	}
}

func TestJoinKeepsFullLogWithoutEvidenceStore(t *testing.T) {
	h := newHarness(t)
	h.r.Evidence = nil
	logs := captureLogs(t)
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "join-request"})
	if _, err := logctxtest.Invoke(t, ctx, logctx.Lambda(h.r.Report), Event{ExecutionARN: executionARN, Join: &JoinObservation{
		Decision: "blocked", Results: []json.RawMessage{json.RawMessage(`{"reviewer_id":"codex","provider":"codex","provider_attempt_id":"codexattempt0001","reconciliation":"unreconciled","extraction":"skipped_native_failure"}`)},
	}}); err != nil {
		t.Fatal(err)
	}
	assertFullJoinFallback(t, oneRecord(t, logs, "review_join"), "ERROR", "join-request")
	if strings.Contains(logs.String(), "review_join_storage_failed") {
		t.Fatalf("unexpected storage failure: %s", logs)
	}
}

// uploadObserver records the log written before the join document upload
// starts, which is all a reporter ended during the upload leaves.
type uploadObserver struct {
	*evidenceStore
	logs   *bytes.Buffer
	before string
}

func (s *uploadObserver) PutImmutable(ctx context.Context, bucket, key string, r io.Reader, size int64, sum, contentType string) error {
	if strings.Contains(key, "/status/join/") {
		s.before = s.logs.String()
	}
	return s.evidenceStore.PutImmutable(ctx, bucket, key, r, size, sum, contentType)
}

func TestJoinDecisionLoggedBeforeUpload(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	logs := captureLogs(t)
	store := &uploadObserver{evidenceStore: &evidenceStore{objects: map[string][]byte{}}, logs: logs}
	h.r.Evidence = store
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "join-request"})
	if _, err := logctxtest.Invoke(t, ctx, logctx.Lambda(h.r.Report), Event{ExecutionARN: executionARN, Join: &JoinObservation{
		Decision: "blocked", Results: []json.RawMessage{json.RawMessage(`{"reviewer_id":"codex","provider":"codex","provider_attempt_id":"codexattempt0001","reconciliation":"unreconciled","extraction":"skipped_native_failure"}`)},
	}}); err != nil {
		t.Fatal(err)
	}
	if store.before == "" {
		t.Fatal("join document was not uploaded")
	}
	var stored string
	for key := range store.objects {
		if strings.Contains(key, "/status/join/") {
			stored = key
		}
	}
	before := bytes.NewBufferString(store.before)
	record := oneRecord(t, before, "review_join")
	for field, want := range map[string]any{"level": "ERROR", "run_id": runID, "execution_arn": executionARN, "lambda_request_id": "join-request",
		"decision": "blocked", "expected_count": float64(2), "received_count": float64(1), "key": stored} {
		if record[field] != want {
			t.Fatalf("%s=%v want %v: %v", field, record[field], want, record)
		}
	}
	// A confirmed write adds no second join line.
	if slim := oneRecord(t, logs, "review_join"); slim["event"] != nil {
		t.Fatalf("stored join repeated its full document: %v", slim)
	}
}

// assertFullJoinFallback checks a review_join that carries the document
// because nothing was uploaded.
func assertFullJoinFallback(t *testing.T, record map[string]any, level, requestID string) {
	t.Helper()
	if record["key"] != nil {
		t.Fatalf("join without an upload names a key: %v", record)
	}
	assertJoinDocument(t, record, level, requestID)
}

// assertJoinDocument checks the full join document in a line's event field.
func assertJoinDocument(t *testing.T, record map[string]any, level, requestID string) {
	t.Helper()
	event, _ := record["event"].(map[string]any)
	if record["level"] != level || event["time"] == nil {
		t.Fatalf("wrong join document line: %v", record)
	}
	for field, want := range map[string]any{"version": "review-join.v2", "run_id": runID, "execution_arn": executionARN,
		"lambda_request_id": requestID, "bucket": "test-artifacts", "decision": "blocked", "expected_count": float64(2), "received_count": float64(1)} {
		if event[field] != want {
			t.Fatalf("%s=%v want %v: %v", field, event[field], want, record)
		}
	}
	instances, ok := event["instances"].([]any)
	if !ok || len(instances) != 2 {
		t.Fatalf("lost join instances: %v", record)
	}
	first, _ := instances[0].(map[string]any)
	if first["reviewer_id"] != "codex" || first["attempt_id"] != "codexattempt0001" ||
		first["reconciliation"] != "unreconciled" || first["extraction"] != "skipped_native_failure" ||
		first["manifest"] != "runs/"+runID+"/providers/codex/review/codexattempt0001/manifest.json" ||
		first["extraction_manifest"] != "runs/"+runID+"/extraction/codex/"+normID+"/manifest.json" {
		t.Fatalf("lost branch facts: %v", first)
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
			store := &evidenceStore{objects: map[string][]byte{}}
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
			for key := range store.objects {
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

func TestRetainedWorkflowHistoryNamesGateWithoutPayloads(t *testing.T) {
	store := &evidenceStore{objects: map[string][]byte{}}
	work := []cloudstage.ProviderWork{{Provider: "claude", ReviewerID: "opus-medium", ProviderAttemptID: "claudeattempt001"}, {Provider: "claude", ReviewerID: "opus-low", ProviderAttemptID: "claudeattempt002"}}
	named := func(name string) *types.StateEnteredEventDetails {
		return &types.StateEnteredEventDetails{Name: aws.String(name), Input: aws.String("PRIVATE_PAYLOAD")}
	}
	err := retainControlHistory(context.Background(), store, "bucket", runID, []types.HistoryEvent{
		{Id: 1, Type: types.HistoryEventTypeMapIterationStarted, MapIterationStartedEventDetails: &types.MapIterationEventDetails{Index: 1}},
		{Id: 2, PreviousEventId: 1, Type: types.HistoryEventTypeTaskStateEntered, StateEnteredEventDetails: named("ReviewMachineExtract")},
		{Id: 3, PreviousEventId: 2, Type: types.HistoryEventTypeTaskScheduled},
		{Id: 4, PreviousEventId: 3, Type: types.HistoryEventTypeTaskStarted},
		{Id: 5, PreviousEventId: 4, Type: types.HistoryEventTypeTaskSucceeded},
		{Id: 6, PreviousEventId: 5, Type: types.HistoryEventTypeMapIterationSucceeded, MapIterationSucceededEventDetails: &types.MapIterationEventDetails{Index: 1}},
		{Id: 7, PreviousEventId: 6, Type: types.HistoryEventTypeChoiceStateEntered, StateEnteredEventDetails: named("ReviewMachineReconciliationGate")},
		{Id: 8, PreviousEventId: 7, Type: types.HistoryEventTypeChoiceStateExited, StateExitedEventDetails: &types.StateExitedEventDetails{Name: aws.String("ReviewMachineReconciliationGate"), Output: aws.String("PRIVATE_PAYLOAD")}},
	}, work)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range store.objects {
		var got struct {
			Version string `json:"version"`
			Events  []struct {
				ID       int64  `json:"id"`
				State    string `json:"state"`
				Reviewer string `json:"reviewer"`
			} `json:"events"`
		}
		if err := json.Unmarshal(raw, &got); err != nil || got.Version != "workflow-timing.v2" || strings.Contains(string(raw), "PRIVATE_PAYLOAD") {
			t.Fatalf("missing state names or leaked payload: %s", raw)
		}
		// Normalization launch, start and finish are attributed to their branch;
		// the gate after the Map belongs to no branch.
		for _, e := range got.Events {
			want := ""
			if e.ID >= 1 && e.ID <= 5 {
				want = "opus-low"
			}
			if e.Reviewer != want {
				t.Fatalf("event %d reviewer=%q want %q", e.ID, e.Reviewer, want)
			}
		}
		if got.Events[6].State != "ReviewMachineReconciliationGate" {
			t.Fatalf("gate state name missing: %s", raw)
		}
	}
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
			key, _ := rec["key"].(string)
			if rec["decision"] != decision || rec["expected_count"] != float64(len(results)) || len(h.store.objects[key]) == 0 || len(h.checks) != 1 {
				t.Fatalf("join did not retain its decision or update a Check: %v", rec)
			}
			logbudgettest.Check(t, logbudget.Join, logs.Bytes())
		})
	}
}
