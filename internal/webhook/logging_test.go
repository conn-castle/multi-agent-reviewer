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
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
)

func TestEveryWebhookExitRecordsOneCorrelatedDecision(t *testing.T) {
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
		{"unsafe delivery ID", "ping", func(_ *Handler, r *events.LambdaFunctionURLRequest, _ *fakeStarter) {
			r.Headers["x-github-event"] = "ping"
			r.Headers["x-github-delivery"] = "PRIVATE delivery identity"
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
			for _, secret := range []string{"synthetic-secret", "secret-signature", "secret-error-content", "PRIVATE delivery identity", r.Body} {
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
			h := testHandler(&fakeStarter{})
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
	h := testHandler(&fakeStarter{})
	h.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	h.Settings = settingsStore{doc: reviewsettings.Empty()}
	h.Store = &recordingStore{objects: map[string][]byte{}}
	h.Deployment = testDeployment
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
	for _, name := range []string{"load_webhook_secret", "store_execution_input", "start_workflow"} {
		if starts[name] != 1 {
			t.Fatalf("missing %s phase: %v", name, starts)
		}
	}
	if len(completions) != 0 || len(starts) != 3 || !strings.Contains(logs.String(), `"msg":"webhook_decision"`) {
		t.Fatalf("unexpected healthy webhook log: %s", &logs)
	}
}

func TestWebhookLogsOperationBeforeDependencyReturns(t *testing.T) {
	var logs bytes.Buffer
	h := testHandler(&fakeStarter{})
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

// Storage outages must ask for a redelivery; inputs MAR rejected must not,
// and both must name the specific failed check in the structured logs.
func TestInputFailuresNameTheCauseAndDistinguishStorageFromRejection(t *testing.T) {
	id := sha256.Sum256([]byte("delivery-1"))
	runID := hex.EncodeToString(id[:])[:16]
	storedKey, err := artifacts.RunKey(runID, cloudstage.StoredInputPath)
	if err != nil {
		t.Fatal(err)
	}
	denied := func(operation string) error {
		return artifacts.ServiceFailure(context.Background(), "S3", operation, storedKey, &smithy.GenericAPIError{Code: "AccessDenied", Message: "raw-service-text"})
	}
	for _, tc := range []struct {
		name, operation, detail, body string
		status                        int
		mutate                        func(*Handler, *recordingStore)
	}{
		{"reuse storage denied", "reuse_execution_input", "existing execution input could not be checked", "stored review input unavailable; redeliver from GitHub after resolving storage access", 503, func(_ *Handler, s *recordingStore) {
			s.existsErr = denied("ListObjectsV2")
		}},
		{"reuse origin mismatch", "reuse_execution_input", "existing execution input does not match this delivery", "stored review input rejected; see the webhook decision detail", 500, func(_ *Handler, s *recordingStore) {
			body, err := json.Marshal(hosted.ExecutionInput{Automatic: true, RunID: runID, Repository: "another/repo", PullNumber: 79, Bucket: "mar-dev-bucket"})
			if err != nil {
				t.Fatal(err)
			}
			s.objects[storedKey] = body
		}},
		{"store storage denied", "store_execution_input", "execution input could not be stored", "review input could not be stored; redeliver from GitHub after resolving storage access", 503, func(_ *Handler, s *recordingStore) {
			s.putErrFor = map[string]error{storedKey: denied("PutObject")}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			starter := &fakeStarter{}
			h := testHandler(starter)
			h.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			store := &recordingStore{objects: map[string][]byte{}}
			h.Store = store
			h.Deployment = testDeployment
			tc.mutate(&h, store)
			out, err := h.Handle(context.Background(), signedRequest("synchronize"))
			if err != nil || out.StatusCode != tc.status || out.Body != tc.body || len(starter.calls) != 0 {
				t.Fatalf("response=%+v starts=%d err=%v", out, len(starter.calls), err)
			}
			var completion, decision map[string]any
			for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
				var record map[string]any
				if err := json.Unmarshal([]byte(line), &record); err != nil {
					t.Fatal(err)
				}
				if record["msg"] == "webhook_operation_completed" && record["operation"] == tc.operation {
					completion = record
				}
				if record["msg"] == "webhook_decision" {
					decision = record
				}
			}
			if completion != nil {
				t.Fatalf("operation completion = %v", completion)
			}
			if decision == nil || decision["level"] != "ERROR" || decision["decision"] != "failed" || decision["operation"] != tc.operation || decision["detail"] != tc.detail || decision["reason"] != tc.body {
				t.Fatalf("decision = %v", decision)
			}
			if _, storage := decision["service_failure"]; storage != (tc.status == 503) {
				t.Fatalf("service_failure presence wrong: %v", decision)
			}
			if strings.Contains(logs.String(), "raw-service-text") {
				t.Fatalf("log copied service text: %s", logs.String())
			}
		})
	}
}

// Settings enabling more reviewers than the limit are the owner's invalid
// configuration: the delivery is refused with an actionable 422 before any
// deployment snapshot or input is stored and no workflow starts, and the
// decision is an ERROR naming a distinct code and the MAR-authored detail.
// A delivery input stored before the limit existed is refused the same way.
func TestRosterOverTheLimitIsRefusedBeforeAnyWork(t *testing.T) {
	overLimit := func() reviewsettings.Document {
		d := reviewsettings.Empty()
		d.Defaults.Instances = []reviewsettings.Instance{}
		for i := 0; i <= reviewsettings.MaxEnabledReviewers; i++ {
			d.Defaults.Instances = append(d.Defaults.Instances, reviewsettings.Instance{ID: fmt.Sprintf("grok-%02d", i), Label: "Grok", Provider: "grok", Reviewer: reviewsettings.Reviewer{Enabled: true, Selection: reviewsettings.Selection{Model: "grok-4.6", Reasoning: "low"}}})
		}
		return d
	}
	id := sha256.Sum256([]byte("delivery-1"))
	runID := hex.EncodeToString(id[:])[:16]
	storedKey, err := artifacts.RunKey(runID, cloudstage.StoredInputPath)
	if err != nil {
		t.Fatal(err)
	}
	const detail = "11 reviewers are enabled, but at most 10 reviewers can be enabled per repository; disable or remove reviewers in review settings"
	// Refused settings are resolved again on a redelivery; a stored input is
	// immutable and keyed by the delivery, so only a new delivery can succeed.
	for _, tc := range []struct {
		name, operation, body string
		mutate                func(*Handler, *recordingStore)
	}{
		{"stored settings", "resolve_settings", "review settings enable more than 10 reviewers for this repository; disable or remove reviewers in review settings, then redeliver from GitHub", func(h *Handler, _ *recordingStore) {
			h.Settings = settingsStore{doc: overLimit()}
		}},
		{"stored delivery input", "reuse_execution_input", "this delivery's stored review input enables more than 10 reviewers and is refused on every redelivery; disable or remove reviewers in review settings, then trigger a new delivery by pushing a commit or reopening the pull request", func(h *Handler, s *recordingStore) {
			snapshot, err := overLimit().Resolve(42)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(hosted.ExecutionInput{Automatic: true, RunID: runID, Repository: "acme/widget", PullNumber: 79, Bucket: "mar-dev-bucket", Settings: &snapshot})
			if err != nil {
				t.Fatal(err)
			}
			s.objects[storedKey] = raw
			h.Settings = settingsStore{doc: reviewsettings.Empty()}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			starter := &fakeStarter{}
			h := testHandler(starter)
			h.Logger = logctx.New(&logs, "webhook")
			store := &recordingStore{objects: map[string][]byte{}}
			h.Store = store
			h.Deployment = testDeployment
			tc.mutate(&h, store)
			out, err := h.Handle(context.Background(), signedRequest("synchronize"))
			if err != nil || out.StatusCode != 422 || out.Body != tc.body || len(starter.calls) != 0 || store.puts != 0 {
				t.Fatalf("response=%+v starts=%d puts=%d err=%v", out, len(starter.calls), store.puts, err)
			}
			decision := lastRecord(t, &logs, "webhook_decision")
			if decision["level"] != "ERROR" || decision["decision"] != "rejected" || decision["response_status"] != float64(422) || decision["reason"] != tc.body ||
				decision["code"] != "too_many_reviewers" || decision["operation"] != tc.operation || decision["detail"] != detail ||
				decision["max_enabled_reviewers"] != float64(reviewsettings.MaxEnabledReviewers) || decision["run_id"] != runID {
				t.Fatalf("decision = %v", decision)
			}
			if tc.operation == "resolve_settings" && decision["enabled_reviewers"] != float64(reviewsettings.MaxEnabledReviewers+1) {
				t.Fatalf("decision lacks the enabled count: %v", decision)
			}
		})
	}
}

func TestInvalidSettingsDecisionNamesTheRejectedField(t *testing.T) {
	var logs bytes.Buffer
	h := testHandler(&fakeStarter{})
	h.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	d := reviewsettings.Empty()
	d.Defaults.Normalization.Model = ""
	h.Settings = settingsStore{doc: d}
	out, err := h.Handle(context.Background(), signedRequest("synchronize"))
	if err != nil || out.StatusCode != 503 {
		t.Fatalf("response=%+v err=%v", out, err)
	}
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	var decision map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &decision); err != nil {
		t.Fatal(err)
	}
	if decision["msg"] != "webhook_decision" || decision["operation"] != "resolve_settings" || decision["detail"] != "normalization: model must be a provider model ID (1–128 characters, no spaces)" {
		t.Fatalf("decision = %v", decision)
	}
}

// logRecords decodes every JSON record in logs.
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

type failingDynamo struct{ err error }

func (f failingDynamo) GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return nil, f.err
}

func (f failingDynamo) PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	return nil, f.err
}

