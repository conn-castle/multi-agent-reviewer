package cloudstage

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
)

func TestStageFailureRetainsSafeGitHubEvidence(t *testing.T) {
	err := githubcli.HTTPFailure("GET", "repos/acme/widget/rulesets", 504, http.Header{"X-Github-Request-Id": []string{"trace-123"}}, nil, fmt.Errorf("secret raw response"))
	out := withFailureDetail(Outcome{Status: "prepare_failed"}, fmt.Errorf("prepare: %w", err))
	for _, want := range []string{"repos/acme/widget/rulesets", "http_status=504", "request_id=trace-123"} {
		if !strings.Contains(out.Message, want) {
			t.Fatalf("missing %q: %+v", want, out)
		}
	}
	if strings.Contains(out.Message, "secret") {
		t.Fatalf("unsafe detail: %+v", out)
	}
}

func TestStagePublishFailureKeepsLookupDeadlineDiagnosticOnly(t *testing.T) {
	for _, lookupCause := range []error{context.DeadlineExceeded, context.Canceled} {
		t.Run(lookupCause.Error(), func(t *testing.T) {
			records := logctxtest.Capture(t, "cloudstage")
			var err error = &publish.Error{
				Phase: "github", Message: "GitHub review creation failed",
				Cause:     githubcli.HTTPFailure("POST", "repos/acme/widget/pulls/3/reviews", 502, nil, nil, nil),
				LookupErr: &publish.Error{Phase: "github", Message: "GitHub review listing failed", Cause: lookupCause},
			}
			out := Outcome{Status: StatusStageFailed, Classification: StatusStageFailed}
			describeStage(t.Context(), "finalize", []byte(`{"run_id":"abcdefghijklmnop"}`), &out, &err)
			record := logctxtest.OnlyRecord(t, records.Bytes(), "stage_failure")
			if record["phase"] != "github" || record["reason"] != StatusStageFailed ||
				record["deadline_exceeded"] != false || record["cancelled"] != false ||
				!strings.Contains(out.Message, "http_status=502") || !strings.Contains(out.Message, "GitHub review listing failed") {
				t.Fatalf("stage failure = %v", record)
			}
		})
	}
}
