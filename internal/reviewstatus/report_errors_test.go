package reviewstatus

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dynamotypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
)

// assertClassified checks the classification, phase and authored message the
// reporter's caller logs and returns for a reporting failure.
func assertClassified(t *testing.T, err error, class reviewer.Classification, phase, message string) {
	t.Helper()
	var classified *reviewer.Error
	if !errors.As(err, &classified) || classified.Classification != class || classified.Phase != phase || classified.Message != message {
		t.Fatalf("classification = %+v, want %s/%s %q (err=%v)", classified, class, phase, message, err)
	}
	if want := fmt.Sprintf("reviewer %s: %s: %s", phase, class, message); reviewer.FailureMessage(err) != want {
		t.Fatalf("FailureMessage = %q, want %q", reviewer.FailureMessage(err), want)
	}
}

func TestReportingFailuresAreClassifiedAndAuthored(t *testing.T) {
	// Each real review-progress failure keeps its own class and message: only
	// storage and busy failures are transient transfer failures.
	for _, tc := range []struct {
		name    string
		table   *progressTable
		class   reviewer.Classification
		message string
	}{
		{"checkpoint storage failure", &progressTable{admitted: true, getErr: &smithy.GenericAPIError{Code: "ProvisionedThroughputExceededException", Message: "PRIVATE_SDK_TEXT"}},
			reviewer.ArtifactTransfer, "reviewed commit checkpoint could not be recorded: review progress could not be read"},
		{"checkpoint busy", &progressTable{admitted: true, state: true, writeErr: &dynamotypes.TransactionConflictException{Message: aws.String("PRIVATE_SDK_TEXT")}},
			reviewer.ArtifactTransfer, "reviewed commit checkpoint stayed busy under concurrent review progress updates"},
		{"checkpoint without admission", &progressTable{},
			reviewer.InvalidRequest, "reviewed commit checkpoint has no matching accepted admission for this run"},
		{"checkpoint without progress state", &progressTable{admitted: true},
			reviewer.InvalidOutput, "reviewed commit checkpoint could not be recorded: review progress state is missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			admitted(t, h)
			h.provider(0, "success")
			h.r.Progress = reviewprogress.DynamoStore{API: tc.table, Table: "progress"}
			logs := captureLogs(t)
			_, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN})
			assertClassified(t, err, tc.class, "checkpoint", tc.message)
			if strings.Contains(logs.String(), "PRIVATE_SDK_TEXT") || strings.Contains(err.Error(), "PRIVATE_SDK_TEXT") {
				t.Fatalf("SDK text leaked: %s", logs)
			}
		})
	}
	t.Run("successful reviewer does not match the run", func(t *testing.T) {
		h := newHarness(t)
		h.prepared()
		h.provider(0, "success")
		provider := decodeAttempt(t, h, 0)
		provider.Input.RunManifestSHA256 = strings.Repeat("f", 64)
		h.put(manifests.ProviderAttemptPath("codex", provider.ProviderAttemptID), provider)
		_, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN})
		assertClassified(t, err, reviewer.InvalidOutput, "report", "reviewer codex completion does not match the run: successful reviewer input does not match run manifest")
	})
}

// Losing the report's own timing evidence after its work finished never
// fails the report: the Check update and a recorded extraction stand, the
// storage failure is an ERROR record, and the completion record says the
// diagnostics are incomplete. A failed report keeps its primary failure.
func TestReportTimingLossDoesNotFailCommittedReports(t *testing.T) {
	assertIncomplete := func(t *testing.T, logs *bytes.Buffer, failed bool) {
		t.Helper()
		if record := oneRecord(t, logs, "stage_timing_storage_failed"); record["level"] != "ERROR" || record["stage"] != "report" {
			t.Fatalf("timing storage failure record = %v", record)
		}
		completed := oneRecord(t, logs, "review_report_completed")
		if completed["diagnostics_incomplete"] != true || completed["reporting_failed"] != failed {
			t.Fatalf("completion record = %v", completed)
		}
		if strings.Contains(logs.String(), "PRIVATE_SDK_TEXT") {
			t.Fatalf("timing failure text leaked: %s", logs)
		}
	}
	t.Run("check update", func(t *testing.T) {
		h := newHarness(t)
		h.prepared()
		h.r.Evidence = &timingFailStore{h.store}
		logs := captureLogs(t)
		if _, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN}); err != nil {
			t.Fatalf("timing loss failed the report: %v", err)
		}
		if len(h.checks) != 1 {
			t.Fatalf("checks = %d", len(h.checks))
		}
		assertIncomplete(t, logs, false)
	})
	t.Run("recorded extraction", func(t *testing.T) {
		h := newHarness(t)
		h.prepared()
		h.provider(0, "success")
		h.extraction(0, nil)
		h.r.Evidence = &timingFailStore{h.store}
		logs := captureLogs(t)
		result, err := h.r.ReportResult(context.Background(), branchEvent("codex", "codexattempt0001", nil))
		if err != nil || result.Branch == nil || result.Branch.Extraction != manifests.ExtractionRecorded {
			t.Fatalf("timing loss changed the branch result: %+v %v", result.Branch, err)
		}
		assertIncomplete(t, logs, false)
	})
	t.Run("failed report keeps its failure", func(t *testing.T) {
		h := newHarness(t)
		h.prepared()
		admitted(t, h)
		h.provider(0, "success")
		h.r.Progress = unavailableProgress()
		h.r.Evidence = &timingFailStore{h.store}
		logs := captureLogs(t)
		_, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN})
		assertClassified(t, err, reviewer.ArtifactTransfer, "checkpoint", "reviewed commit checkpoint could not be recorded: review progress could not be read")
		assertIncomplete(t, logs, true)
	})
}

