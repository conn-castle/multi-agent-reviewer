package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
)

func TestEveryWebhookExitRecordsOneCorrelatedDecision(t *testing.T) {
	for _, tc := range []struct {
		name, decision string
		mutate         func(*Handler, *events.LambdaFunctionURLRequest, *fakeLifecycle)
	}{
		{"accepted", "accepted", func(*Handler, *events.LambdaFunctionURLRequest, *fakeLifecycle) {}},
		{"method", "rejected", func(_ *Handler, r *events.LambdaFunctionURLRequest, _ *fakeLifecycle) {
			r.RequestContext.HTTP.Method = "GET"
		}},
		{"body_size", "rejected", func(_ *Handler, r *events.LambdaFunctionURLRequest, _ *fakeLifecycle) {
			r.Body = strings.Repeat("x", (2<<20)+1)
		}},
		{"encoding", "rejected", func(_ *Handler, r *events.LambdaFunctionURLRequest, _ *fakeLifecycle) {
			r.Body = "!"
			r.IsBase64Encoded = true
		}},
		{"signature", "rejected", func(_ *Handler, r *events.LambdaFunctionURLRequest, _ *fakeLifecycle) {
			r.Headers["x-hub-signature-256"] = "secret-signature"
		}},
		{"secret", "failed", func(h *Handler, _ *events.LambdaFunctionURLRequest, _ *fakeLifecycle) {
			h.Secret = func(context.Context) ([]byte, error) { return nil, errors.New("secret-error-content") }
		}},
		{"action", "ignored", func(_ *Handler, r *events.LambdaFunctionURLRequest, _ *fakeLifecycle) { *r = signedRequest("edited") }},
		{"event", "ignored", func(_ *Handler, r *events.LambdaFunctionURLRequest, _ *fakeLifecycle) {
			r.Headers["x-github-event"] = "push"
		}},
		{"ping", "ping", func(_ *Handler, r *events.LambdaFunctionURLRequest, _ *fakeLifecycle) {
			r.Headers["x-github-event"] = "ping"
		}},
		{"unsafe delivery ID", "ping", func(_ *Handler, r *events.LambdaFunctionURLRequest, _ *fakeLifecycle) {
			r.Headers["x-github-event"] = "ping"
			r.Headers["x-github-delivery"] = "PRIVATE delivery identity"
		}},
		{"installation", "rejected", func(h *Handler, _ *events.LambdaFunctionURLRequest, _ *fakeLifecycle) { h.InstallationID = 999 }},
		{"durable acceptance", "failed", func(_ *Handler, _ *events.LambdaFunctionURLRequest, s *fakeLifecycle) {
			s.err = errors.New("secret-error-content")
		}},
		{"comment accepted", "accepted", func(_ *Handler, r *events.LambdaFunctionURLRequest, _ *fakeLifecycle) {
			*r = commentRequest(commentPayload)
		}},
		{"comment ignored", "ignored", func(_ *Handler, r *events.LambdaFunctionURLRequest, _ *fakeLifecycle) {
			*r = commentRequest(strings.ReplaceAll(commentPayload, "/mar review", "private discussion text"))
		}},
		{"comment authorizer failed", "failed", func(h *Handler, r *events.LambdaFunctionURLRequest, _ *fakeLifecycle) {
			*r = commentRequest(commentPayload)
			h.Authorize = func(context.Context, int64) (bool, error) { return false, errors.New("secret-error-content") }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			starter := &fakeLifecycle{}
			h := testHandler(starter)
			h.Logger = logctx.New(&logs, "webhook")
			r := signedRequest("opened")
			tc.mutate(&h, &r, starter)
			r.RequestContext.RequestID = "http-request"
			out, err := h.Handle(context.Background(), r)
			if err != nil {
				t.Fatal(err)
			}
			lines := logctxtest.Lines(t, logs.Bytes())
			logctxtest.RequireCommon(t, lines, "webhook")
			var decision map[string]any
			for _, line := range lines {
				switch line["msg"] {
				case "webhook_received":
					t.Fatalf("duplicate webhook receipt: %v", line)
				case "webhook_decision":
					if decision != nil {
						t.Fatalf("duplicate delivery decision: %v", lines)
					}
					decision = line
				}
			}
			deliveryID := r.Headers["x-github-delivery"]
			digest := sha256.Sum256([]byte(deliveryID))
			var wantDeliveryID any = "delivery-1"
			if tc.name == "unsafe delivery ID" {
				wantDeliveryID = nil
			}
			if decision["decision"] != tc.decision || decision["response_status"] != float64(out.StatusCode) ||
				decision["reason"] != out.Body || decision["delivery_id"] != wantDeliveryID || decision["delivery_sha256"] != hex.EncodeToString(digest[:]) ||
				decision["http_request_id"] != "http-request" || decision["event"] != r.Headers["x-github-event"] {
				t.Fatalf("decision=%v response=%+v", decision, out)
			}
			for _, secret := range []string{"synthetic-secret", "secret-signature", "secret-error-content", "PRIVATE delivery identity", "private discussion text", r.Body} {
				if secret != "" && strings.Contains(logs.String(), secret) {
					t.Fatal("log leaked request or secret")
				}
			}

		})
	}
}

