package cloudstage

import (
	"encoding/json"
	"errors"
	"log"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func finishStageTrace(out *Outcome, runErr *error, trace *telemetry.Trace) {
	traceErr := trace.Finish()
	if traceErr == nil {
		return
	}
	if out.Status == StatusRecorded {
		out.CommittedStatus = StatusRecorded
	}
	out.DiagnosticsIncomplete = true
	*runErr = reviewer.WithSecondary(*runErr, traceErr)
	out.Status = StatusFinalizerFailed
}

// A safe fallback survives S3 diagnostic failure. Never serialize an arbitrary
// error chain, request, environment, native stream or response body here.
func describeStage(stage string, raw []byte, out *Outcome, runErr *error) {
	out.RunID = stageRunID(raw)
	out.Stage = stage
	if *runErr == nil {
		return
	}
	if out.Status == StatusFinalizerFailed && stage != "finalize" {
		out.Status = stage + "_failed"
	}
	previous := *out
	*out = withFailureDetail(*out, *runErr)
	if previous.DiagnosticsIncomplete {
		if previous.Classification != "" {
			out.Classification = previous.Classification
		}
		if previous.Message != "" {
			out.Message, out.Phase, out.ExitCode, out.Signal = previous.Message, previous.Phase, previous.ExitCode, previous.Signal
		}
	}
	var request *githubcli.RequestError
	if !previous.DiagnosticsIncomplete && errors.As(*runErr, &request) {
		out.Message = request.Error()
	}
	body, _ := json.Marshal(struct {
		Event   string  `json:"event"`
		Outcome Outcome `json:"outcome"`
	}{"stage_failure", *out})
	log.Print(string(body))
}

func stageRunID(raw []byte) string {
	var identity struct {
		RunID string `json:"run_id"`
	}
	if json.Unmarshal(raw, &identity) == nil && artifacts.ValidID(identity.RunID) {
		return identity.RunID
	}
	return ""
}