// A service_failure logged by shared storage code must join to the delivery
// and run that caused it, not only the final webhook_decision.
func TestServiceFailureRecordsCarryDeliveryCorrelation(t *testing.T) {
	logs := productionLogs(t)
	h := testHandler(&fakeStarter{})
	h.Settings = reviewsettings.DynamoStore{API: failingDynamo{err: &smithy.GenericAPIError{Code: "ThrottlingException", Message: "raw-service-text"}}, Table: "mar-auth"}
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "invocation-9"})
	request := signedRequest("synchronize")
	request.RequestContext.RequestID = "url-request-1"
	out, err := invokeDelivery(t, ctx, h, request)
	if err != nil || out.StatusCode != 503 {
		t.Fatalf("response=%+v err=%v", out, err)
	}
	id := sha256.Sum256([]byte("delivery-1"))
	runID := hex.EncodeToString(id[:])[:16]
	record := lastRecord(t, logs, "service_failure")
	want := map[string]any{"level": "ERROR", "aws_service": "DynamoDB", "aws_operation": "GetItem", "error_code": "ThrottlingException",
		"http_request_id": "url-request-1", "lambda_request_id": "invocation-9", "delivery_id": "delivery-1", "run_id": runID, "execution_name": fmt.Sprintf("github-%x", id[:])}
	for key, value := range want {
		if record[key] != value {
			t.Fatalf("service_failure %s = %v, want %v: %v", key, record[key], value, record)
		}
	}
	if record["delivery_sha256"] == nil {
		t.Fatalf("service_failure lacks delivery digest: %v", record)
	}
	if strings.Contains(logs.String(), "raw-service-text") {
		t.Fatal("log copied service text")
	}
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
			h := testHandler(&fakeStarter{})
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

