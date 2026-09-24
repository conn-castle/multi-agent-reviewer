package reviewstatus

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
)

func TestLimitIsSilentOnResolvedHeadWithoutProviders(t *testing.T) {
	h := newHarness(t)
	h.put("preparation.json", map[string]bool{"duplicate_head": false, "review_limit_reached": true})
	head := strings.Repeat("c", 40)
	h.put("head.json", map[string]string{"head_commit": head})
	result, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN})
	if err != nil {
		t.Fatal(err)
	}
	if result.Conclusion != "" || result.Status != "skipped" || len(h.checks) != 0 || h.eyes != 0 {
		t.Fatalf("result %+v checks %+v eyes %d", result, h.checks, h.eyes)
	}
}

func TestLimitWithoutResolvedHeadDoesNotPublishCheck(t *testing.T) {
	h := newHarness(t)
	h.execution.description.Status = types.ExecutionStatusSucceeded
	h.put("preparation.json", map[string]bool{"duplicate_head": false, "review_limit_reached": true})
	_, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN})
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if len(h.checks) != 0 {
		t.Fatal("limit check published without a head")
	}
}

func TestNoChangesIsSilentOnNewHead(t *testing.T) {
	h := newHarness(t)
	h.put("preparation.json", map[string]bool{"duplicate_head": false, "review_limit_reached": false, "no_changes": true})
	h.put("head.json", map[string]string{"head_commit": strings.Repeat("c", 40)})
	result, err := h.r.ReportResult(context.Background(), Event{ExecutionARN: executionARN})
	if err != nil || result.Status != "skipped" || result.Conclusion != "" || len(h.checks) != 0 || h.eyes != 0 {
		t.Fatalf("result=%+v err=%v checks=%+v eyes=%d", result, err, h.checks, h.eyes)
	}
}