// Losing the workflow's control history after the Check was upserted follows
// the same rule as timing evidence: the Check says diagnostics are incomplete,
// one ERROR record names the loss with a stable reason and MAR-authored
// detail, the completion record carries diagnostics_incomplete, and the
// report neither fails nor loses a primary failure of its own.
func TestControlHistoryLossDoesNotFailCommittedReports(t *testing.T) {
	assertLost := func(t *testing.T, h *harness, logs *bytes.Buffer, failed bool) {
		t.Helper()
		if len(h.checks) != 1 || !strings.Contains(h.checks[0].Output.Summary, "Diagnostics incomplete: workflow timing evidence could not be retained.") {
			t.Fatalf("checks = %+v", h.checks)
		}
		record := oneRecord(t, logs, "review_control_history_retention_failed")
		for key, want := range map[string]any{"level": "ERROR", "run_id": runID, "execution_arn": executionARN, "reason": "control_history_retention_failed",
			"detail": "reviewer evidence: artifact_transfer_failed: workflow timing evidence could not be retained"} {
			if record[key] != want {
				t.Fatalf("%s = %v, want %v in %v", key, record[key], want, record)
			}
		}
		completed := oneRecord(t, logs, "review_report_completed")
		if completed["diagnostics_incomplete"] != true || completed["reporting_failed"] != failed {
			t.Fatalf("completion record = %v", completed)
		}
		if strings.Contains(logs.String(), "PRIVATE_SDK_TEXT") {
			t.Fatalf("storage failure text leaked: %s", logs)
		}
	}
	t.Run("check update", func(t *testing.T) {
		h := newHarness(t)
		h.prepared()
		h.r.Evidence = &historyFailStore{h.store}
		logs := captureLogs(t)
		if _, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN}); err != nil {
			t.Fatalf("control history loss failed the report: %v", err)
		}
		assertLost(t, h, logs, false)
	})
	t.Run("failed report keeps its failure", func(t *testing.T) {
		h := newHarness(t)
		h.prepared()
		admitted(t, h)
		h.provider(0, "success")
		h.r.Progress = unavailableProgress()
		h.r.Evidence = &historyFailStore{h.store}
		logs := captureLogs(t)
		_, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN})
		assertClassified(t, err, reviewer.ArtifactTransfer, "checkpoint", "reviewed commit checkpoint could not be recorded: review progress could not be read")
		if len(reviewer.SecondaryFailures(err)) != 0 {
			t.Fatalf("control history loss joined the report failure: %v", err)
		}
		assertLost(t, h, logs, true)
	})
	// The loss is tolerated, never retried, so a caller's retry hint does
	// not lower its storage failure to an expected WARN.
	t.Run("under a retry hint", func(t *testing.T) {
		h := newHarness(t)
		h.prepared()
		h.r.Evidence = &historyFailStore{h.store}
		logs := captureLogs(t)
		ctx := WithRetriedAttempt(context.Background(), func(error) bool { return true })
		if _, err := h.r.ReportResult(ctx, Event{ExecutionARN: executionARN}); err != nil {
			t.Fatalf("control history loss failed the report: %v", err)
		}
		record := oneRecord(t, logs, "service_failure")
		if record["level"] != "ERROR" || record["expected_failure"] != nil || !strings.Contains(record["key"].(string), "/status/history/") ||
			record["run_id"] != runID || record["execution_arn"] != executionARN || record["stage"] != "report" {
			t.Fatalf("control history service_failure = %v", record)
		}
		assertLost(t, h, logs, false)
	})
}