func TestMisconfigurationDecisionNamesTheSetting(t *testing.T) {
	for _, tc := range []struct {
		name, detail string
		mutate       func(*Handler)
	}{
		{"state machine", "state machine ARN is not configured", func(h *Handler) { h.Machine = "" }},
		{"bucket", "artifact bucket name is invalid", func(h *Handler) { h.Bucket = "Bad_Bucket" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			starter := &fakeStarter{}
			h := testHandler(starter)
			h.Logger = logctx.New(&logs, "webhook")
			tc.mutate(&h)
			out, err := h.Handle(context.Background(), signedRequest("synchronize"))
			if err != nil || out.StatusCode != 503 || len(starter.calls) != 0 {
				t.Fatalf("response=%+v starts=%d err=%v", out, len(starter.calls), err)
			}
			decision := lastRecord(t, &logs, "webhook_decision")
			if decision["level"] != "ERROR" || decision["operation"] != "validate_configuration" || decision["detail"] != tc.detail {
				t.Fatalf("decision = %v", decision)
			}
		})
	}
}

// Instance settings whose repository override passes the generic selection
// check but not the provider check are rejected when the input is created.
func TestInvalidStoredReviewerSelectionIsRefusedBeforeInputCreation(t *testing.T) {
	var logs bytes.Buffer
	starter := &fakeStarter{}
	h := testHandler(starter)
	h.Logger = logctx.New(&logs, "webhook")
	d := reviewsettings.Empty()

	d.Defaults.Instances = []reviewsettings.Instance{{ID: "claude", Label: "Claude", Provider: "claude", Reviewer: reviewsettings.Reviewer{Enabled: true, Selection: reviewsettings.Selection{Model: "claude-opus", Reasoning: "high"}}}}
	d.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", Instances: customReviewerBlock(map[string]reviewsettings.Reviewer{"claude": {Enabled: true, Selection: reviewsettings.Selection{Model: "claude-opus", Reasoning: "minimal"}}})}
	h.Settings = settingsStore{doc: d}
	out, err := h.Handle(context.Background(), signedRequest("synchronize"))
	if err != nil || out.StatusCode != 503 || len(starter.calls) != 0 {
		t.Fatalf("response=%+v starts=%d err=%v", out, len(starter.calls), err)
	}
	decision := lastRecord(t, &logs, "webhook_decision")
	if decision["level"] != "ERROR" || decision["operation"] != "resolve_settings" || decision["detail"] != "reviewer claude: Claude review reasoning must be low, medium, high, xhigh, or max" {
		t.Fatalf("decision = %v", decision)
	}
}

