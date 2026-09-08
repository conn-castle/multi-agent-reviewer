package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
)

type fakeStarter struct {
	calls []*sfn.StartExecutionInput
	err   error
}

func (f *fakeStarter) StartExecution(_ context.Context, in *sfn.StartExecutionInput, _ ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
	f.calls = append(f.calls, in)
	return &sfn.StartExecutionOutput{}, f.err
}

func signedRequest(action string) events.LambdaFunctionURLRequest {
	body := `{"action":"` + action + `","number":79,"installation":{"id":123},"repository":{"full_name":"acme/widget"},"pull_request":{"state":"open","draft":true,"head":{"sha":"stale-payload-head"}}}`
	sig := hmac.New(sha256.New, []byte("synthetic-secret"))
	sig.Write([]byte(body))
	return events.LambdaFunctionURLRequest{Body: body, Headers: map[string]string{
		"x-github-event": "pull_request", "x-github-delivery": "delivery-1", "x-hub-signature-256": "sha256=" + hex.EncodeToString(sig.Sum(nil)),
	}, RequestContext: events.LambdaFunctionURLRequestContext{HTTP: events.LambdaFunctionURLRequestContextHTTPDescription{Method: "POST"}}}
}
func testHandler(f *fakeStarter) Handler {
	return Handler{SFN: f, Secret: func(context.Context) ([]byte, error) { return []byte("synthetic-secret"), nil }, InstallationID: 123, Machine: "arn:review", Bucket: "mar-dev-bucket"}
}

func TestEligibleDeliveryStartsAllProvidersWithoutPayloadHead(t *testing.T) {
	for _, action := range []string{"opened", "reopened", "synchronize", "ready_for_review"} {
		t.Run(action, func(t *testing.T) {
			f := &fakeStarter{}
			h := testHandler(f)
			req := signedRequest(action)
			req.Body = base64.StdEncoding.EncodeToString([]byte(req.Body))
			req.IsBase64Encoded = true
			out, err := h.Handle(context.Background(), req)
			if err != nil || out.StatusCode != 202 || len(f.calls) != 1 {
				t.Fatalf("out=%+v err=%v calls=%d", out, err, len(f.calls))
			}
			var input hosted.ExecutionInput
			if err := json.Unmarshal([]byte(*f.calls[0].Input), &input); err != nil {
				t.Fatal(err)
			}
			if input.Repository != "acme/widget" || input.PullNumber != 79 || len(input.Providers) != 4 {
				t.Fatalf("input=%+v", input)
			}
			var raw map[string]any
			json.Unmarshal([]byte(*f.calls[0].Input), &raw)
			if _, ok := raw["head"]; ok {
				t.Fatal("webhook head was pinned before preparation")
			}
		})
	}
}

func TestInvalidAndUnneededDeliveriesDoNotStartWork(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		edit func(*events.LambdaFunctionURLRequest, *Handler)
	}{
		{"tampered", 401, func(r *events.LambdaFunctionURLRequest, _ *Handler) { r.Body += " " }},
		{"missing-signature", 401, func(r *events.LambdaFunctionURLRequest, _ *Handler) { delete(r.Headers, "x-hub-signature-256") }},
		{"wrong-installation", 403, func(_ *events.LambdaFunctionURLRequest, h *Handler) { h.InstallationID = 321 }},
		{"unconfigured-installation", 403, func(_ *events.LambdaFunctionURLRequest, h *Handler) { h.InstallationID = 0 }},
		{"ignored-action", 200, func(r *events.LambdaFunctionURLRequest, _ *Handler) { *r = signedRequest("edited") }},
		{"ping", 200, func(r *events.LambdaFunctionURLRequest, _ *Handler) { r.Headers["x-github-event"] = "ping" }},
		{"missing-delivery", 400, func(r *events.LambdaFunctionURLRequest, _ *Handler) { delete(r.Headers, "x-github-delivery") }},
		{"get", 405, func(r *events.LambdaFunctionURLRequest, _ *Handler) { r.RequestContext.HTTP.Method = "GET" }},
		{"secret-unavailable", 503, func(_ *events.LambdaFunctionURLRequest, h *Handler) {
			h.Secret = func(context.Context) ([]byte, error) { return nil, errors.New("unavailable") }
		}},
		{"missing-machine", 503, func(_ *events.LambdaFunctionURLRequest, h *Handler) { h.Machine = "" }},
		{"missing-bucket", 503, func(_ *events.LambdaFunctionURLRequest, h *Handler) { h.Bucket = "" }},
		{"invalid-bucket", 503, func(_ *events.LambdaFunctionURLRequest, h *Handler) { h.Bucket = "AB" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeStarter{}
			h := testHandler(f)
			req := signedRequest("synchronize")
			tc.edit(&req, &h)
			out, err := h.Handle(context.Background(), req)
			if err != nil || out.StatusCode != tc.code || len(f.calls) != 0 {
				t.Fatalf("out=%+v err=%v calls=%d", out, err, len(f.calls))
			}
		})
	}
}

func TestDeliveryRedeliveryAndStartFailure(t *testing.T) {
	f := &fakeStarter{}
	h := testHandler(f)
	req := signedRequest("synchronize")
	_, _ = h.Handle(context.Background(), req)
	f.err = &types.ExecutionAlreadyExists{}
	out, _ := h.Handle(context.Background(), req)
	if out.StatusCode != 200 || *f.calls[0].Name != *f.calls[1].Name {
		t.Fatal("delivery identity was not reused")
	}
	f.err = errors.New("unavailable")
	out, _ = h.Handle(context.Background(), req)
	if out.StatusCode != 503 {
		t.Fatal("start failure was hidden")
	}
}
