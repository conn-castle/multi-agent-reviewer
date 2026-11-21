package reviewstatus

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func TestReportDiagnosticsCoverFailureAndReportingFailure(t *testing.T) {
	for _, kind := range []string{"review failure", "artifact failure", "history retention failure", "reaction failure"} {
		t.Run(kind, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			delete(h.objects, "preparation.json") // Accepted runs need not have a policy artifact.
			h.r.Evidence = &evidenceStore{objects: map[string][]byte{}}
			if kind == "artifact failure" {
				h.r.Read = func(context.Context, string) ([]byte, error) { return nil, errors.New("PRIVATE_RESPONSE") }
			}
			if kind == "history retention failure" {
				h.r.Evidence = &evidenceStore{objects: map[string][]byte{}, fail: true}
			}
			if kind == "reaction failure" {
				h.eyesStatus = 403
			}
			var logs bytes.Buffer
			prior := slog.Default()
			slog.SetDefault(logctx.New(&logs, "report"))
			defer slog.SetDefault(prior)
			ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "report-request"})
			var result Result
			_, err := logctxtest.Invoke(t, ctx, logctx.Lambda(func(ctx context.Context, event Event) error {
				var err error
				result, err = h.r.ReportResult(ctx, event)
				return err
			}), Event{ExecutionARN: executionARN, Failed: true})
			// Lost control history is diagnostics only; it never fails the report.
			if (err == nil) != (kind == "review failure" || kind == "history retention failure") {
				t.Fatalf("unexpected reporting error %v", err)
			}
			for _, text := range []string{"review_report_completed", "report-request", runID, "describe_execution", "review_report_artifact"} {
				if !strings.Contains(logs.String(), text) {
					t.Fatalf("missing diagnostic %s", text)
				}
			}
			if kind != "artifact failure" {
				for _, text := range []string{"review_report_outcome", "execution_history_page", "github_check_update", "github_trigger_reaction"} {
					if !strings.Contains(logs.String(), text) {
						t.Fatalf("missing diagnostic %s", text)
					}
				}
				for _, record := range logctxtest.Lines(t, logs.Bytes()) {
					if record["msg"] != "review_report_outcome" {
						continue
					}
					if label, ok := record["label"].(string); !ok || label == "" || record["component"] != "report" {
						t.Fatalf("report outcome lost its label or process component: %v", record)
					}
				}
				if result.Conclusion != "failure" {
					t.Fatalf("wrong failure projection %+v", result)
				}
			}
			if kind == "artifact failure" && !strings.Contains(logs.String(), `"read_failed":true`) {
				t.Fatal("artifact failure invisible")
			}
			if strings.Contains(logs.String(), "PRIVATE_RESPONSE") || strings.Contains(logs.String(), "backend secret payload") {
				t.Fatal("unsafe logging")
			}
			invocationFound, absentFound := false, false
			for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
				var row struct {
					Event telemetry.Event `json:"event"`
				}
				if err := json.Unmarshal(line, &row); err != nil {
					t.Fatal(err)
				}
				e := row.Event
				if e.Name == "report_invocation" && e.Phase == "completed" {
					invocationFound = true
					if e.RunID != runID || e.InvocationID != "report-request" {
						t.Fatalf("uncorrelated invocation: %+v", e)
					}
				}
				if e.Name == "read_status_artifact" && e.Phase == "completed" && strings.HasSuffix(e.Resource, "/preparation.json") {
					absentFound = true
					if e.ResponseSHA256 != "" {
						t.Fatalf("nonexistent/failed artifact has digest: %+v", e)
					}
				}
			}
			if !invocationFound || !absentFound {
				t.Fatal("missing invocation/artifact diagnostic")
			}
		})
	}
}

func TestCaughtWorkflowFailureHasCorrelatedSafeRecord(t *testing.T) {
	for _, tc := range []struct{ stage, code, want string }{
		{"admission", "Sandbox.Timedout", "Sandbox.Timedout"},
		{"prepare", "States.Timeout", "States.Timeout"},
		{"admission", "PRIVATE_CAUSE with spaces", "unclassified"},
	} {
		t.Run(tc.stage+"/"+tc.want, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			var logs bytes.Buffer
			prior := slog.Default()
			slog.SetDefault(logctx.New(&logs, "reviewstatus"))
			defer slog.SetDefault(prior)
			_, _ = h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN, Failed: true,
				WorkflowFailure: &WorkflowFailure{Stage: tc.stage, Error: tc.code}})
			record := oneRecord(t, &logs, "workflow_stage_failure")
			for k, want := range map[string]any{"level": "ERROR", "run_id": runID,
				"execution_arn": executionARN, "failed_stage": tc.stage,
				"reason": "caught_task_failure", "error_code": tc.want} {
				if record[k] != want {
					t.Fatalf("%s = %v, want %v", k, record[k], want)
				}
			}
			if strings.Contains(logs.String(), "PRIVATE_CAUSE") {
				t.Fatal("unsafe caught error text logged")
			}
		})
	}
}