func TestWebhookIdentityRejectionsHaveDistinctStableCodes(t *testing.T) {
	for _, tc := range []struct {
		name, code, level string
		mutate            func(*Handler, *events.LambdaFunctionURLRequest)
	}{
		{"installation", "installation_not_configured", "WARN", func(h *Handler, _ *events.LambdaFunctionURLRequest) { h.InstallationID = 999 }},
		{"delivery", "delivery_identity_invalid", "INFO", func(_ *Handler, r *events.LambdaFunctionURLRequest) { delete(r.Headers, "x-github-delivery") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			h := testHandler(&fakeLifecycle{})
			h.Logger = logctx.New(&logs, "webhook")
			r := signedRequest("opened")
			tc.mutate(&h, &r)
			if _, err := h.Handle(context.Background(), r); err != nil {
				t.Fatal(err)
			}
			decision := lastRecord(t, &logs, "webhook_decision")
			if decision["code"] != tc.code || decision["decision"] != "rejected" || decision["level"] != tc.level {
				t.Fatalf("decision = %v", decision)
			}
		})
	}
}

func TestAcceptedWebhookLogsSelectedPhasesAndDecision(t *testing.T) {
	var logs bytes.Buffer
	h := testHandler(&fakeLifecycle{})
	h.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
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
	for _, name := range []string{"load_webhook_secret"} {
		if starts[name] != 1 {
			t.Fatalf("missing %s phase: %v", name, starts)
		}
	}
	if len(completions) != 0 || len(starts) != 1 || !strings.Contains(logs.String(), `"msg":"webhook_decision"`) {
		t.Fatalf("unexpected healthy webhook log: %s", &logs)
	}
}

func TestWebhookLogsOperationBeforeDependencyReturns(t *testing.T) {
	var logs bytes.Buffer
	h := testHandler(&fakeLifecycle{})
	h.Logger = logctx.New(&logs, "webhook")
	h.Secret = func(context.Context) ([]byte, error) {
		// Observe while the dependency is running, before any terminal log exists.
		if !strings.Contains(logs.String(), `"msg":"webhook_operation_started"`) || !strings.Contains(logs.String(), `"operation":"load_webhook_secret"`) || strings.Contains(logs.String(), `"msg":"webhook_decision"`) {
			t.Fatalf("in-flight operation is not observable: %s", logs.String())
		}
		return nil, context.DeadlineExceeded
	}
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "invocation-123"})
	out, err := invokeDelivery(t, ctx, h, signedRequest("opened"))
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

func logRecords(t *testing.T, logs *bytes.Buffer) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("invalid log line %q: %v", line, err)
		}
		records = append(records, record)
	}
	return records
}

func lastRecord(t *testing.T, logs *bytes.Buffer, msg string) map[string]any {
	t.Helper()
	var found map[string]any
	for _, record := range logRecords(t, logs) {
		if record["msg"] == msg {
			found = record
		}
	}
	if found == nil {
		t.Fatalf("no %s record in %s", msg, logs.String())
	}
	return found
}

// productionLogs installs the production logger as the default, as
// cmd/webhook does, so records from shared code are captured too.
func productionLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "webhook"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

