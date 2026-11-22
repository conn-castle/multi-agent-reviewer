package prepare

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewrecord"
)

// CaptureDescription is exported and binds any Result; its observation must
// satisfy the reader's UTC rule whatever zone the result's time carries.
func TestCaptureDescriptionObservedAtIsUTC(t *testing.T) {
	var capture DescriptionCapture
	ctx := WithDescriptionCapture(context.Background(), &capture)
	observePullDescription(ctx, map[string]any{"title": "Change"})
	prepared := time.Date(2026, 11, 22, 13, 3, 4, 0, time.FixedZone("UTC+1", 3600))
	CaptureDescription(ctx, Result{PreparedAt: prepared, ManifestSize: 700, ManifestSHA256: strings.Repeat("a", 64)})
	body, err := json.Marshal(capture.Committed)
	if err != nil {
		t.Fatal(err)
	}
	d, err := reviewrecord.DecodeDescription(body)
	if err != nil || !d.ObservedAt.Equal(prepared) {
		t.Fatalf("description %s rejected by the reader (%v)", body, err)
	}
}
