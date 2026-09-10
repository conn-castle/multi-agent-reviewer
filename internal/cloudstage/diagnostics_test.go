package cloudstage

import (
	"context"
	"errors"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func TestPostCommitTelemetryFailureKeepsCommittedNativeMessage(t *testing.T) {
	_, trace, err := telemetry.With(context.Background(), &failStore{err: errors.New("storage unavailable")}, "bucket", "runs/abcdefghijklmnop/review/timing")
	if err != nil {
		t.Fatal(err)
	}
	code := 2
	var primary error
	out := Outcome{Status: StatusRecorded, Classification: "native_failed", Phase: "review", Message: "native failed", ExitCode: &code, Signal: "SIGTERM"}
	finishStageTrace(&out, &primary, trace)
	describeStage("review", []byte(`{"run_id":"abcdefghijklmnop"}`), &out, &primary)
	if out.Message != "native failed" || out.Phase != "review" || out.ExitCode == nil || *out.ExitCode != 2 || out.Signal != "SIGTERM" {
		t.Fatalf("replaced committed diagnosis: %+v", out)
	}
	if out.CommittedStatus != StatusRecorded || !out.DiagnosticsIncomplete || out.Status != "review_failed" {
		t.Fatalf("lost committed telemetry flags: %+v", out)
	}
}

func TestPostCommitTimingFailurePreservesCommittedFactAndPrimaryCause(t *testing.T) {
	_, trace, err := telemetry.With(context.Background(), &failStore{err: errors.New("storage unavailable")}, "bucket", "runs/abcdefghijklmnop/review/timing")
	if err != nil {
		t.Fatal(err)
	}
	primary := context.DeadlineExceeded
	out := Outcome{Status: StatusRecorded, Classification: "success"}
	finishStageTrace(&out, &primary, trace)
	describeStage("review", []byte(`{"run_id":"abcdefghijklmnop"}`), &out, &primary)
	if out.CommittedStatus != StatusRecorded || !out.DiagnosticsIncomplete || out.Status != "review_failed" || out.RunID != "abcdefghijklmnop" || !errors.Is(primary, context.DeadlineExceeded) || reviewer.Classify(primary) != reviewer.TimedOut {
		t.Fatalf("lost outcome/cause: %+v %v", out, primary)
	}
}

func TestFixtureFinalizationNeverReportsRealPublication(t *testing.T) {
	t.Setenv("MAR_FIXTURE_MODE", "1")
	raw := []byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}],"fixture":true,"skip_github":true}`)
	out, err := Finalize(context.Background(), raw, Host{Store: &failStore{err: errors.New("fixture storage failure")}})
	if err == nil || out.Publication != "skipped_fixture" || out.Stage != "finalize" {
		t.Fatalf("false fixture publication: %+v %v", out, err)
	}
}
