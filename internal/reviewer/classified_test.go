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

func TestDiagnosticTextRemovesOnlyMachineLabels(t *testing.T) {
	const detail = "reviewer codex: Normalize failed (ran out of time); provider said native_failed: retry"
	const saved = "codex exec-review: native_failed: tool stopped (exit code 2); antigravity auth-source: launch_failed: sign-in was not saved; reconnect it; " + detail
	if got := DiagnosticText(saved); got != "tool stopped (exit code 2); sign-in was not saved; reconnect it; "+detail {
		t.Fatal(got)
	}
}

func TestFailureMessageRetainsAuthoredCauses(t *testing.T) {
	classified := &Error{Provider: Codex, Phase: "docker-wait", Classification: NativeFailed, Message: "provider container exited with code 2"}
	if got := FailureMessage(classified); !strings.Contains(got, "exited with code 2") || strings.Contains(got, "unexpected error") {
		t.Fatalf("classified: %q", got)
	}
	if got := FailureMessage(testAuthored{errors.New("provider container exited with code 2")}); got != "provider container exited with code 2" {
		t.Fatalf("authored: %q", got)
	}
	service := artifacts.ServiceFailure(context.Background(), "S3", "PutObject", "runs/abcdefghijklmnop/prepare/result.json.gz", context.DeadlineExceeded)
	if got := FailureMessage(service); !strings.Contains(got, "S3 PutObject") || strings.Contains(got, "unexpected error") {
		t.Fatalf("service: %q", got)
	}
	if got := FailureMessage(errors.New("secret credential value")); got != "an unexpected error occurred; check the MAR logs for details" {
		t.Fatalf("unsafe: %q", got)
	}
	if got := FailureMessage(nil); got != "" {
		t.Fatalf("nil: %q", got)
	}
}
