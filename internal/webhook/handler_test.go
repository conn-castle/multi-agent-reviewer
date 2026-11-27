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
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

type fakeLifecycle struct {
	maintenance.API
	items    map[string]map[string]types.AttributeValue
	writes   int
	closed   bool
	err      error
	writeErr error
}

func (f *fakeLifecycle) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	key := in.Key["sk"].(*types.AttributeValueMemberS).Value
	if key == maintenance.Control {
		item := map[string]types.AttributeValue{
			"admission_open": &types.AttributeValueMemberBOOL{Value: !f.closed},
			"data":           maintenance.S(`{"binding":{"app_id":9}}`),
		}
		return &dynamodb.GetItemOutput{Item: item}, nil
	}
	return &dynamodb.GetItemOutput{Item: f.items[key]}, nil
}

func (f *fakeLifecycle) TransactWriteItems(_ context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	f.writes++
	if f.writeErr != nil {
		return nil, f.writeErr
	}
	if f.items == nil {
		f.items = map[string]map[string]types.AttributeValue{}
	}
	for _, tx := range in.TransactItems {
		key := tx.Put.Item["sk"].(*types.AttributeValueMemberS).Value
		f.items[key] = tx.Put.Item
	}
	return &dynamodb.TransactWriteItemsOutput{}, nil
}

func testHandler(db *fakeLifecycle) Handler {
	return Handler{
		Lifecycle:      lifecycle.Store{API: db, Table: "lifecycle"},
		Secret:         func(context.Context) ([]byte, error) { return []byte("synthetic-secret"), nil },
		InstallationID: 123, Bucket: "mar-dev-bucket",
	}
}

func signedRequest(action string) events.LambdaFunctionURLRequest {
	body := `{"action":"` + action + `","number":79,"installation":{"id":123},"repository":{"id":42,"full_name":"acme/widget"},"pull_request":{"state":"open","draft":true,"head":{"sha":"stale-payload-head"}}}`
	sig := hmac.New(sha256.New, []byte("synthetic-secret"))
	sig.Write([]byte(body))
	return events.LambdaFunctionURLRequest{Body: body, Headers: map[string]string{
		"x-github-event": "pull_request", "x-github-delivery": "delivery-1", "x-hub-signature-256": "sha256=" + hex.EncodeToString(sig.Sum(nil)),
	}, RequestContext: events.LambdaFunctionURLRequestContext{HTTP: events.LambdaFunctionURLRequestContextHTTPDescription{Method: "POST"}}}
}

func TestInvalidAndUnneededDeliveriesDoNotSaveWork(t *testing.T) {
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
		{"closed", 200, func(r *events.LambdaFunctionURLRequest, _ *Handler) { *r = signedRequest("closed") }},
		{"check-suite", 200, func(r *events.LambdaFunctionURLRequest, _ *Handler) { r.Headers["x-github-event"] = "check_suite" }},
		{"ping", 200, func(r *events.LambdaFunctionURLRequest, _ *Handler) { r.Headers["x-github-event"] = "ping" }},
		{"missing-delivery", 400, func(r *events.LambdaFunctionURLRequest, _ *Handler) { delete(r.Headers, "x-github-delivery") }},
		{"get", 405, func(r *events.LambdaFunctionURLRequest, _ *Handler) { r.RequestContext.HTTP.Method = "GET" }},
		{"secret-unavailable", 503, func(_ *events.LambdaFunctionURLRequest, h *Handler) {
			h.Secret = func(context.Context) ([]byte, error) { return nil, errors.New("unavailable") }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &fakeLifecycle{}
			h := testHandler(db)
			req := signedRequest("synchronize")
			tc.edit(&req, &h)
			out, err := h.Handle(context.Background(), req)
			if err != nil || out.StatusCode != tc.code || db.writes != 0 {
				t.Fatalf("out=%+v err=%v calls=%d", out, err, db.writes)
			}
		})
	}
}

func TestEligibleDeliveryPersistsIntentBeforeWakeAndAcknowledgment(t *testing.T) {
	ctx := t.Context()
	db := &fakeLifecycle{}
	h := testHandler(db)
	wakes := 0
	want := lifecycle.Intent{RepositoryID: 42, Repository: "acme/widget", Pull: 79, InstallationID: 123, Delivery: "delivery-1", Kind: "automatic", Revision: 1}
	h.KickReplay = func(context.Context) error {
		wakes++
		row := db.items["intent/42/79"]
		data, ok := row["data"].(*types.AttributeValueMemberS)
		var saved lifecycle.Intent
		if !ok || json.Unmarshal([]byte(data.Value), &saved) != nil || saved != want {
			t.Fatalf("wake preceded durable acceptance: %+v", row)
		}
		return errors.New("wake unavailable")
	}
	for range 2 {
		out, err := h.Handle(ctx, signedRequest("synchronize"))
		if err != nil || out.StatusCode != 202 {
			t.Fatalf("durable acceptance lost: response=%+v err=%v", out, err)
		}
	}
	if wakes != 2 || db.writes != 1 {
		t.Fatalf("redelivery rewrote intent or failed to wake replay: wakes=%d writes=%d", wakes, db.writes)
	}
}

func TestEachEligibleActionSavesOneIntent(t *testing.T) {
	for _, tc := range []struct {
		name, action string
		encoded      bool
	}{
		{"opened", "opened", false},
		{"synchronize", "synchronize", false},
		{"reopened", "reopened", false},
		{"ready for review", "ready_for_review", false},
		{"base64 body", "opened", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &fakeLifecycle{}
			req := signedRequest(tc.action)
			if tc.encoded {
				req.IsBase64Encoded = true
				req.Body = base64.StdEncoding.EncodeToString([]byte(req.Body))
			}
			out, err := testHandler(db).Handle(t.Context(), req)
			if err != nil || out.StatusCode != 202 || db.writes != 1 {
				t.Fatalf("status=%d writes=%d error=%v", out.StatusCode, db.writes, err)
			}
			row, ok := db.items["intent/42/79"]["data"].(*types.AttributeValueMemberS)
			var intent lifecycle.Intent
			if !ok || json.Unmarshal([]byte(row.Value), &intent) != nil || intent != (lifecycle.Intent{RepositoryID: 42, Repository: "acme/widget", Pull: 79, InstallationID: 123, Delivery: "delivery-1", Kind: "automatic", Revision: 1}) {
				t.Fatalf("saved intent=%+v", intent)
			}
		})
	}
}
