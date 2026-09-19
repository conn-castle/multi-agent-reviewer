package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func TestEveryWebhookExitRecordsReceiptAndDecision(t *testing.T) {
	for _, tc := range []struct {
		name, decision string
		mutate         func(*Handler, *events.LambdaFunctionURLRequest, *fakeStarter)
	}{
		{"accepted", "accepted", func(*Handler, *events.LambdaFunctionURLRequest, *fakeStarter) {}},
		{"method", "rejected", func(_ *Handler, r *events.LambdaFunctionURLRequest, _ *fakeStarter) {
			r.RequestContext.HTTP.Method = "GET"
		}},
		{"body_size", "rejected", func(_ *Handler, r *events.LambdaFunctionURLRequest, _ *fakeStarter) {
			r.Body = strings.Repeat("x", (2<<20)+1)
		}},
		{"encoding", "rejected", func(_ *Handler, r *events.LambdaFunctionURLRequest, _ *fakeStarter) {
			r.Body = "!"
			r.IsBase64Encoded = true
		}},
		{"signature", "rejected", func(_ *Handler, r *events.LambdaFunctionURLRequest, _ *fakeStarter) {
			r.Headers["x-hub-signature-256"] = "secret-signature"
		}},
		{"secret", "failed", func(h *Handler, _ *events.LambdaFunctionURLRequest, _ *fakeStarter) {
			h.Secret = func(context.Context) ([]byte, error) { return nil, errors.New("secret-error-content") }
		}},
		{"action", "ignored", func(_ *Handler, r *events.LambdaFunctionURLRequest, _ *fakeStarter) { *r = signedRequest("edited") }},
		{"event", "ignored", func(_ *Handler, r *events.LambdaFunctionURLRequest, _ *fakeStarter) {
			r.Headers["x-github-event"] = "push"
		}},
		{"ping", "ping", func(_ *Handler, r *events.LambdaFunctionURLRequest, _ *fakeStarter) {
			r.Headers["x-github-event"] = "ping"
		}},
		{"installation", "rejected", func(h *Handler, _ *events.LambdaFunctionURLRequest, _ *fakeStarter) { h.InstallationID = 999 }},
		{"start", "failed", func(_ *Handler, _ *events.LambdaFunctionURLRequest, s *fakeStarter) {
			s.err = errors.New("secret-error-content")
		}},
		{"redelivery", "already_accepted", func(_ *Handler, _ *events.LambdaFunctionURLRequest, s *fakeStarter) {
			s.err = &types.ExecutionAlreadyExists{}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			starter := &fakeStarter{}
			h := testHandler(starter)
			h.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			r := signedRequest("opened")
			tc.mutate(&h, &r, starter)
			out, err := h.Handle(context.Background(), r)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
			if len(lines) < 2 {
				t.Fatalf("want receipt and decision, got %s", logs.String())
			}
			var receipt, decision map[string]any
			if err := json.Unmarshal([]byte(lines[0]), &receipt); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(lines[len(lines)-1]), &decision); err != nil {
				t.Fatal(err)
			}
			if receipt["msg"] != "webhook_received" || decision["msg"] != "webhook_decision" || decision["decision"] != tc.decision || decision["http_status"] != float64(out.StatusCode) || decision["reason"] != out.Body || decision["delivery_id"] != "delivery-1" {
				t.Fatalf("%v %v", receipt, decision)
			}
			for _, secret := range []string{"synthetic-secret", "secret-signature", "secret-error-content", r.Body} {
				if secret != "" && strings.Contains(logs.String(), secret) {
					t.Fatal("log leaked request or secret")
				}
			}
			if tc.decision == "accepted" && (decision["run_id"] == nil || decision["execution_name"] == nil) {
				t.Fatal("accepted delivery cannot be correlated")
			}
		})
	}
}

func TestAcceptedWebhookLogsEveryDependency(t *testing.T) {
	var logs bytes.Buffer
	h := testHandler(&fakeStarter{})
	h.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	h.Settings = settingsStore{doc: reviewsettings.Empty()}
	out, err := h.Handle(context.Background(), signedRequest("opened"))
	if err != nil || out.StatusCode != 202 {
		t.Fatalf("response=%+v err=%v", out, err)
	}
	starts, completions := map[string]int{}, map[string]int{}
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		name, _ := record["operation"].(string)
		switch record["msg"] {
		case "webhook_operation_started":
			starts[name]++
		case "webhook_operation_completed":
			completions[name]++
			if record["success"] != true || record["duration_ms"] == nil {
				t.Fatalf("invalid completion: %s", line)
			}
		}
	}
	for _, name := range []string{"load_webhook_secret", "reuse_execution_input", "load_settings", "store_execution_input", "start_workflow"} {
		if starts[name] != 1 || completions[name] != 1 {
			t.Fatalf("operation %s: starts=%v completions=%v", name, starts, completions)
		}
	}
}

func TestWebhookLogsOperationBeforeDependencyReturns(t *testing.T) {
	var logs bytes.Buffer
	h := testHandler(&fakeStarter{})
	h.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	h.Secret = func(context.Context) ([]byte, error) {
		// Observe while the dependency is running, before any terminal log exists.
		if !strings.Contains(logs.String(), `"msg":"webhook_operation_started"`) || !strings.Contains(logs.String(), `"operation":"load_webhook_secret"`) || strings.Contains(logs.String(), `"msg":"webhook_decision"`) {
			t.Fatalf("in-flight operation is not observable: %s", logs.String())
		}
		return nil, context.DeadlineExceeded
	}
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "invocation-123"})
	out, err := h.Handle(ctx, signedRequest("opened"))
	if err != nil || out.StatusCode != 503 {
		t.Fatalf("response=%+v err=%v", out, err)
	}
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		if record["lambda_request_id"] != "invocation-123" {
			t.Fatalf("missing invocation correlation: %s", line)
		}
		if record["msg"] == "webhook_operation_completed" && (record["success"] != false || record["duration_ms"] == nil) {
			t.Fatalf("missing operation outcome: %s", line)
		}
		if record["msg"] == "webhook_decision" && record["deadline_exceeded"] != true {
			t.Fatalf("missing timeout diagnosis: %s", line)
		}
	}
}