type historyFailStore struct{ *evidenceStore }

func (s *historyFailStore) PutImmutable(ctx context.Context, bucket, key string, r io.Reader, size int64, sum, contentType string) error {
	if strings.Contains(key, "/status/history/") {
		return artifacts.ServiceFailure(ctx, "S3", "PutObject", key, &smithy.GenericAPIError{Code: "InternalError", Message: "PRIVATE_SDK_TEXT"})
	}
	return s.evidenceStore.PutImmutable(ctx, bucket, key, r, size, sum, contentType)
}

// admitted records an admission in the run manifest so a success checkpoints.
func admitted(t *testing.T, h *harness) {
	t.Helper()
	var run prepare.Manifest
	if err := json.Unmarshal(h.objects["run-manifest.json"], &run); err != nil {
		t.Fatal(err)
	}
	run.Admission = &reviewprogress.Admission{RunID: runID, Ordinal: 1, Head: run.HeadCommit, Base: run.BaseCommit}
	run.ReviewRange = &prepare.ReviewRange{Scope: "full", BaseCommit: run.BaseCommit, Reason: "no successful review"}
	h.put("run-manifest.json", run)
}

func decodeAttempt(t *testing.T, h *harness, index int) manifests.ProviderAttempt {
	t.Helper()
	p := h.input.Providers[index]
	m, err := manifests.DecodeProviderAttempt(h.objects[manifests.ProviderAttemptPath(p.Provider, p.ProviderAttemptID)])
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// timingFailStore fails only the report's stage-timing writes.
type timingFailStore struct{ *evidenceStore }

func (s *timingFailStore) PutImmutable(ctx context.Context, bucket, key string, r io.Reader, size int64, sum, contentType string) error {
	if strings.Contains(key, "/status/timing/") {
		return errors.New("PRIVATE_SDK_TEXT")
	}
	return s.evidenceStore.PutImmutable(ctx, bucket, key, r, size, sum, contentType)
}

// A service_failure logged by shared storage code during reporting joins the
// execution, run and invocation it served, and a branch report adds the
// reviewer instance and attempt.
func TestReportingServiceFailuresCarryCorrelation(t *testing.T) {
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "report-request-1"})
	t.Run("check update", func(t *testing.T) {
		h := newHarness(t)
		h.prepared()
		h.provider(0, "success")
		h.r.Evidence = &listedStore{evidenceStore: h.store, deny: map[string]bool{extractionKey("codex"): true}}
		logs := captureLogs(t)
		if _, err := h.r.ReportResult(ctx, Event{ExecutionARN: executionARN}); err == nil {
			t.Fatal("denied listing succeeded")
		}
		record := oneRecord(t, logs, "service_failure")
		for key, want := range map[string]any{"run_id": runID, "execution_arn": executionARN, "lambda_request_id": "report-request-1", "stage": "report", "operation": "ListObjectsV2"} {
			if record[key] != want {
				t.Fatalf("service_failure %s = %v, want %v: %v", key, record[key], want, record)
			}
		}
	})
	t.Run("extraction branch", func(t *testing.T) {
		h := newHarness(t)
		h.prepared()
		h.provider(0, "success")
		h.r.Evidence = &listedStore{evidenceStore: h.store, deny: map[string]bool{extractionKey("codex"): true}}
		logs := captureLogs(t)
		if _, err := h.r.ReportResult(ctx, branchEvent("codex", "codexattempt0001", nil)); err == nil {
			t.Fatal("denied listing succeeded")
		}
		record := oneRecord(t, logs, "service_failure")
		for key, want := range map[string]any{"run_id": runID, "execution_arn": executionARN, "lambda_request_id": "report-request-1", "reviewer_id": "codex",
			"provider": "codex", "provider_attempt_id": "codexattempt0001", "normalization_attempt_id": normID} {
			if record[key] != want {
				t.Fatalf("service_failure %s = %v, want %v: %v", key, record[key], want, record)
			}
		}
	})
}