func signedBody(body, signature string) events.LambdaFunctionURLRequest {
	return events.LambdaFunctionURLRequest{Body: body, Headers: map[string]string{
		"x-github-event": "pull_request", "x-github-delivery": "delivery-1", "x-hub-signature-256": signature,
	}, RequestContext: events.LambdaFunctionURLRequestContext{HTTP: events.LambdaFunctionURLRequestContextHTTPDescription{Method: "POST"}}}
}

func signature(body string) string {
	sig := hmac.New(sha256.New, []byte("synthetic-secret"))
	sig.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(sig.Sum(nil))
}

// Each rejection keeps its public response but logs a stable code naming the
// check that failed.
func TestRejectionDecisionsNameTheFailedCheck(t *testing.T) {
	event := func(state string, number, repository int) string {
		return fmt.Sprintf(`{"action":"opened","number":%d,"installation":{"id":123},"repository":{"id":%d,"full_name":"acme/widget"},"pull_request":{"state":%q}}`, number, repository, state)
	}
	valid := event("open", 79, 42)
	for _, tc := range []struct {
		name, code, reason, state, level string
		status                           int
		request                          events.LambdaFunctionURLRequest
	}{
		{"missing signature", "signature_missing", "invalid signature", "", "WARN", 401, signedBody(valid, "")},
		{"missing prefix", "signature_prefix_missing", "invalid signature", "", "WARN", 401, signedBody(valid, strings.TrimPrefix(signature(valid), "sha256="))},
		{"not hex", "signature_not_hex", "invalid signature", "", "WARN", 401, signedBody(valid, "sha256=zz")},
		{"mismatch", "signature_mismatch", "invalid signature", "", "WARN", 401, signedBody(valid, signature(valid+" "))},
		{"not open", "pull_request_not_open", "invalid pull request", "merged", "INFO", 400, signedBody(event("merged", 79, 42), signature(event("merged", 79, 42)))},
		{"pull number", "pull_number_invalid", "invalid pull request", "", "INFO", 400, signedBody(event("open", 0, 42), signature(event("open", 0, 42)))},
		{"repository id", "repository_id_invalid", "invalid pull request", "", "INFO", 400, signedBody(event("open", 79, 0), signature(event("open", 79, 0)))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			h := testHandler(&fakeLifecycle{})
			h.Logger = logctx.New(&logs, "webhook")
			out, err := h.Handle(context.Background(), tc.request)
			if err != nil || out.StatusCode != tc.status || out.Body != tc.reason {
				t.Fatalf("response=%+v err=%v", out, err)
			}
			decision := lastRecord(t, &logs, "webhook_decision")
			if decision["level"] != tc.level || decision["decision"] != "rejected" || decision["reason"] != tc.reason || decision["code"] != tc.code {
				t.Fatalf("decision = %v", decision)
			}
			if state, ok := decision["pull_request_state"]; (tc.state != "") != ok || (ok && state != tc.state) {
				t.Fatalf("pull_request_state = %v, want %q", state, tc.state)
			}
		})
	}
}

