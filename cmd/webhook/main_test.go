package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
	"github.com/conn-castle/multi-agent-reviewer/internal/statusqueue"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
)

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

func environment(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func validEnvironment() map[string]string {
	return map[string]string{
		"MAR_GITHUB_INSTALLATION_ID":   "123",
		"MAR_LIFECYCLE_TABLE":          "lifecycle",
		"MAR_BUCKET":                   "mar-dev-bucket",
		"MAR_WEBHOOK_SECRET_PARAMETER": "/multi-agent-reviewer/webhook-secret",
	}
}

func loaded(context.Context) (aws.Config, error) { return aws.Config{Region: "us-east-1"}, nil }

func TestStartupFailuresLogStableReasonWithoutCauseText(t *testing.T) {
	for _, tc := range []struct {
		reason, errorType string
		env               func(map[string]string)
		load              func(context.Context) (aws.Config, error)
	}{
		{"aws_config_unavailable", "*errors.errorString", func(map[string]string) {}, func(context.Context) (aws.Config, error) {
			return aws.Config{}, errors.New("raw-sdk-text")
		}},
		{"installation_config_invalid", "*strconv.NumError", func(env map[string]string) { env["MAR_GITHUB_INSTALLATION_ID"] = "raw-sdk-text" }, loaded},
		{"installation_config_invalid", "", func(env map[string]string) { env["MAR_GITHUB_INSTALLATION_ID"] = "-1" }, loaded},
		{"lifecycle_table_missing", "", func(env map[string]string) { delete(env, "MAR_LIFECYCLE_TABLE") }, loaded},
	} {
		t.Run(tc.reason+tc.errorType, func(t *testing.T) {
			logs := captureLogs(t)
			env := validEnvironment()
			tc.env(env)
			if _, err := invocation(context.Background(), environment(env), tc.load); err == nil {
				t.Fatal("invalid startup configuration accepted")
			}
			var record map[string]any
			if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
				t.Fatalf("want one JSON record, got %q: %v", logs.String(), err)
			}
			if record["level"] != "ERROR" || record["msg"] != "webhook_startup_failed" || record["reason"] != tc.reason {
				t.Fatalf("record = %v", record)
			}
			if got, _ := record["error_type"].(string); got != tc.errorType {
				t.Fatalf("error_type = %q, want %q", got, tc.errorType)
			}
			if strings.Contains(logs.String(), "raw-sdk-text") {
				t.Fatalf("startup log copied cause text: %s", logs.String())
			}
		})
	}
}

func TestStartupWiresHandlerFromEnvironment(t *testing.T) {
	logs := captureLogs(t)
	handler, err := configure(context.Background(), environment(validEnvironment()), aws.Config{Region: "us-east-1"})
	if err != nil {
		t.Fatal(err)
	}
	if handler.InstallationID != 123 || handler.Bucket != "mar-dev-bucket" || handler.Store == nil || handler.Lifecycle.Table != "lifecycle" || handler.Lifecycle.API == nil || handler.Secret == nil {
		t.Fatalf("handler = %+v", handler)
	}
	if logs.Len() != 0 {
		t.Fatalf("successful startup logged: %s", logs.String())
	}
}

