package recovery

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
)

// The action's delivery is already a digest of the GitHub delivery ID, so
// the claim phase names it as webhook ingress does: delivery_sha256.
func TestRecoveryClaimPhaseNamesTheDeliveryDigest(t *testing.T) {
	f := newFixture(t)
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "recovery"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	if _, err := f.controller.Handle(context.Background(), f.action); err != nil {
		t.Fatal(err)
	}
	claims := 0
	for _, line := range logctxtest.Lines(t, logs.Bytes()) {
		if line["msg"] == logctx.PhaseMessage && line["operation"] == "claim_recovery" {
			claims++
			if line["delivery_sha256"] != f.action.Delivery || line["delivery_id"] != nil {
				t.Fatalf("claim phase delivery fields: %v", line)
			}
		}
	}
	if claims != 1 {
		t.Fatalf("claim phases=%d: %s", claims, &logs)
	}
}
