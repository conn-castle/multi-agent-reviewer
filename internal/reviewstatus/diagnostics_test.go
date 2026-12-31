package reviewstatus

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"strings"
	"testing"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func TestReportDiagnosticsCoverFailureAndReportingFailure(t *testing.T) {
	for _, kind := range []string{"review failure", "artifact failure", "reaction failure", "recovery head failure"} {
		t.Run(kind, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			delete(h.objects, cloudstage.AdmissionPath) // Accepted runs need not have a policy artifact.
			store := &evidenceStore{fail: true}
			h.r.Evidence = store
			if kind == "artifact failure" {
				h.r.Read = func(context.Context, string) ([]byte, error) { return nil, errors.New("PRIVATE_RESPONSE") }
			}
			if kind == "reaction failure" {
				h.eyesStatus = 403
			}
			if kind == "recovery head failure" {
				h.input.Recovery = &cloudstage.RecoveryReference{Generation: 1}
				raw, _ := json.Marshal(h.input)
				h.execution.description.Input = aws.String(string(raw))
				h.headStatus = 502
			}
			logs := logctxtest.Capture(t, "report")
			ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "report-request"})
			var result Result
			_, err := logctxtest.Invoke(t, ctx, logctx.Lambda(func(ctx context.Context, event Event) error {
				var err error
				result, err = h.r.ReportResult(ctx, event)
				return err
			}), Event{ExecutionARN: executionARN, Failed: true})
			// Timing logs never write to the store or change the reporting outcome.
			if (err == nil) != (kind == "review failure") {
				t.Fatalf("unexpected reporting error %v", err)
			}
			for _, row := range logctxtest.Lines(t, logs.Bytes()) {
				switch row["msg"] {
				case "review_report_completed", "review_report_outcome", "review_report_artifact":
					t.Fatalf("redundant diagnostic: %v", row)
				}
			}
			if kind != "artifact failure" && result.Conclusion != "failure" {
				t.Fatalf("wrong failure projection %+v", result)
			}
			if strings.Contains(logs.String(), "PRIVATE_RESPONSE") || strings.Contains(logs.String(), "backend secret payload") {
				t.Fatal("unsafe logging")
			}
			if len(store.Objects) != 0 {
				t.Fatalf("status wrote objects: %v", store.Objects)
			}
			var postOpen []telemetry.Event
			for _, line := range logctxtest.Lines(t, logs.Bytes()) {
				if line["msg"] != "stage_timing" {
					continue
				}
				body, err := json.Marshal(line["event"])
				if err != nil {
					t.Fatal(err)
				}
				var event telemetry.Event
				if err := json.Unmarshal(body, &event); err != nil {
					t.Fatal(err)
				}
				postOpen = append(postOpen, event)
			}
			found := map[string]bool{}
			for _, e := range postOpen {
				found[e.Name] = true
				if e.Name == "github_check_update" && e.Phase == "completed" {
					found["github_check_update_completed"] = true
					if kind == "recovery head failure" && e.Outcome != "failed" {
						t.Fatalf("github_check_update completed outcome = %q, want failed", e.Outcome)
					}
				}
				if e.Name == "read_status_artifact" && e.Phase == "completed" && strings.HasSuffix(e.Resource, "/admission.json") {
					found["admission.json"] = true
					wantOutcome := "success"
					if kind == "artifact failure" {
						wantOutcome = "failed"
					}
					if e.ResponseSHA256 != "" || e.Outcome != wantOutcome || e.RunID != runID {
						t.Fatalf("wrong missing/failed artifact evidence: %+v", e)
					}
				}
			}
			if !found["admission.json"] {
				t.Fatal("missing artifact diagnostic")
			}
			if kind != "artifact failure" {
				wantPhases := []string{"execution_history_page", "github_check_update", "github_check_update_completed", "github_trigger_reaction"}
				if kind == "recovery head failure" {
					wantPhases = []string{"execution_history_page", "github_check_update", "github_check_update_completed"}
				}
				for _, name := range wantPhases {
					if !found[name] {
						t.Fatalf("missing post-open timing %s", name)
					}
				}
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
			logs := logctxtest.Capture(t, "reviewstatus")
			_, _ = h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN, Failed: true,
				WorkflowFailure: &WorkflowFailure{Stage: tc.stage, Error: tc.code}})
			record := logctxtest.OnlyRecord(t, logs.Bytes(), "workflow_stage_failure")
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