func TestPreviouslyUnexecutedDeliveryExits(t *testing.T) {
	for _, tc := range []struct {
		name, decision, reason, key string
		status                      int
		value                       any
		mutate                      func(*Handler, *events.LambdaFunctionURLRequest)
	}{
		{"empty secret", "failed", "webhook authentication unavailable; redeliver from GitHub after resolving configuration", "operation", 503, "load_webhook_secret", func(h *Handler, _ *events.LambdaFunctionURLRequest) {
			h.Secret = func(context.Context) ([]byte, error) { return nil, nil }
		}},
		{"invalid JSON", "rejected", "invalid delivery", "authenticated", 400, true, func(_ *Handler, r *events.LambdaFunctionURLRequest) {
			*r = signedBody("{", signature("{"))
		}},
		{"closed state", "ignored", "closed pull request ignored", "action", 200, "opened", func(_ *Handler, r *events.LambdaFunctionURLRequest) {
			body := strings.Replace(r.Body, `"state":"open"`, `"state":"closed"`, 1)
			*r = signedBody(body, signature(body))
		}},
		{"closed state before invalid number", "ignored", "closed pull request ignored", "pull_number", 200, float64(0), func(_ *Handler, r *events.LambdaFunctionURLRequest) {
			body := strings.Replace(r.Body, `"state":"open"`, `"state":"closed"`, 1)
			body = strings.Replace(body, `"number":79`, `"number":0`, 1)
			*r = signedBody(body, signature(body))
		}},
		{"closed action", "ignored", "action ignored", "action", 200, "closed", func(_ *Handler, r *events.LambdaFunctionURLRequest) { *r = signedRequest("closed") }},
		{"invalid repository", "rejected", "invalid repository", "repository_id", 400, float64(42), func(_ *Handler, r *events.LambdaFunctionURLRequest) {
			body := strings.Replace(r.Body, "acme/widget", "bad", 1)
			*r = signedBody(body, signature(body))
		}},
		{"invalid repository before missing delivery", "rejected", "invalid repository", "repository_id", 400, float64(42), func(_ *Handler, r *events.LambdaFunctionURLRequest) {
			body := strings.Replace(r.Body, "acme/widget", "bad", 1)
			*r = signedBody(body, signature(body))
			delete(r.Headers, "x-github-delivery")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := productionLogs(t)
			starter := &fakeLifecycle{}
			h := testHandler(starter)
			resumes := 0
			h.Resume = func(context.Context, reviewstatus.CheckActionRequest) error { resumes++; return nil }
			r := signedRequest("opened")
			tc.mutate(&h, &r)
			out, err := h.Handle(context.Background(), r)
			if err != nil || out.StatusCode != tc.status || out.Body != tc.reason || starter.writes != 0 || resumes != 0 {
				t.Fatalf("response=%+v err=%v intent_writes=%d resumes=%d", out, err, starter.writes, resumes)
			}
			decision := lastRecord(t, logs, "webhook_decision")
			if decision["decision"] != tc.decision || decision["reason"] != tc.reason || decision[tc.key] != tc.value {
				t.Fatalf("decision = %v", decision)
			}
			if tc.name == "empty secret" && (decision["error_code"] != "unavailable" || decision["detail"] != "webhook secret unavailable") {
				t.Fatalf("empty secret lost its authored failure: %v", decision)
			}
		})
	}
}

type webhookServiceError struct{ requestID string }

func (e webhookServiceError) Error() string            { return "service failure" }
func (e webhookServiceError) ServiceRequestID() string { return e.requestID }
func (e webhookServiceError) HTTPStatusCode() int      { return 429 }

func TestDecisionServiceIdentityIsScreened(t *testing.T) {
	for _, id := range []string{"request-1", "unsafe request\n"} {
		t.Run(id, func(t *testing.T) {
			logs := productionLogs(t)
			starter := &fakeLifecycle{}
			h := testHandler(starter)
			h.Secret = func(context.Context) ([]byte, error) {
				return nil, fmt.Errorf("secret loading: %w", webhookServiceError{requestID: id})
			}
			out, err := h.Handle(context.Background(), signedRequest("opened"))
			reason := "webhook authentication unavailable; redeliver from GitHub after resolving configuration"
			if err != nil || out.StatusCode != 503 || out.Body != reason || starter.writes != 0 {
				t.Fatalf("response=%+v err=%v intent_writes=%d", out, err, starter.writes)
			}
			decision := lastRecord(t, logs, "webhook_decision")
			if decision["decision"] != "failed" || decision["reason"] != reason || decision["service_http_status"] != float64(429) || decision["response_status"] != float64(out.StatusCode) {
				t.Fatalf("decision = %v", decision)
			}
			requestID, present := decision["service_request_id"]
			if id == "request-1" {
				if !present || requestID != id {
					t.Fatalf("safe service request ID omitted: %v", decision)
				}
			} else if present || strings.Contains(logs.String(), "unsafe request") {
				t.Fatalf("unsafe service request ID copied: %s", logs.String())
			}
		})
	}
}

