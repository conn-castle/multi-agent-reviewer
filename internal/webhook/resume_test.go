package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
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
