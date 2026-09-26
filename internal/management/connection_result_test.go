package management

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/authhandoff"
)

func TestLegacyAttemptWithoutProviderOrReceiptStillShowsSuccess(t *testing.T) {
	f, cloud := connectionFixture(t)
	cookie := f.login(t)
	const id = "legacyattempt001"
	const handoff = "0123456789abcdef0123456789abcdef"
	input, _ := json.Marshal(map[string]string{
		"provider": "codex", "attempt_id": id, "handoff_id": handoff,
		"checkpoint_parameter": "/multi-agent-reviewer/auth-handoff/ui-codex/" + id + "/checkpoint",
	})
	raw, _ := json.Marshal(map[string]any{
		"id": id, "handoff_id": handoff, "input": string(input),
		"machine": f.h.Connections.Machine, "created": time.Now().Unix(),
	})
	var a ConnectionAttempt
	if err := json.Unmarshal(raw, &a); err != nil {
		t.Fatal(err)
	}
	f.store.records["connection:codex/current"] = Record{Connection: &a}
	cloud.states[a.arn()] = types.ExecutionStatusSucceeded
	w := f.request("GET", "/connections/codex", nil, cookie)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Codex sign-in completed") {
		t.Fatalf("legacy successful attempt no longer connected: HTTP %d", w.Code)
	}
}

func TestSavedConnectionVisibleBeforeTaskExit(t *testing.T) {
	f, cloud := connectionFixture(t)
	cookie := f.login(t)
	token := csrf(t, f.request("GET", "/connections/codex", nil, cookie))
	f.request("POST", "/connections/codex", url.Values{"csrf": {token}}, cookie)
	a := currentAttempt(t, f)
	h, err := f.h.Connections.handoff(a)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.PublishConnected(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, state := range []types.ExecutionStatus{types.ExecutionStatusRunning, types.ExecutionStatusSucceeded, types.ExecutionStatusFailed} {
		cloud.states[a.arn()] = state
		w := f.request("GET", "/connections/codex", nil, cookie)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "<h2>Connected</h2>") || !strings.Contains(w.Body.String(), `data-poll="false"`) || strings.Contains(w.Body.String(), "http-equiv=\"refresh\"") {
			t.Fatalf("saved result not immediately visible for %s", state)
		}
		if state == types.ExecutionStatusRunning {
			f.request("POST", "/connections/codex", url.Values{"csrf": {token}, "attempt": {a.ID}}, cookie)
			if len(cloud.starts) != 1 {
				t.Fatal("early success allowed overlapping writer")
			}
		}
		if state == types.ExecutionStatusFailed && !strings.Contains(w.Body.String(), "cleanup did not finish") {
			t.Fatal("cleanup failure hidden")
		}
	}
	// A forged receipt from another attempt cannot turn the page green.
	raw, _ := json.Marshal(authhandoff.Envelope{Kind: "result", Provider: "codex", AttemptID: "another-attempt", HandoffID: a.HandoffID, Result: "connected"})
	cloud.values[a.ResultParameter] = string(raw)
	if w := f.request("GET", "/connections/codex", nil, cookie); w.Code == 200 {
		t.Fatal("foreign result accepted")
	}
}

func TestConnectedAccountIdentityAppearsOnlyAfterAuthenticatedSignIn(t *testing.T) {
	f, cloud := connectionFixture(t)
	cookie := f.login(t)
	token := csrf(t, f.request("GET", "/connections/codex", nil, cookie))
	f.request("POST", "/connections/codex", url.Values{"csrf": {token}}, cookie)
	a := currentAttempt(t, f)
	h, err := f.h.Connections.handoff(a)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.PublishConnectedAccount(context.Background(), &authhandoff.Account{Email: "owner@example.test", ID: "account-42", Plan: "pro"}); err != nil {
		t.Fatal(err)
	}
	cloud.states[a.arn()] = types.ExecutionStatusSucceeded
	w := f.request("GET", "/connections/codex", nil, cookie)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "owner@example.test") || !strings.Contains(w.Body.String(), "account-42") || !strings.Contains(w.Body.String(), "pro") {
		t.Fatalf("connected account details absent: HTTP %d", w.Code)
	}
	visitor := f.request("GET", "/connections/codex", nil)
	if strings.Contains(visitor.Body.String(), "owner@example.test") {
		t.Fatal("account email shown without management session")
	}
}
