package cloudstage

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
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