func TestResumeEnqueuesWithFreshIngressIdentityAndRequiresAcknowledgment(t *testing.T) {
	var messages []statusqueue.Envelope
	fail := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-Amz-Target") {
		case "DynamoDB_20120810.TransactWriteItems", "DynamoDB_20120810.GetItem":
			w.Header().Set("Content-Type", "application/x-amz-json-1.0")
			io.WriteString(w, `{}`)
			return
		}
		var input struct{ MessageBody, MessageGroupId, QueueUrl string }
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
		}
		if input.MessageGroupId != statusqueue.Group || input.QueueUrl != "https://sqs.us-east-1.amazonaws.com/123456789012/status.fifo" {
			t.Error("wrong FIFO boundary")
		}
		var e statusqueue.Envelope
		if err := json.Unmarshal([]byte(input.MessageBody), &e); err != nil {
			t.Error(err)
		}
		messages = append(messages, e)
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		if fail {
			w.WriteHeader(400)
			io.WriteString(w, `{"__type":"InvalidAddress","message":"PRIVATE_TRANSPORT_TEXT"}`)
			return
		}
		io.WriteString(w, `{"MessageId":"message-one"}`)
	}))
	defer server.Close()
	values := validEnvironment()
	values["MAR_STATUS_QUEUE_URL"] = "https://sqs.us-east-1.amazonaws.com/123456789012/status.fifo"
	cfg := aws.Config{Region: "us-east-1", Credentials: aws.AnonymousCredentials{}, BaseEndpoint: aws.String(server.URL)}
	handler, err := configure(t.Context(), environment(values), cfg)
	if err != nil {
		t.Fatal(err)
	}
	invoke := maintenance.Wrap(handler.Resume, cfg, values["MAR_LIFECYCLE_TABLE"])
	action, err := json.Marshal(reviewstatus.CheckActionRequest{Delivery: "same-business-delivery"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := lambdacontext.NewContext(t.Context(), &lambdacontext.LambdaContext{AwsRequestID: "resume-test"})
	for range 2 {
		if _, err := invoke.Invoke(ctx, action); err != nil {
			t.Fatal(err)
		}
	}
	if len(messages) != 2 || messages[0].RequestID == messages[1].RequestID || messages[0].Event.CheckAction.Delivery != messages[1].Event.CheckAction.Delivery {
		t.Fatal("transport dedup hides a retried unspent click")
	}
	fail = true
	if _, err := invoke.Invoke(ctx, action); err == nil || strings.Contains(err.Error(), "PRIVATE_TRANSPORT_TEXT") {
		t.Fatalf("enqueue acceptance guessed or SDK text leaked: %v", err)
	}
}

// The production webhook handler writes nothing for a health check, in both
// webhook modes. Deliveries are measured by TestReviewDeliveryLogBudget.
func TestProductionWebhookHealthIsSilent(t *testing.T) {
	for _, bootstrap := range []string{"", "1"} {
		t.Run("bootstrap="+bootstrap, func(t *testing.T) {
			logs := captureLogs(t)
			env := validEnvironment()
			env["MAR_BOOTSTRAP"] = bootstrap
			loads := 0
			handler, err := invocation(context.Background(), environment(env), func(ctx context.Context) (aws.Config, error) {
				loads++
				return loaded(ctx)
			})
			if err != nil {
				t.Fatal(err)
			}
			if (bootstrap == "1" && loads != 0) || (bootstrap == "" && loads != 1) {
				t.Fatalf("AWS config loaded %d times", loads)
			}
			health, _ := json.Marshal(events.LambdaFunctionURLRequest{RawPath: "/health", RequestContext: events.LambdaFunctionURLRequestContext{HTTP: events.LambdaFunctionURLRequestContextHTTPDescription{Method: "GET"}}})
			ctx := lambdacontext.NewContext(t.Context(), &lambdacontext.LambdaContext{AwsRequestID: "health-test"})
			if _, err := handler.Invoke(ctx, health); err != nil {
				t.Fatal(err)
			}
			if logs.Len() != 0 {
				t.Fatalf("health check logged: %s", logs)
			}
		})
	}
}

// A delivery refused during setup has the same decision fields as every other
// webhook_decision, at INFO because the refusal is expected.
func TestSetupIncompleteDecisionHasTheSharedShape(t *testing.T) {
	logs := captureLogs(t)
	env := validEnvironment()
	env["MAR_BOOTSTRAP"] = "1"
	handler, err := invocation(context.Background(), environment(env), loaded)
	if err != nil {
		t.Fatal(err)
	}
	const delivery = "f1e0c42b-d116-11e7-9047-86d1d5f2a408"
	raw, _ := json.Marshal(events.LambdaFunctionURLRequest{RawPath: "/", Headers: map[string]string{"x-github-event": "pull_request", "x-github-delivery": delivery},
		RequestContext: events.LambdaFunctionURLRequestContext{HTTP: events.LambdaFunctionURLRequestContextHTTPDescription{Method: "POST"}}})
	if _, err := handler.Invoke(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
		t.Fatalf("want one record, got %q: %v", logs, err)
	}
	for key, want := range map[string]any{"msg": "webhook_decision", "level": "INFO", "decision": "refused", "reason": "installation_setup_incomplete",
		"response_status": float64(503), "event": "pull_request", "delivery_id": delivery} {
		if record[key] != want {
			t.Fatalf("%s=%v, want %v: %v", key, record[key], want, record)
		}
	}
	if _, ok := record["duration_ms"]; !ok || record["delivery_sha256"] == nil || record["status"] != nil {
		t.Fatalf("decision shape differs from other webhook decisions: %v", record)
	}
}

func TestCommentAuthorizer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SenderID int64 `json:"sender_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		switch req.SenderID {
		case 77:
			io.WriteString(w, `{"allowed":true}`)
		case 99:
			io.WriteString(w, `{"allowed":false}`)
		case 101:
			w.Header().Set("X-Amz-Function-Error", "Unhandled")
			io.WriteString(w, `{"errorMessage":"PRIVATE_ERROR_TEXT"}`)
		case 102:
			io.WriteString(w, `{`)
		default:
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"message":"PRIVATE_IAM_TEXT"}`)
		}
	}))
	defer server.Close()
	values := validEnvironment()
	values["MAR_REVIEW_AUTHORIZER"] = "arn:aws:lambda:us-east-1:123456789012:function:ReviewAuthorizer"
	cfg := aws.Config{Region: "us-east-1", Credentials: aws.AnonymousCredentials{}, BaseEndpoint: aws.String(server.URL)}
	handler, err := configure(t.Context(), environment(values), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if allowed, err := handler.Authorize(t.Context(), 77); err != nil || !allowed {
		t.Fatalf("allow: allowed=%t err=%v", allowed, err)
	}
	if allowed, err := handler.Authorize(t.Context(), 99); err != nil || allowed {
		t.Fatalf("deny: allowed=%t err=%v", allowed, err)
	}
	for _, id := range []int64{101, 102, 103} {
		allowed, err := handler.Authorize(t.Context(), id)
		if err == nil || allowed || strings.Contains(err.Error(), "PRIVATE_") {
			t.Fatalf("sender %d: allowed=%t err=%v", id, allowed, err)
		}
	}
}