func TestDecisionCountsEnabledReviewerInstances(t *testing.T) {
	var logs bytes.Buffer
	starter := &fakeStarter{}
	h := testHandler(starter)
	h.Logger = logctx.New(&logs, "webhook")
	h.Store = &recordingStore{objects: map[string][]byte{}}
	h.Deployment = testDeployment
	d := reviewsettings.Empty()
	d.Defaults.Instances = []reviewsettings.Instance{}
	for _, id := range []string{"grok-a", "grok-b"} {
		d.Defaults.Instances = append(d.Defaults.Instances, reviewsettings.Instance{ID: id, Label: id, Provider: "grok", Reviewer: reviewsettings.Reviewer{Enabled: true, Selection: reviewsettings.Selection{Model: "grok-4.6", Reasoning: "low"}}})
	}
	d.Defaults.Instances = append(d.Defaults.Instances, reviewsettings.Instance{ID: "claude-off", Label: "off", Provider: "claude", Reviewer: reviewsettings.Reviewer{Selection: reviewsettings.Selection{Model: "claude-opus", Reasoning: "high"}}})
	h.Settings = settingsStore{doc: d}
	out, err := h.Handle(context.Background(), signedRequest("synchronize"))
	if err != nil || out.StatusCode != 202 || len(starter.calls) != 1 {
		t.Fatalf("response=%+v starts=%d err=%v", out, len(starter.calls), err)
	}
	decision := lastRecord(t, &logs, "webhook_decision")
	if decision["enabled_reviewers"] != float64(2) || decision["enabled_providers"] != float64(1) {
		t.Fatalf("decision = %v", decision)
	}
}

