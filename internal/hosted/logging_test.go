package hosted

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/smithy-go"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// captureServiceFailures installs the production JSON logger into a buffer and
// returns the service_failure records logged so far.
func captureServiceFailures(t *testing.T) func() []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&buf, "hosted"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return func() []map[string]any {
		var records []map[string]any
		for _, line := range bytes.Split(buf.Bytes(), []byte("\n")) {
			var record map[string]any
			if json.Unmarshal(line, &record) == nil && record["msg"] == "service_failure" {
				records = append(records, record)
			}
		}
		return records
	}
}

// A failed hosted-auth AWS call is logged with the attempt it belongs to,
// including the stop call made after the caller's wait failed.
func TestAuthenticateServiceFailuresCarryAttemptCorrelation(t *testing.T) {
	records := captureServiceFailures(t)
	throttled := &smithy.GenericAPIError{Code: "ThrottlingException", Message: "sensitive SDK text"}
	api := &fakeECS{describeErr: throttled, stopErr: throttled, run: &ecs.RunTaskOutput{Tasks: []ecstypes.Task{{TaskArn: aws.String("arn:task")}}}}
	var attemptID string
	err := Authenticate(context.Background(), AuthOptions{Provider: reviewer.Codex, Stdout: io.Discard, Progress: func(id, _ string) { attemptID = id }},
		Clients{Barrier: openAdmission{}, ECS: api, SSM: &hostedSSM{values: map[string]string{}}}, testAuthOutputs())
	if err == nil || attemptID == "" {
		t.Fatalf("err=%v attempt=%q", err, attemptID)
	}
	if got := AuthFailureReason(err); got != "task_observation_failed" {
		t.Fatalf("failure reason=%q", got)
	}
	got := records()
	operations := map[string]bool{}
	for _, record := range got {
		operations[record["aws_operation"].(string)] = true
		if record["attempt_id"] != attemptID || record["provider"] != reviewer.Codex || record["task_arn"] != "arn:task" {
			t.Fatalf("uncorrelated service failure: %v", record)
		}
	}
	if !operations["DescribeTasks"] || !operations["StopTask"] {
		t.Fatalf("records=%v", got)
	}
	// The primary cause leads; the stop failure is appended.
	if detail := reviewer.FailureMessage(err); detail != err.Error() || !bytes.HasPrefix([]byte(detail), []byte("hosted auth task could not be described: ")) || !bytes.Contains([]byte(detail), []byte("; stop also failed: hosted auth task could not be stopped: ")) {
		t.Fatalf("detail=%q", detail)
	}
}

func TestStartServiceFailureCarriesRunID(t *testing.T) {
	records := captureServiceFailures(t)
	cause := &smithy.GenericAPIError{Code: "ThrottlingException", Message: "sensitive SDK text"}
	var out bytes.Buffer
	started, err := startWithAdmission(context.Background(), StartOptions{Bucket: "mar-dev-bucket", Fixture: true, Stdout: &out}, Clients{SFN: &fakeSFN{startErr: cause}}, Outputs{FixtureStateMachineArn: "arn:fixture", Bucket: "mar-dev-bucket"})
	if err == nil {
		t.Fatal("failed start succeeded")
	}
	var input ExecutionInput
	raw := bytes.TrimPrefix(out.Bytes(), []byte("fixture execution input:\n"))
	if json.Unmarshal(bytes.SplitN(raw, []byte("\n"), 2)[0], &input) != nil || input.RunID == "" {
		t.Fatalf("stdout=%s", out.String())
	}
	// The caller gets the minted run ID to correlate its own failure record,
	// and nothing that claims an execution started.
	if started.RunID != input.RunID || started.ARN != "" {
		t.Fatalf("started=%+v run_id=%q", started, input.RunID)
	}
	got := records()
	if len(got) != 1 || got[0]["aws_operation"] != "StartExecution" || got[0]["run_id"] != input.RunID || got[0]["level"] != "ERROR" {
		t.Fatalf("records=%v", got)
	}
}
