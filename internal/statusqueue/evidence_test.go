package statusqueue

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
)

func withMessageID(raw json.RawMessage, id string) json.RawMessage {
	var batch events.SQSEvent
	_ = json.Unmarshal(raw, &batch)
	batch.Records[0].MessageId = id
	result, _ := json.Marshal(batch)
	return result
}

func TestInvalidImmutableEvidenceFailsCallbackWithoutHoldingGroup(t *testing.T) {
	for _, tc := range []struct{ kind, reason string }{
		{"receipt_json", "receipt_invalid"},
		{"receipt_identity", "receipt_identity_mismatch"},
		{"receipt_timestamp", "receipt_invalid"},
		{"receipt_oversized", "receipt_invalid"},
		{"claim_json", "claim_invalid"},
		{"claim_version", "claim_invalid"},
		{"claim_identity", "claim_identity_mismatch"},
		{"claim_oversized", "claim_invalid"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			kind := tc.kind
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			w, store, cb, calls := setup()
			e := envelope()
			key := ReceiptKey(queueARN, messageID, "")
			if strings.HasPrefix(kind, "claim_") {
				key = strings.TrimSuffix(key, "result.json") + "claim.json"
			}
			raw := []byte(`{`)
			switch kind {
			case "receipt_identity", "receipt_timestamp":
				r := Receipt{Version: Version, MessageID: messageID, Digest: payloadDigest(e), CompletedAt: time.Now().Format(time.RFC3339Nano)}
				if kind == "receipt_identity" {
					r.MessageID = "another"
				} else {
					r.CompletedAt = "not-a-time"
				}
				raw, _ = json.Marshal(r)
			case "claim_identity":
				raw, _ = json.Marshal(map[string]any{"version": Version, "MessageID": "another", "Digest": payloadDigest(e)})
			case "claim_version":
				raw, _ = json.Marshal(map[string]any{"version": Version + 1, "MessageID": messageID, "Digest": payloadDigest(e)})
			case "receipt_oversized":
				raw = []byte(strings.Repeat("x", MaxBytes+1))
			case "claim_oversized":
				raw = []byte(strings.Repeat("x", 1025))
			}
			store.objects[key] = raw
			// Callback transport failure may redeliver, but must never replay
			// a report or overwrite the original immutable evidence.
			cb.sendError = errors.New("temporary callback failure")
			if err := w.Handle(context.Background(), message(e)); err == nil {
				t.Fatal("callback transport failure acknowledged")
			}
			cb.sendError = nil
			if err := w.Handle(context.Background(), message(e)); err != nil {
				t.Fatalf("permanent evidence failure held group: %v", err)
			}
			if cb.kind != "ReportFailed.invalid_evidence" || *calls != 0 || len(store.objects) != 1 || string(store.objects[key]) != string(raw) {
				t.Fatalf("evidence overwritten or effects repeated: kind=%s calls=%d", cb.kind, *calls)
			}
			diagnostics := 0
			for _, line := range strings.Split(logs.String(), "\n") {
				var event map[string]any
				if json.Unmarshal([]byte(line), &event) == nil && event["msg"] == "status_queue_evidence_invalid" {
					diagnostics++
					if event["reason"] != tc.reason {
						t.Fatalf("misleading evidence diagnostic: got=%v want=%s", event["reason"], tc.reason)
					}
				}
			}
			if diagnostics != 2 {
				t.Fatalf("missing explicit evidence errors: got %d", diagnostics)
			}
			// The next PR's delivery remains runnable.
			next := envelope()
			next.TaskToken = "NEXT_PR_CALLBACK_TOKEN"
			next.Event.ExecutionARN = "arn:aws:states:us-east-1:123456789012:execution:review:next-pr"
			if err := w.Handle(context.Background(), withMessageID(message(next), "next")); err != nil || *calls != 1 {
				t.Fatalf("next report failed: %v calls=%d", err, *calls)
			}
		})
	}
}

func TestRepeatedIngressNonceReusesDeliveryEvidenceAcrossSQSIDs(t *testing.T) {
	for _, kind := range []string{"resume", "operator"} {
		for _, lostResult := range []bool{false, true} {
			t.Run(kind+map[bool]string{true: "_claim_only", false: "_completed"}[lostResult], func(t *testing.T) {
				w, store, _, calls := setup()
				e := Envelope{Version: Version, Kind: kind, RequestID: strings.Repeat("a", 32), Event: reviewstatus.Event{ExecutionARN: "ended"}}
				resolves := 0
				if kind == "resume" {
					e.Event = reviewstatus.Event{CheckAction: &reviewstatus.CheckActionRequest{}}
					w.Resolve = func(context.Context, reviewstatus.Event) (reviewstatus.Event, bool, error) {
						resolves++
						return reviewstatus.Event{ExecutionARN: "resumed"}, false, nil
					}
				}
				store.crashReceipt = lostResult
				err := w.Handle(context.Background(), message(e))
				if (err != nil) != lostResult {
					t.Fatalf("first delivery: %v", err)
				}
				store.crashReceipt = false
				if err := w.Handle(context.Background(), withMessageID(message(e), "after-dedup-window")); err != nil {
					t.Fatal(err)
				}
				if *calls != 1 || (kind == "resume" && resolves != 1) {
					t.Fatalf("duplicate ingress repeated effects: reports=%d resolves=%d", *calls, resolves)
				}
				r, err := LoadReceipt(context.Background(), store, w.Bucket, ReceiptKey(queueARN, messageID, e.RequestID))
				if err != nil || r == nil || !r.Matches("after-dedup-window", payloadDigest(e), e.RequestID) {
					t.Fatalf("same acknowledged work rejected: %v %+v", err, r)
				}
				if lostResult && r.ErrorType != "ReportFailed.unknown" {
					t.Fatal("uncertain report guessed successful")
				}
				// Reusing a nonce for different work must still fail explicitly.
				e.Event.ExecutionARN = "different"
				if err := w.Handle(context.Background(), withMessageID(message(e), "collision")); err != nil || *calls != 1 {
					t.Fatalf("payload collision held queue or repeated effect: %v", err)
				}
			})
		}
	}
}

func TestExistingClaimPreservesDeadlineFailureClassification(t *testing.T) {
	for _, tc := range []struct{ deadline, want string }{
		{time.Now().Add(-time.Minute).Format(time.RFC3339Nano), "ExecutionDeadline.timed_out"},
		{"invalid", "StageBudget.invalid_request"},
	} {
		w, store, cb, calls := setup()
		e := envelope()
		e.Deadline = tc.deadline
		claim, _ := json.Marshal(map[string]any{"version": Version, "MessageID": messageID, "Digest": payloadDigest(e)})
		key := strings.TrimSuffix(ReceiptKey(queueARN, messageID, ""), "result.json") + "claim.json"
		store.objects[key] = claim
		if err := w.Handle(context.Background(), message(e)); err != nil || cb.kind != tc.want || *calls != 0 {
			t.Fatalf("deadline classification lost: err=%v kind=%s reports=%d", err, cb.kind, *calls)
		}
	}
}

// Receipts bind the exact delivered bytes, independently of production encoding.
func payloadDigest(e Envelope) string {
	raw, err := json.Marshal(e)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}
