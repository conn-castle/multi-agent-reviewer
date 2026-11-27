package reviewer

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

type testAuthored struct{ error }

func (testAuthored) AuthoredFailure() {}

func TestFailureMessageRetainsAuthoredCauses(t *testing.T) {
	classified := &Error{Provider: Codex, Phase: "docker-wait", Classification: NativeFailed, Message: "provider container exited with code 2"}
	if got := FailureMessage(classified); !strings.Contains(got, "exited with code 2") || strings.Contains(got, "inspect correlated") {
		t.Fatalf("classified: %q", got)
	}
	if got := FailureMessage(testAuthored{errors.New("provider container exited with code 2")}); got != "provider container exited with code 2" {
		t.Fatalf("authored: %q", got)
	}
	service := artifacts.ServiceFailure(context.Background(), "S3", "PutObject", "runs/abcdefghijklmnop/prepare/result.json.gz", context.DeadlineExceeded)
	if got := FailureMessage(service); !strings.Contains(got, "S3 PutObject") || strings.Contains(got, "inspect correlated") {
		t.Fatalf("service: %q", got)
	}
	if got := FailureMessage(errors.New("secret credential value")); got != "execution failed; inspect correlated stage diagnostics" {
		t.Fatalf("unsafe: %q", got)
	}
	if got := FailureMessage(nil); got != "" {
		t.Fatalf("nil: %q", got)
	}
}