func TestDecisionLogsOnlyValidEventSHAs(t *testing.T) {
	for _, tc := range []struct {
		name, head, base   string
		wantHead, wantBase bool
	}{
		{"valid", strings.Repeat("a", 40), strings.Repeat("B", 40), true, true},
		{"invalid head", strings.Repeat("z", 40), strings.Repeat("b", 40), false, true},
		{"short base", strings.Repeat("a", 40), "short", true, false},
		{"both invalid", "short", strings.Repeat("z", 40), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := productionLogs(t)
			starter := &fakeLifecycle{}
			h := testHandler(starter)
			body := fmt.Sprintf(`{"action":"edited","number":79,"installation":{"id":123},"repository":{"id":42,"full_name":"acme/widget"},"pull_request":{"state":"open","head":{"sha":%q},"base":{"sha":%q}}}`, tc.head, tc.base)
			out, err := h.Handle(context.Background(), signedBody(body, signature(body)))
			if err != nil || out.StatusCode != 200 || out.Body != "action ignored" || starter.writes != 0 {
				t.Fatalf("response=%+v err=%v intent_writes=%d", out, err, starter.writes)
			}
			decision := lastRecord(t, logs, "webhook_decision")
			if decision["decision"] != "ignored" || decision["reason"] != "action ignored" {
				t.Fatalf("decision = %v", decision)
			}
			for _, sha := range []struct {
				key, value string
				present    bool
			}{{"event_head", tc.head, tc.wantHead}, {"event_base", tc.base, tc.wantBase}} {
				value, present := decision[sha.key]
				if present != sha.present || (present && value != sha.value) {
					t.Fatalf("%s = %v (present %t), want %q (present %t)", sha.key, value, present, sha.value, sha.present)
				}
			}
		})
	}
}

func TestReviewDeliveryLogBudget(t *testing.T) {
	logs := logbudgettest.Capture(t, "webhook")
	starter := &fakeLifecycle{}
	h := testHandler(starter)
	h.Logger = slog.Default()
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: logbudget.RequestID})
	deliver := func(unit logbudget.Unit, action, decision string, status, starts int) {
		t.Helper()
		logs.Reset()
		req := signedRequest(action)
		req.Headers["x-github-delivery"] = "f1e0c42b-d116-11e7-9047-86d1d5f2a408"
		req.RequestContext.RequestID = logbudget.RequestID
		out, err := invokeDelivery(t, ctx, h, req)
		if err != nil || out.StatusCode != status || starter.writes != starts {
			t.Fatalf("%s: response=%+v err=%v starts=%d", unit, out, err, starter.writes)
		}
		if got := lastRecord(t, logs, "webhook_decision"); got["decision"] != decision {
			t.Fatalf("%s: decision = %v", unit, got)
		}
		logbudgettest.Check(t, unit, logs.Bytes())
	}
	deliver(logbudget.WebhookAccepted, "opened", "accepted", 202, 1)
	deliver(logbudget.WebhookIgnored, "edited", "ignored", 200, 1)
	deliver(logbudget.WebhookAccepted, "opened", "accepted", 202, 1)
}

func TestFailedIntentWriteLogsCorrelatedRejection(t *testing.T) {
	for _, tc := range []struct{ name, code, want string }{
		{"known code", "ThrottlingException", "ThrottlingException"},
		{"unscreened code", "bad code\n<x>", "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := productionLogs(t)
			const message = "private service text"
			db := &fakeLifecycle{writeErr: &smithy.GenericAPIError{Code: tc.code, Message: message}}
			h := testHandler(db)
			h.KickReplay = func(context.Context) error {
				t.Fatal("failed acceptance woke replay")
				return nil
			}
			out, err := h.Handle(t.Context(), signedRequest("opened"))
			if err != nil || out.StatusCode != 503 {
				t.Fatalf("response=%+v err=%v", out, err)
			}
			decision := lastRecord(t, logs, "webhook_decision")
			if decision["decision"] != "failed" || decision["operation"] != "save_waiting_request" ||
				decision["delivery_id"] != "delivery-1" || decision["error_code"] != tc.want ||
				strings.Contains(logs.String(), message) || tc.want == "unavailable" &&
				(strings.Contains(logs.String(), "bad code") || strings.Contains(logs.String(), "<x>")) {
				t.Fatalf("unsafe or incomplete decision: %s", logs)
			}
		})
	}
}

func invokeDelivery(t *testing.T, ctx context.Context, h Handler, request events.LambdaFunctionURLRequest) (events.LambdaFunctionURLResponse, error) {
	t.Helper()
	raw, err := logctxtest.Invoke(t, ctx, logctx.Lambda(h.Handle), request)
	var out events.LambdaFunctionURLResponse
	if err != nil {
		return out, err
	}
	err = json.Unmarshal(raw, &out)
	return out, err
}
