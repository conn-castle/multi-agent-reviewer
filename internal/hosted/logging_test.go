package hosted

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/aws/smithy-go"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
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
