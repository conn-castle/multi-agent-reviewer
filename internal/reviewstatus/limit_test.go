package reviewstatus

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
)

func TestLimitCompletesNeutralCheckOnResolvedHeadWithoutProviders(t *testing.T) {
	h := newHarness(t)
	h.put("preparation.json", map[string]bool{"duplicate_head": false, "review_limit_reached": true})
	head := strings.Repeat("c", 40)
	h.put("head.json", map[string]string{"head_commit": head})
	result, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN})
	if err != nil {
		t.Fatal(err)
	}
	if result.Conclusion != "neutral" || result.Status != "completed" || len(h.checks) != 1 || h.checks[0].Head != head || h.eyes != 0 {
		t.Fatalf("result %+v checks %+v eyes %d", result, h.checks, h.eyes)
	}
	if h.checks[0].Output.Title != "Automatic reviews complete." || h.checks[0].Output.Summary != "The automatic review allowance has been used. No providers were started for this head." {
		t.Fatal("limit check invites another review or implies this head was reviewed")
	}
}

func TestLimitWithoutResolvedHeadDoesNotPublishCheck(t *testing.T) {
	h := newHarness(t)
	h.execution.description.Status = types.ExecutionStatusSucceeded
	h.put("preparation.json", map[string]bool{"duplicate_head": false, "review_limit_reached": true})
	_, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN})
	if err == nil || !strings.Contains(err.Error(), "missing its resolved head") {
		t.Fatalf("err=%v", err)
	}
	if len(h.checks) != 0 {
		t.Fatal("limit check published without a head")
	}
}
