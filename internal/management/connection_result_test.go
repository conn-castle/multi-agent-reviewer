package management

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/authhandoff"
)

func TestCompletedTaskWithoutSavedCredentialsDoesNotClaimAConnection(t *testing.T) {
	f, cloud := connectionFixture(t)
	cookie := f.login(t)
	if err := f.h.Connections.Start(context.Background(), "", f.now); err != nil {
		t.Fatal(err)
	}
	attempt := currentAttempt(t, f)
	cloud.states[attempt.arn()] = types.ExecutionStatusSucceeded
	w := f.request("GET", "/connections/codex", nil, cookie)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Sign-in could not be confirmed") || strings.Contains(w.Body.String(), "<h2>Connected</h2>") {
		t.Fatalf("uncommitted connection shown as successful: %d %s", w.Code, w.Body.String())
	}
	r, _ := f.h.Connections.current(context.Background())
	if connected, err := f.h.Connections.catalogConnected(context.Background(), r); err != nil || connected {
		t.Fatalf("catalog accepted absent credentials: %v %v", connected, err)
	}
}

func publishConnectionResult(t *testing.T, c *Connections, a ConnectionAttempt) {
	t.Helper()
	h, err := c.handoff(a)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.PublishConnected(context.Background()); err != nil {
		t.Fatal(err)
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

func TestDisconnectedReceiptOffersReconnectAndIsRetiredByIt(t *testing.T) {
	f, cloud := connectionFixture(t)
	c, ctx := f.h.Connections, context.Background()
	if err := c.Start(ctx, "", f.now); err != nil {
		t.Fatal(err)
	}
	connected := currentAttempt(t, f)
	cloud.states[connected.arn()] = types.ExecutionStatusSucceeded
	publishConnectionResult(t, c, connected)
	if err := c.Disconnect(ctx, connected.ID, f.now); err != nil {
		t.Fatal(err)
	}
	removal := currentAttempt(t, f)
	// The removal task is still running when its receipt is published.
	cloud.states[removal.arn()] = types.ExecutionStatusRunning
	h, err := c.handoff(removal)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.PublishDisconnected(ctx); err != nil {
		t.Fatal(err)
	}
	view, err := c.status(ctx, Record{Connection: &removal}, f.now)
	if err != nil || view.State != "Disconnected" || view.Connected || !view.Start || view.Disconnect {
		t.Fatalf("disconnected receipt: %+v %v", view, err)
	}
	if ok, err := c.catalogConnected(ctx, Record{Connection: &removal}); ok || err != nil {
		t.Fatalf("model catalog treated a disconnect as connected: %v %v", ok, err)
	}
	// Reconnecting starts a new sign-in and retires the removal receipt.
	if err := c.Start(ctx, removal.ID, f.now); err != nil {
		t.Fatal(err)
	}
	next := currentAttempt(t, f)
	if next.ID == removal.ID || next.Operation != "" {
		t.Fatalf("reconnect did not start a sign-in: %+v", next)
	}
	if _, ok := cloud.values[removal.ResultParameter]; ok {
		t.Fatal("reconnect left the disconnected receipt")
	}
}
