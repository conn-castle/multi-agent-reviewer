package authhandoff

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

func TestConnectedReceiptSurvivesCleanupAndRejectsWrongBinding(t *testing.T) {
	client := &fakeSSM{}
	h := testHandoff(t, client)
	h.binding.ResultParameter = "/test/result"
	ctx := context.Background()
	if ok, err := h.Connected(ctx); ok || err != nil {
		t.Fatal("missing result claimed connected")
	}
	if err := h.PublishConnected(ctx); err != nil {
		t.Fatal(err)
	}
	client.failDel = true
	if err := h.Cleanup(ctx); err == nil {
		t.Fatal("cleanup error hidden")
	}
	if ok, err := h.Connected(ctx); !ok || err != nil {
		t.Fatal("cleanup failure erased success")
	}
	h.binding.AttemptID = "other-attempt"
	if _, err := h.Connected(ctx); err == nil {
		t.Fatal("wrong attempt accepted")
	}
	client.failDel = false
	if err := h.ForgetResult(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, err := h.Connected(ctx); ok || err != nil {
		t.Fatal("result not retired")
	}
}

func TestLifecycleLogsCorrelateWithoutSecrets(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	h := testHandoff(t, &fakeSSM{})
	ctx := context.Background()
	if err := h.Publish(ctx, Checkpoint{Type: "oauth_url", URL: "https://example.com/approve?secret=private-url", ResponseShape: "authorization-code"}); err != nil {
		t.Fatal(err)
	}
	if err := h.PutResponse(ctx, "private-authorization-code"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.WaitResponse(ctx); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected three lifecycle events, got %d", len(lines))
	}
	for i, event := range []string{"approval_ready", "response_stored", "response_received"} {
		var record map[string]any
		if err := json.Unmarshal([]byte(lines[i]), &record); err != nil {
			t.Fatal(err)
		}
		if record["event"] != event || record["provider"] != "codex" || record["attempt_id"] != "codexattempt0001" || record["time_unix_ms"].(float64) <= 0 || record["elapsed_ms"].(float64) < 0 {
			t.Fatalf("invalid timing record: %v", record)
		}
	}
	for _, secret := range []string{"private-url", "private-authorization-code", h.binding.HandoffID, h.binding.CheckpointParameter, "https://"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatal("authentication logs leaked secret material")
		}
	}
}

type fakeSSM struct {
	mu      sync.Mutex
	values  map[string]string
	failDel bool
}

func (f *fakeSSM) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	value, ok := f.values[aws.ToString(in.Name)]
	if !ok {
		return nil, &types.ParameterNotFound{}
	}
	return &ssm.GetParameterOutput{Parameter: &types.Parameter{Value: aws.String(value)}}, nil
}

func (f *fakeSSM) PutParameter(_ context.Context, in *ssm.PutParameterInput, _ ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.values == nil {
		f.values = map[string]string{}
	}
	f.values[aws.ToString(in.Name)] = aws.ToString(in.Value)
	return &ssm.PutParameterOutput{}, nil
}

func (f *fakeSSM) DeleteParameter(_ context.Context, in *ssm.DeleteParameterInput, _ ...func(*ssm.Options)) (*ssm.DeleteParameterOutput, error) {
	if f.failDel {
		return nil, errors.New("access denied")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	name := aws.ToString(in.Name)
	if _, ok := f.values[name]; !ok {
		return nil, &types.ParameterNotFound{}
	}
	delete(f.values, name)
	return &ssm.DeleteParameterOutput{}, nil
}

func testHandoff(t *testing.T, client SSMClient) *Handoff {
	t.Helper()
	h, err := New(client, Binding{
		Provider:            "codex",
		AttemptID:           "codexattempt0001",
		HandoffID:           "0123456789abcdef0123456789abcdef",
		CheckpointParameter: "/multi-agent-reviewer/auth-handoff/x/checkpoint",
		ResponseParameter:   "/multi-agent-reviewer/auth-handoff/x/response",
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestTakeCheckpointRejectsWrongBinding(t *testing.T) {
	ssm := &fakeSSM{values: map[string]string{
		"/multi-agent-reviewer/auth-handoff/x/checkpoint": `{"kind":"checkpoint","provider":"grok","attempt_id":"codexattempt0001","handoff_id":"0123456789abcdef0123456789abcdef","checkpoint":{"type":"device_code","url":"https://auth.openai.com/codex/device","code":"ABCD","response_shape":"browser-device-approval"}}`,
	}}
	_, found, err := testHandoff(t, ssm).TakeCheckpoint(context.Background())
	if found || !errors.Is(err, ErrInvalid) {
		t.Fatalf("found=%v err=%v", found, err)
	}
}

func TestPeekSurvivesRefreshUntilConsumed(t *testing.T) {
	api := &fakeSSM{}
	h := testHandoff(t, api)
	ctx := context.Background()
	checkpoint := Checkpoint{URL: "https://auth.openai.com/codex/device", Code: "ABCD-1234", ResponseShape: "browser-device-approval"}
	if err := h.Publish(ctx, checkpoint); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		got, found, err := h.PeekCheckpoint(ctx)
		if err != nil || !found || got != checkpoint {
			t.Fatalf("peek: %v %v", found, err)
		}
	}
	if _, found, err := h.TakeCheckpoint(ctx); err != nil || !found {
		t.Fatal("CLI consume failed")
	}
	if _, found, err := h.PeekCheckpoint(ctx); err != nil || found {
		t.Fatal("consumed checkpoint still present")
	}
}

func TestWaitResponseFailsWhenDeleteFails(t *testing.T) {
	raw := `{"kind":"response","provider":"codex","attempt_id":"codexattempt0001","handoff_id":"0123456789abcdef0123456789abcdef","response":"secret-code"}`
	ssm := &fakeSSM{values: map[string]string{"/multi-agent-reviewer/auth-handoff/x/response": raw}, failDel: true}
	got, err := testHandoff(t, ssm).WaitResponse(context.Background())
	if err == nil || got != "" {
		t.Fatalf("delete failure returned response %q err=%v", got, err)
	}
	if !strings.Contains(err.Error(), "deleted") || !strings.Contains(err.Error(), "access denied") {
		t.Fatalf("err=%v", err)
	}
	if strings.Contains(err.Error(), "secret-code") {
		t.Fatalf("leaked response: %v", err)
	}
}

func TestPutResponseRejectsOversizedEnvelope(t *testing.T) {
	client := &fakeSSM{values: map[string]string{}}
	h := testHandoff(t, client)
	if err := h.PutResponse(context.Background(), strings.Repeat("x", maxValueBytes)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("err=%v", err)
	}
	if len(client.values) != 0 {
		t.Fatalf("stored oversized envelope: %#v", client.values)
	}
}

func TestCleanupRemovesAttemptParameters(t *testing.T) {
	ssm := &fakeSSM{values: map[string]string{
		"/multi-agent-reviewer/auth-handoff/x/checkpoint": "{}",
		"/multi-agent-reviewer/auth-handoff/x/response":   "{}",
	}}
	if err := testHandoff(t, ssm).Cleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(ssm.values) != 0 {
		t.Fatalf("leftover %#v", ssm.values)
	}
}