// A service error code is copied only when it passes the service token screen.
func TestUnscreenedServiceErrorCodeIsNotLogged(t *testing.T) {
	var logs bytes.Buffer
	starter := &fakeStarter{err: &smithy.GenericAPIError{Code: "bad code\n<x>", Message: "raw-service-text"}}
	h := testHandler(starter)
	t.Setenv("MAR_LOG_LEVEL", "DEBUG")
	old := slog.Default()
	logctx.Start(&logs, "webhook")
	t.Cleanup(func() { slog.SetDefault(old) })
	h.Logger = slog.Default()
	out, err := h.Handle(context.Background(), signedRequest("synchronize"))
	if err != nil || out.StatusCode != 503 {
		t.Fatalf("response=%+v err=%v", out, err)
	}
	completion := lastRecord(t, &logs, "webhook_operation_completed")
	decision := lastRecord(t, &logs, "webhook_decision")
	if completion["operation"] != "start_workflow" || completion["error_code"] != "unavailable" || decision["error_code"] != "unavailable" {
		t.Fatalf("completion=%v decision=%v", completion, decision)
	}
	if strings.Contains(logs.String(), "bad code") || strings.Contains(logs.String(), "raw-service-text") {
		t.Fatalf("log copied unscreened service text: %s", logs.String())
	}
	starter.err = &smithy.GenericAPIError{Code: "ServiceQuotaExceededException"}
	logs.Reset()
	if _, err := h.Handle(context.Background(), signedRequest("synchronize")); err != nil {
		t.Fatal(err)
	}
	if decision := lastRecord(t, &logs, "webhook_decision"); decision["error_code"] != "ServiceQuotaExceededException" {
		t.Fatalf("screened code dropped: %v", decision)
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
			starter := &fakeStarter{}
			h := testHandler(starter)
			store := &recordingStore{objects: map[string][]byte{}}
			h.Store, h.Deployment = store, testDeployment
			resumes := 0
			h.Resume = func(context.Context, reviewstatus.CheckActionRequest) error { resumes++; return nil }
			r := signedRequest("opened")
			tc.mutate(&h, &r)
			out, err := h.Handle(context.Background(), r)
			if err != nil || out.StatusCode != tc.status || out.Body != tc.reason || len(starter.calls) != 0 || store.puts != 0 || len(store.objects) != 0 || resumes != 0 {
				t.Fatalf("response=%+v err=%v starts=%d puts=%d objects=%d resumes=%d", out, err, len(starter.calls), store.puts, len(store.objects), resumes)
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
			starter := &fakeStarter{}
			h := testHandler(starter)
			store := &recordingStore{objects: map[string][]byte{}}
			h.Store, h.Deployment = store, testDeployment
			h.Secret = func(context.Context) ([]byte, error) {
				return nil, fmt.Errorf("secret loading: %w", webhookServiceError{requestID: id})
			}
			out, err := h.Handle(context.Background(), signedRequest("opened"))
			reason := "webhook authentication unavailable; redeliver from GitHub after resolving configuration"
			if err != nil || out.StatusCode != 503 || out.Body != reason || len(starter.calls) != 0 || store.puts != 0 || len(store.objects) != 0 {
				t.Fatalf("response=%+v err=%v starts=%d puts=%d objects=%d", out, err, len(starter.calls), store.puts, len(store.objects))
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
			starter := &fakeStarter{}
			h := testHandler(starter)
			store := &recordingStore{objects: map[string][]byte{}}
			h.Store, h.Deployment = store, testDeployment
			body := fmt.Sprintf(`{"action":"edited","number":79,"installation":{"id":123},"repository":{"id":42,"full_name":"acme/widget"},"pull_request":{"state":"open","head":{"sha":%q},"base":{"sha":%q}}}`, tc.head, tc.base)
			out, err := h.Handle(context.Background(), signedBody(body, signature(body)))
			if err != nil || out.StatusCode != 200 || out.Body != "action ignored" || len(starter.calls) != 0 || store.puts != 0 || len(store.objects) != 0 {
				t.Fatalf("response=%+v err=%v starts=%d puts=%d objects=%d", out, err, len(starter.calls), store.puts, len(store.objects))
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

type arnStarter struct {
	*fakeStarter
	arn string
}

func (s arnStarter) StartExecution(ctx context.Context, in *sfn.StartExecutionInput, opts ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
	out, err := s.fakeStarter.StartExecution(ctx, in, opts...)
	out.ExecutionArn = &s.arn
	return out, err
}

func TestDecisionLogsExecutionARNIncludingRedelivery(t *testing.T) {
	for _, tc := range []struct {
		name, decision, reason string
		status                 int
		err                    error
	}{
		{"accepted", "accepted", "review trigger accepted", 202, nil},
		{"already accepted", "already_accepted", "delivery already accepted", 200, &types.ExecutionAlreadyExists{}},
		{"failed", "failed", "workflow could not be started; redeliver from GitHub", 503, errors.New("start failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := productionLogs(t)
			starter := &fakeStarter{err: tc.err}
			h := testHandler(starter)
			h.SFN = arnStarter{fakeStarter: starter, arn: "arn:execution"}
			out, err := h.Handle(context.Background(), signedRequest("opened"))
			if err != nil || out.StatusCode != tc.status || out.Body != tc.reason || len(starter.calls) != 1 {
				t.Fatalf("response=%+v err=%v starts=%d", out, err, len(starter.calls))
			}
			decision := lastRecord(t, logs, "webhook_decision")
			if decision["decision"] != tc.decision || decision["reason"] != tc.reason || decision["execution_arn"] != "arn:execution" {
				t.Fatalf("decision = %v", decision)
			}
			if strings.Contains(logs.String(), `"msg":"webhook_operation_completed"`) {
				t.Fatalf("default stream repeated the decision: %s", logs)
			}
		})
	}
}

func TestStoreRejectionIsNotAcknowledged(t *testing.T) {
	logs := productionLogs(t)
	starter := &fakeStarter{}
	h := testHandler(starter)
	id := sha256.Sum256([]byte("delivery-1"))
	key := "runs/" + hex.EncodeToString(id[:])[:16] + "/" + cloudstage.StoredInputPath
	store := &recordingStore{objects: map[string][]byte{}, putErrFor: map[string]error{key: failure.New("input rejected")}}
	h.Store, h.Deployment = store, testDeployment
	out, err := h.Handle(context.Background(), signedRequest("opened"))
	reason := "review input rejected; see the webhook decision detail"
	if err != nil || out.StatusCode != 500 || out.Body != reason || len(starter.calls) != 0 || store.puts != 2 || len(store.objects) != 1 || store.objects[key] != nil {
		t.Fatalf("response=%+v err=%v starts=%d puts=%d objects=%d", out, err, len(starter.calls), store.puts, len(store.objects))
	}
	decision := lastRecord(t, logs, "webhook_decision")
	if decision["decision"] != "failed" || decision["reason"] != reason || decision["operation"] != "store_execution_input" || decision["error_code"] != "unavailable" || decision["detail"] != "execution input could not be stored" {
		t.Fatalf("decision = %v", decision)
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

func TestReviewDeliveryLogBudget(t *testing.T) {
	logs := logbudgettest.Capture(t, "webhook")
	starter := &fakeStarter{}
	h := testHandler(starter)
	h.SFN = arnStarter{fakeStarter: starter, arn: "arn:aws:states:us-east-1:123456789012:execution:ReviewMachine49B6703C-j2EExb6HMc0p:abcdefghijklmnop"}
	h.Logger = slog.Default()
	h.Settings = settingsStore{doc: reviewsettings.Empty()}
	store := &recordingStore{objects: map[string][]byte{}}
	h.Store, h.Deployment = store, testDeployment
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: logbudget.RequestID})
	deliver := func(unit logbudget.Unit, action, decision string, status, starts int) {
		t.Helper()
		logs.Reset()
		req := signedRequest(action)
		req.Headers["x-github-delivery"] = "f1e0c42b-d116-11e7-9047-86d1d5f2a408"
		req.RequestContext.RequestID = logbudget.RequestID
		out, err := invokeDelivery(t, ctx, h, req)
		if err != nil || out.StatusCode != status || len(starter.calls) != starts {
			t.Fatalf("%s: response=%+v err=%v starts=%d", unit, out, err, len(starter.calls))
		}
		if got := lastRecord(t, logs, "webhook_decision"); got["decision"] != decision {
			t.Fatalf("%s: decision = %v", unit, got)
		}
		logbudgettest.Check(t, unit, logs.Bytes())
	}
	deliver(logbudget.WebhookAccepted, "opened", "accepted", 202, 1)
	if len(store.objects) != 2 {
		t.Fatalf("accepted request retained %d objects", len(store.objects))
	}
	deliver(logbudget.WebhookIgnored, "edited", "ignored", 200, 1)
	starter.err = &types.ExecutionAlreadyExists{}
	deliver(logbudget.WebhookReplay, "opened", "already_accepted", 200, 2)
	if *starter.calls[0].Name != *starter.calls[1].Name || *starter.calls[0].Input != *starter.calls[1].Input {
		t.Fatal("redelivery changed the original execution")
	}
}
