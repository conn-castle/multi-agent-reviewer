package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
)

func TestSignedCheckActionsNeverStartFreshReview(t *testing.T) {
	for _, c := range []struct {
		action     string
		generation int64
		identifier string
	}{{"requested_action", 0, "resume_review"}, {"rerequested", 0, ""}, {"requested_action", 2, "resume_review"}, {"rerequested", 2, ""}, {"requested_action", 0, "run_review"}} {
		action := c.action
		t.Run(fmt.Sprintf("%s/%d/%s", action, c.generation, c.identifier), func(t *testing.T) {
			db := &fakeLifecycle{}
			h := testHandler(db)
			calls := 0
			h.Resume = func(_ context.Context, a reviewstatus.CheckActionRequest) error {
				calls++
				if a.Generation != c.generation || a.Identifier != c.identifier || a.SenderID != 77 || a.CheckID != 88 || a.RunID != "abcdefghijklmnop" || len(a.Delivery) != 64 {
					t.Fatalf("identity=%+v", a)
				}
				return nil
			}
			req := signedRequest("")
			req.Headers["x-github-event"] = "check_run"
			req.Body = `{"action":"` + action + `","requested_action":{"identifier":"` + c.identifier + `"},"sender":{"id":77},"installation":{"id":123},"repository":{"id":42,"full_name":"acme/widget"},"check_run":{"id":88,"external_id":"` + reviewstatus.CheckExternalID("abcdefghijklmnop", c.generation) + `","head_sha":"` + strings.Repeat("a", 40) + `","app":{"id":9}},"pull_requests":[{"number":999}]}`
			sign := func() {
				mac := hmac.New(sha256.New, []byte("synthetic-secret"))
				mac.Write([]byte(req.Body))
				req.Headers["x-hub-signature-256"] = "sha256=" + hex.EncodeToString(mac.Sum(nil))
			}
			sign()
			resp, e := h.Handle(context.Background(), req)
			if e != nil || resp.StatusCode != 202 || calls != 1 || db.writes != 0 {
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
			logs := logctxtest.Capture(t, "webhook")
			db := &fakeLifecycle{}
			h := testHandler(db)
			h.InstallationID = tc.installation
			resumes := 0
			if !tc.noResume {
				h.Resume = func(context.Context, reviewstatus.CheckActionRequest) error { resumes++; return tc.resumeErr }
			}
			r := signedBody(tc.body, signature(tc.body))
			r.Headers["x-github-event"] = "check_run"
			out, err := h.Handle(context.Background(), r)
			if err != nil || out.StatusCode != tc.status || out.Body != tc.reason || resumes != tc.resumes || db.writes != 0 {
				t.Fatalf("response=%+v err=%v resumes=%d intent_writes=%d", out, err, resumes, db.writes)
			}
			decision := logctxtest.OnlyRecord(t, logs.Bytes(), "webhook_decision")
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

type canonicalInput struct{ artifacts.Store }

func (canonicalInput) GetExact(_ context.Context, _, key string, out io.Writer, _ int64) (int64, string, error) {
	if key != "runs/abcdefghijklmnop/execution-input.json" {
		return 0, "", fmt.Errorf("unexpected execution input key %q", key)
	}
	body := []byte(`{"run_id":"abcdefghijklmnop","repository":"acme/widget","pull_number":79,
		"bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000",
		"providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}]}`)
	_, err := out.Write(body)
	size, sum := artifacts.HashBytes(body)
	return size, sum, err
}

func TestPausedCheckActionSavesCanonicalRequest(t *testing.T) {
	for _, closed := range []bool{true, false} {
		t.Run(fmt.Sprintf("closed on read=%t", closed), func(t *testing.T) {
			db := &fakeLifecycle{closed: closed}
			h := testHandler(db)
			h.Store = canonicalInput{}
			queued := 0
			h.Resume = func(context.Context, reviewstatus.CheckActionRequest) error {
				queued++
				return maintenance.ErrPaused
			}
			click := func(action, conclusion string, sender, status, writes int) {
				t.Helper()
				body := fmt.Sprintf(`{%s,"sender":{"id":%d},"installation":{"id":123},"repository":{"id":42,"full_name":"acme/widget"},"check_run":{"id":88,"name":"Multi-Agent Review","status":"completed","conclusion":%q,"external_id":%q,"head_sha":%q,"app":{"id":9}},"pull_requests":[{"number":999}]}`,
					action, sender, conclusion, reviewstatus.CheckExternalID("abcdefghijklmnop", 2), strings.Repeat("a", 40))
				req := signedBody(body, signature(body))
				req.Headers["x-github-event"] = "check_run"
				out, err := h.Handle(t.Context(), req)
				if err != nil || out.StatusCode != status || db.writes != writes || (queued == 0) != closed {
					t.Fatalf("response=%+v err=%v queued=%d writes=%d", out, err, queued, db.writes)
				}
			}
			for _, conclusion := range []string{"action_required", "failure", "success"} {
				click(`"action":"rerequested"`, conclusion, 77, 503, 0)
			}
			const resume = `"action":"requested_action","requested_action":{"identifier":"resume_review"}`
			click(resume, "action_required", 66, 200, 0) // not an administrator
			click(resume, "action_required", 77, 202, 1)
			raw, ok := db.items["intent/42/79"]["data"].(*types.AttributeValueMemberS)
			var intent lifecycle.Intent
			if !ok || json.Unmarshal([]byte(raw.Value), &intent) != nil ||
				intent.Kind != "manual" || intent.Pull != 79 || intent.SenderID != 77 || intent.InstallationID != 123 {
				t.Fatalf("paused request did not use canonical PR and authorized sender: %+v", intent)
			}
		})
	}
}

// A skipped review-limit Check may start one review in total, and only an
// administrator may spend it. The webhook cannot verify it, so a paused click
// (here from a contributor) saves nothing; after reopen an administrator's
// click reaches the reporter and its request is still available.
func TestPausedSkippedCheckCannotSpendItsReview(t *testing.T) {
	db := &fakeLifecycle{closed: true}
	h := testHandler(db)
	h.Store = canonicalInput{}
	var queued []reviewstatus.CheckActionRequest
	h.Resume = func(_ context.Context, a reviewstatus.CheckActionRequest) error {
		queued = append(queued, a)
		return nil
	}
	send := func(sender int, action, identifier, title string) int {
		t.Helper()
		body := fmt.Sprintf(`{"action":%q,"requested_action":{"identifier":%q},"sender":{"id":%d},"installation":{"id":123},"repository":{"id":42,"full_name":"acme/widget"},"check_run":{"id":88,"name":"Multi-Agent Review","status":"completed","conclusion":"skipped","output":{"title":%q},"external_id":"abcdefghijklmnop","head_sha":"%s","app":{"id":9}}}`,
			action, identifier, sender, title, strings.Repeat("a", 40))
		req := signedBody(body, signature(body))
		req.Headers["x-github-event"] = "check_run"
		out, err := h.Handle(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		return out.StatusCode
	}
	const limit = "Not reviewed — automatic review limit reached"
	if code := send(66, "requested_action", "resume_review", limit); code != 200 || db.writes != 0 {
		t.Fatalf("Resume on a skipped Check: status=%d writes=%d", code, db.writes)
	}
	if code := send(66, "requested_action", "run_review", "Not reviewed — no changes"); code != 200 || db.writes != 0 {
		t.Fatalf("Run review on another Check: status=%d writes=%d", code, db.writes)
	}
	for _, action := range []string{"requested_action", "rerequested"} {
		identifier := "run_review"
		if action == "rerequested" {
			identifier = ""
		}
		if code := send(66, action, identifier, limit); code != 503 || db.writes != 0 || len(queued) != 0 {
			t.Fatalf("paused %s: status=%d writes=%d queued=%d", action, code, db.writes, len(queued))
		}
	}
	db.closed = false
	if code := send(77, "requested_action", "run_review", limit); code != 202 || len(queued) != 1 || queued[0].SenderID != 77 || db.writes != 0 {
		t.Fatalf("reopened click: status=%d queued=%+v writes=%d", code, queued, db.writes)
	}
	// The reporter, having authorized sender 77, saves the Check's request.
	authorized := lifecycle.Intent{RepositoryID: 42, Repository: "acme/widget", Pull: 79, SenderID: 77, InstallationID: 123, Delivery: reviewstatus.SkippedCheckDelivery("abcdefghijklmnop"), Kind: "manual"}
	if err := h.Lifecycle.AcceptOnce(t.Context(), authorized); err != nil || db.writes != 1 {
		t.Fatalf("authorized request err=%v writes=%d", err, db.writes)
	}
}
