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
			store := &evidenceStore{objects: map[string][]byte{}, fail: kind == "history retention failure"}
			h.r.Evidence = store
			if kind == "artifact failure" {
				h.r.Read = func(context.Context, string) ([]byte, error) { return nil, errors.New("PRIVATE_RESPONSE") }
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
			for _, text := range []string{"review_report_completed", "report-request", runID} {
				if !strings.Contains(logs.String(), text) {
					t.Fatalf("missing diagnostic %s", text)
				}
			}
			// A read that returns no bytes has no artifact line; its outcome is
			// on the read_status_artifact timing event checked below.
			if strings.Contains(logs.String(), `"msg":"review_report_artifact"`) {
				t.Fatalf("redundant artifact line: %s", logs.String())
			}
			if kind != "artifact failure" {
				outcomeFound := false
				for _, record := range logctxtest.Lines(t, logs.Bytes()) {
					if record["msg"] != "review_report_outcome" {
						continue
					}
					outcomeFound = true
					if label, ok := record["label"].(string); !ok || label == "" || record["component"] != "report" {
						t.Fatalf("report outcome lost its label or process component: %v", record)
					}
				}
				if !outcomeFound || result.Conclusion != "failure" {
					t.Fatalf("wrong failure projection %+v", result)
				}
			}
			if strings.Contains(logs.String(), "PRIVATE_RESPONSE") || strings.Contains(logs.String(), "backend secret payload") {
				t.Fatal("unsafe logging")
			}
			for key, body := range store.objects {
				if bytes.Contains(body, []byte("PRIVATE_RESPONSE")) || bytes.Contains(body, []byte("backend secret payload")) {
					t.Fatalf("unsafe stored evidence %s: %s", key, body)
				}
			}
			local := map[string]int{}
			var postOpen []telemetry.Event
			for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
				var row struct {
					Msg   string          `json:"msg"`
					Level string          `json:"level"`
					Event telemetry.Event `json:"event"`
				}
				if err := json.Unmarshal(line, &row); err != nil {
					t.Fatal(err)
				}
				if row.Msg != "stage_timing" {
					continue
				}
				if row.Level != "INFO" {
					t.Fatalf("wrong timing log level: %s", line)
				}
				e := row.Event
				switch e.Name {
				case "report_invocation", "describe_execution":
					local[e.Name+"/"+e.Phase]++
					if e.Name == "report_invocation" && e.Phase == "completed" && (e.RunID != runID || e.InvocationID != "report-request") {
						t.Fatalf("uncorrelated invocation: %+v", e)
					}
				default:
					if !store.fail {
						t.Fatalf("duplicated durable reporter timing in log: %s", line)
					}
					postOpen = append(postOpen, e)
				}
			}
			for _, key := range []string{"report_invocation/started", "report_invocation/completed", "describe_execution/started", "describe_execution/completed"} {
				if local[key] != 1 {
					t.Fatalf("wrong local timing counts: %v", local)
				}
			}
			for key, body := range store.objects {
				if !strings.HasPrefix(key, "runs/"+runID+"/status/timing/") {
					continue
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
				if e.Name == "read_status_artifact" && e.Phase == "completed" && strings.HasSuffix(e.Resource, "/preparation.json") {
					found["preparation.json"] = true
					wantOutcome := "success"
					if kind == "artifact failure" {
						wantOutcome = "failed"
					}
					if e.ResponseSHA256 != "" || e.Outcome != wantOutcome || e.RunID != runID {
						t.Fatalf("wrong missing/failed artifact evidence: %+v", e)
					}
				}
			}
			if !found["preparation.json"] {
				t.Fatal("missing artifact diagnostic")
			}
			if kind != "artifact failure" {
				for _, name := range []string{"execution_history_page", "github_check_update", "github_trigger_reaction"} {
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
