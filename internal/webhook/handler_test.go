package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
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
		Authorize:      func(_ context.Context, id int64) (bool, error) { return id == 77, nil },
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

const commentPayload = `{
	"action":"created", "installation":{"id":123}, "repository":{"id":42,"full_name":"acme/widget"},
	"issue":{"number":79,"state":"open","pull_request":{}},
	"comment":{"id":9001,"body":"/mar review","user":{"id":77,"type":"User"}},
	"sender":{"id":77,"type":"User"}
}`

func commentRequest(body string) events.LambdaFunctionURLRequest {
	req := signedBody(body, signature(body))
	req.Headers["x-github-event"] = "issue_comment"
	return req
}

func TestIssueCommentFiltering(t *testing.T) {
	for _, tc := range []struct {
		from, to string
		status   int
	}{
		{"/mar review", `\r\n /MAR\t Review \n`, 202},
		{"/mar review", "Please run /mar review", 200},
		{"/mar review", "/mar review please", 200},
		{"/mar review", `/mar\nreview`, 200},
		{"created", "edited", 200},
		{`"pull_request":{}`, `"pull_request":null`, 200},
		{"open", "closed", 200},
		{"123", "321", 403},
		{"9001", "0", 400},
		{`"user":{"id":77`, `"user":{"id":88`, 400},
		{"User", "Bot", 200},
	} {
		t.Run(tc.from+" to "+tc.to, func(t *testing.T) {
			db := &fakeLifecycle{}
			h := testHandler(db)
			h.Authorize = func(context.Context, int64) (bool, error) {
				if tc.status != 202 {
					t.Error("unexpected authorization lookup")
				}
				return true, nil
			}
			body := strings.ReplaceAll(commentPayload, tc.from, tc.to)
			out, err := h.Handle(t.Context(), commentRequest(body))
			if err != nil || out.StatusCode != tc.status || db.writes != 0 && tc.status != 202 {
				t.Fatalf("status=%d writes=%d err=%v", out.StatusCode, db.writes, err)
			}
		})
	}
}

func TestIssueCommentSavesOneManualReviewPerComment(t *testing.T) {
	db := &fakeLifecycle{}
	h := testHandler(db)
	wakes := 0
	h.KickReplay = func(context.Context) error { wakes++; return nil }
	deliver := func(body, delivery string, status, writes int) {
		t.Helper()
		req := commentRequest(body)
		req.Headers["x-github-delivery"] = delivery
		out, err := h.Handle(t.Context(), req)
		if err != nil || out.StatusCode != status || db.writes != writes {
			t.Fatalf("%s: status=%d writes=%d err=%v", delivery, out.StatusCode, db.writes, err)
		}
	}
	deliver(commentPayload, "first", 202, 1)
	var saved lifecycle.Intent
	row, ok := db.items["intent/42/79"]["data"].(*types.AttributeValueMemberS)
	if !ok || json.Unmarshal([]byte(row.Value), &saved) != nil || wakes != 1 ||
		saved.Kind != "manual" || saved.SenderID != 77 || saved.InstallationID != 123 || saved.Repository != "acme/widget" {
		t.Fatalf("saved intent=%+v wakes=%d", saved, wakes)
	}
	for key, item := range db.items {
		if strings.HasPrefix(key, "delivery/") && item["expires"] != nil {
			t.Fatal("comment receipt must not expire")
		}
	}

	// An unauthorized command cannot replace pending work.
	other := strings.ReplaceAll(commentPayload, "9001", "9002")
	deliver(strings.ReplaceAll(other, "77", "99"), "unauthorized", 200, 1)

	// After replay removes the intent, only a new comment can start another review.
	delete(db.items, "intent/42/79")
	deliver(commentPayload, "redelivery", 202, 1)
	deliver(other, "second", 202, 2)
}
