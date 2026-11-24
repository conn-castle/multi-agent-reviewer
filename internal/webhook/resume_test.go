package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
	"strings"
	"testing"
)

func TestSignedCheckActionsNeverStartFreshReview(t *testing.T) {
	for _, c := range []struct {
		action     string
		generation int64
	}{{"requested_action", 0}, {"rerequested", 0}, {"requested_action", 2}, {"rerequested", 2}} {
		action := c.action
		t.Run(fmt.Sprintf("%s/%d", action, c.generation), func(t *testing.T) {
			starter := &fakeStarter{}
			h := testHandler(starter)
			calls := 0
			h.Resume = func(_ context.Context, a reviewstatus.CheckActionRequest) error {
				calls++
				if a.Generation != c.generation || a.SenderID != 77 || a.CheckID != 88 || a.RunID != "abcdefghijklmnop" || len(a.Delivery) != 64 {
					t.Fatalf("identity=%+v", a)
				}
				return nil
			}
			req := signedRequest("")
			req.Headers["x-github-event"] = "check_run"
			req.Body = `{"action":"` + action + `","requested_action":{"identifier":"resume_review"},"sender":{"id":77},"installation":{"id":123},"repository":{"id":42,"full_name":"acme/widget"},"check_run":{"id":88,"external_id":"` + reviewstatus.CheckExternalID("abcdefghijklmnop", c.generation) + `","head_sha":"` + strings.Repeat("a", 40) + `","app":{"id":9}},"pull_requests":[{"number":999}]}`
			sign := func() {
				mac := hmac.New(sha256.New, []byte("synthetic-secret"))
				mac.Write([]byte(req.Body))
				req.Headers["x-hub-signature-256"] = "sha256=" + hex.EncodeToString(mac.Sum(nil))
			}
			sign()
			resp, e := h.Handle(context.Background(), req)
			if e != nil || resp.StatusCode != 202 || calls != 1 || len(starter.calls) != 0 {
				t.Fatalf("response=%+v error=%v queued=%d", resp, e, calls)
			}
			req.Body = strings.Replace(req.Body, `"id":77`, `"id":78`, 1)
			resp, e = h.Handle(context.Background(), req)
			if e != nil || resp.StatusCode != 401 || calls != 1 {
				t.Fatal("forged identity reached resume")
			}
		})
	}
}

func TestCheckActionExitsHaveNoReviewSideEffects(t *testing.T) {
	valid := `{"action":"requested_action","requested_action":{"identifier":"resume_review"},"sender":{"id":77},"installation":{"id":123},"repository":{"id":42,"full_name":"acme/widget"},"check_run":{"id":88,"external_id":"` + reviewstatus.CheckExternalID("abcdefghijklmnop", 2) + `","head_sha":"` + strings.Repeat("a", 40) + `","app":{"id":9}}}`
	for _, tc := range []struct {
		name, body, decision, reason, level string
		status, resumes                     int
		installation                        int64
		noResume                            bool
		resumeErr                           error
	}{
		{"invalid JSON", "{", "rejected", "invalid Check action", "INFO", 400, 0, 123, false, nil},
		{"ignored action", strings.Replace(valid, `"action":"requested_action"`, `"action":"completed"`, 1), "ignored", "Check action ignored", "INFO", 200, 0, 123, false, nil},
		{"installation mismatch", valid, "rejected", "installation not configured", "WARN", 403, 0, 321, false, nil},
		{"no resume queue", valid, "failed", "review recovery is unavailable", "ERROR", 503, 0, 123, true, nil},
		{"resume failure", valid, "failed", "resume request could not be queued; redeliver from GitHub", "ERROR", 503, 1, 123, false, errors.New("queue unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := productionLogs(t)
			starter := &fakeStarter{}
			h := testHandler(starter)
			store := &recordingStore{objects: map[string][]byte{}}
			h.Store, h.Deployment, h.InstallationID = store, testDeployment, tc.installation
			resumes := 0
			if !tc.noResume {
				h.Resume = func(context.Context, reviewstatus.CheckActionRequest) error { resumes++; return tc.resumeErr }
			}
			r := signedBody(tc.body, signature(tc.body))
			r.Headers["x-github-event"] = "check_run"
			out, err := h.Handle(context.Background(), r)
			if err != nil || out.StatusCode != tc.status || out.Body != tc.reason || resumes != tc.resumes || len(starter.calls) != 0 || store.puts != 0 || len(store.objects) != 0 {
				t.Fatalf("response=%+v err=%v resumes=%d starts=%d puts=%d objects=%d", out, err, resumes, len(starter.calls), store.puts, len(store.objects))
			}
			decision := lastRecord(t, logs, "webhook_decision")
			if decision["decision"] != tc.decision || decision["reason"] != tc.reason || decision["event"] != "check_run" || decision["authenticated"] != true || decision["level"] != tc.level {
				t.Fatalf("decision = %v", decision)
			}
			if tc.level == "WARN" && decision["code"] != "installation_not_configured" {
				t.Fatalf("installation refusal code = %v", decision)
			}
			if tc.resumeErr != nil && decision["error_type"] != fmt.Sprintf("%T", tc.resumeErr) {
				t.Fatalf("resume failure cause omitted: %v", decision)
			}
		})
	}
}
