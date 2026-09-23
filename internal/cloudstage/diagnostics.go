package cloudstage

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/finalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// finishStageTrace records a failure to retain stage timing evidence. The
// stage's own result is authoritative: a stage that completed (committed its
// result, or had nothing to commit) stays successful with
// diagnostics_incomplete, and the ERROR stage_timing_storage_failed record
// names the missing evidence. Failing committed work would misreport a real
// result. A stage that already failed keeps its primary failure.
func finishStageTrace(out *Outcome, runErr *error, trace *telemetry.Trace) {
	traceErr := trace.Finish()
	if traceErr == nil {
		return
	}
	out.DiagnosticsIncomplete = true
	if *runErr == nil {
		return
	}
	if out.Status == StatusRecorded {
		out.CommittedStatus = StatusRecorded
	}
	*runErr = reviewer.WithSecondary(*runErr, traceErr)
	out.Status = StatusFinalizerFailed
}

// A safe fallback survives S3 diagnostic failure. Never serialize an arbitrary
// error chain, request, environment, native stream or response body here.
func describeStage(stage string, raw []byte, out *Outcome, runErr *error) {
	identity := stageIdentity(raw)
	out.RunID = identity.RunID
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
	// A finalize.Error message already includes its GitHub request detail;
	// replacing it with the request alone would drop the finalizer's reason.
	var request *githubcli.RequestError
	var finalizer *finalize.Error
	if !previous.DiagnosticsIncomplete && errors.As(*runErr, &request) && !errors.As(*runErr, &finalizer) {
		out.Message = request.Error()
	}
	var exitCode any
	if out.ExitCode != nil {
		exitCode = *out.ExitCode
	}
	attrs := []any{"run_id", out.RunID, "stage", out.Stage, "status", out.Status, "committed_status", out.CommittedStatus,
		"classification", out.Classification, "provider", out.Provider, "phase", out.Phase, "message", out.Message,
		"exit_code", exitCode, "signal", out.Signal, "diagnostics_incomplete", out.DiagnosticsIncomplete,
		"publication", out.Publication, "history", out.History, "error_types", errorTypes(*runErr)}
	for _, id := range [][2]string{{"reviewer_id", identity.ReviewerKey}, {"attempt_id", identity.ProviderAttemptID}, {"normalization_attempt_id", identity.NormalizationAttemptID}} {
		if id[1] != "" {
			attrs = append(attrs, id[0], id[1])
		}
	}
	slog.Error("stage_failure", attrs...)
}

// errorTypes names the dynamic types in err's chain (depth first, including
// joined errors), never their text, so an unauthored failure stays diagnosable.
func errorTypes(err error) []string {
	const limit = 8
	var types []string
	var walk func(error)
	walk = func(e error) {
		for e != nil && len(types) < limit {
			types = append(types, fmt.Sprintf("%T", e))
			switch u := e.(type) {
			case interface{ Unwrap() []error }:
				for _, child := range u.Unwrap() {
					walk(child)
				}
				return
			case interface{ Unwrap() error }:
				e = u.Unwrap()
			default:
				return
			}
		}
	}
	walk(err)
	return types
}

// stageCorrelation is the validated identity a stage request carries. Each
// field is kept only when valid, so a malformed request never puts arbitrary
// text into stage_failure.
type stageCorrelation struct {
	RunID, ReviewerKey, ProviderAttemptID, NormalizationAttemptID string
}

func stageIdentity(raw []byte) stageCorrelation {
	var request struct {
		RunID                  string `json:"run_id"`
		Provider               string `json:"provider"`
		ReviewerID             string `json:"reviewer_id"`
		ProviderAttemptID      string `json:"provider_attempt_id"`
		NormalizationAttemptID string `json:"normalization_attempt_id"`
	}
	var out stageCorrelation
	if json.Unmarshal(raw, &request) != nil {
		return out
	}
	valid := func(id string) string {
		if artifacts.ValidID(id) {
			return id
		}
		return ""
	}
	out.RunID, out.ProviderAttemptID, out.NormalizationAttemptID = valid(request.RunID), valid(request.ProviderAttemptID), valid(request.NormalizationAttemptID)
	if manifests.ValidReviewerKey(request.Provider, request.ReviewerID) {
		out.ReviewerKey = request.ReviewerID
		if out.ReviewerKey == "" {
			out.ReviewerKey = request.Provider
		}
	}
	return out
}

func stageRunID(raw []byte) string {
	return stageIdentity(raw).RunID
}
