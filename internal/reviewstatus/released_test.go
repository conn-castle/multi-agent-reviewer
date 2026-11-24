package reviewstatus

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
)

func finishedRun(h *harness) {
	h.prepared()
	h.provider(0, "success")
	h.provider(1, "success")
	h.execution.description.Status = types.ExecutionStatusSucceeded
	h.execution.history = []types.HistoryEvent{entered(1, "Finalize"), ended(2, 1, types.HistoryEventTypeTaskSucceeded)}
}

func TestCurrentRunsStillRequireNormalization(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*harness)
	}{
		{"v7 success without normalization", func(h *harness) { h.normalized("success") }},
		{"no normalization record", func(*harness) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			finishedRun(h)
			tc.setup(h)
			c := h.report(t)
			if c.Conclusion != "failure" || !strings.Contains(c.Output.Summary, "**codex Normalize:** failed to record a completion outcome") {
				t.Fatalf("missing Normalize was hidden:\n%+v", c)
			}
		})
	}
}