// The Check lists at most maxListedWarnings findings and counts the rest.
func TestFidelityWarningListIsCapped(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.provider(0, "success")
	codex := h.extraction(0, nil)
	h.provider(1, "success")
	h.extraction(1, nil)
	link := manifests.LinkedObject{Path: codex.ManifestPath, SizeBytes: codex.ManifestSize, SHA256: codex.ManifestSHA256}
	var warnings []manifests.FidelityWarningRecord
	for i := 1; i <= maxListedWarnings+1; i++ {
		id := fmt.Sprintf("codex-entry-%d", i)
		warnings = append(warnings, manifests.FidelityWarningRecord{FindingID: id, Provider: "codex", ProviderAttemptID: "codexattempt0001", Extraction: link, GroupRepresentative: id, Selected: true, Reason: "meaning may differ"})
	}
	h.normalized("success", warnings...)
	h.execution.description.Status = types.ExecutionStatusSucceeded
	h.execution.history = []types.HistoryEvent{entered(1, "Finalize"), ended(2, 1, types.HistoryEventTypeTaskSucceeded)}
	summary := h.report(t).Output.Summary
	for _, want := range []string{"**Fidelity warnings:** 21 advisory", "Finding codex-entry-20 from", "…and 1 more."} {
		if !strings.Contains(summary, want) {
			t.Fatalf("missing %q:\n%s", want, summary)
		}
	}
	if strings.Contains(summary, "codex-entry-21") {
		t.Fatalf("listed a warning beyond the cap:\n%s", summary)
	}
}

func TestGitHubResponseFailuresAreAuthored(t *testing.T) {
	for _, tc := range []struct {
		name, body, message string
	}{
		{"invalid JSON", "not json", "GitHub reporting response is invalid"},
		{"invalid head", `{"head":{"sha":"PRIVATE_HEAD"}}`, "GitHub PR head is invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			_, err := GitHub{URL: server.URL, Token: "test-token"}.Head(context.Background(), "acme/widget", 7)
			if failure.Message(err) != tc.message || reviewer.FailureMessage(err) != tc.message || strings.Contains(err.Error(), "PRIVATE") {
				t.Fatalf("err = %v", err)
			}
		})
	}
	t.Run("invalid URL", func(t *testing.T) {
		_, err := GitHub{URL: "http://[::1", Token: "test-token"}.Head(context.Background(), "acme/widget", 7)
		if failure.Message(err) != "GitHub reporting URL is invalid" {
			t.Fatalf("err = %v", err)
		}
	})
}

// progressTable is the DynamoDB boundary of the real review-progress store.
// admitted stores the harness run's accepted admission and state its
// progress state; getErr and writeErr fail every read or write.
type progressTable struct {
	admitted, state  bool
	getErr, writeErr error
}

func (p *progressTable) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if p.getErr != nil {
		return nil, p.getErr
	}
	var data any
	switch in.Key["sk"].(*dynamotypes.AttributeValueMemberS).Value {
	case "1/7/run/" + runID:
		if p.admitted {
			data = reviewprogress.Admission{RunID: runID, Ordinal: 1, Head: strings.Repeat("a", 40), Base: strings.Repeat("c", 40)}
		}
	case "1/7/state":
		if p.state {
			data = map[string]any{"revision": 1, "ordinal": 1}
		}
	}
	if data == nil {
		return &dynamodb.GetItemOutput{}, nil
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	return &dynamodb.GetItemOutput{Item: map[string]dynamotypes.AttributeValue{"data": &dynamotypes.AttributeValueMemberS{Value: string(raw)}}}, nil
}

func (p *progressTable) TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	return &dynamodb.TransactWriteItemsOutput{}, p.writeErr
}

// unavailableProgress is the real review-progress store over a throttled table.
func unavailableProgress() reviewprogress.Store {
	return reviewprogress.DynamoStore{API: &progressTable{getErr: &smithy.GenericAPIError{Code: "ThrottlingException", Message: "PRIVATE_SDK_TEXT"}}, Table: "progress"}
}

// A failed attempt's completion record is WARN only when the caller's retry
// predicate accepts the failure, since only then does a retry follow.
func TestRetriedAttemptCompletionLevelFollowsTheCallersRetry(t *testing.T) {
	for _, tc := range []struct {
		name    string
		retried func(error) bool
		level   string
	}{
		{"retried failure", func(err error) bool { return err != nil }, "WARN"},
		{"failure the caller will not retry", func(error) bool { return false }, "ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			r := Reporter{ExecutionPrefix: "arn:aws:states:us-east-1:123456789012:execution:review:"}
			ctx := WithRetriedAttempt(context.Background(), tc.retried)
			if _, err := r.ReportResult(ctx, Event{ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:other:run"}); err == nil {
				t.Fatal("report outside the workflow succeeded")
			}
			if record := oneRecord(t, logs, "review_report_completed"); record["level"] != tc.level || record["reporting_failed"] != true {
				t.Fatalf("completion record = %v", record)
			}
		})
	}
}
