package cloudstage

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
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
func finishStageTrace(ctx context.Context, out *Outcome, runErr *error, trace *telemetry.Trace) {
	traceErr := trace.Finish(ctx)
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
	// Freeze the stage's specific primary diagnosis before joining a timing
	// failure. WithSecondary cannot infer a phase or safe message for an untyped
	// preparation/service error and would otherwise invent a generic one.
	*out = withFailureDetail(*out, *runErr)
	var classified *reviewer.Error
	if !errors.As(*runErr, &classified) {
		*runErr = &reviewer.Error{Classification: reviewer.Classify(*runErr), Reason: stageFailureReason(*out, *runErr), Phase: phaseOr(out.Phase, "execution"), Message: out.Message, Cause: *runErr}
	}
	*runErr = reviewer.WithSecondary(*runErr, traceErr)
	out.Status = StatusFinalizerFailed
}

// A safe fallback survives S3 diagnostic failure. Never serialize an arbitrary
// error chain, request, environment, native stream or response body here.
func describeStage(ctx context.Context, stage string, raw []byte, out *Outcome, runErr *error) {
	identity := stageIdentity(raw)
	out.RunID = identity.RunID
	out.Stage = stage
	if *runErr == nil {
		return
	}
	if out.Status == StatusFinalizerFailed && stage != "finalize" {
		out.Status = stage + "_failed"
	}
	// A secondary timing, evidence or cleanup failure must not relabel the
	// primary stage error. Ordinary joined causes stay part of the primary.
	primary := reviewer.PrimaryFailure(*runErr)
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
	// withFailureDetail retains a MAR-authored wrapper when it adds the
	// operation's meaning to GitHub's screened request diagnosis.
	var exitCode any
	if out.ExitCode != nil {
		exitCode = *out.ExitCode
	}
	attrs := []any{"run_id", out.RunID, "status", out.Status, "committed_status", out.CommittedStatus,
		"reason", stageFailureReason(*out, primary), "classification", out.Classification, "provider", out.Provider, "phase", out.Phase, "message", out.Message,
		"exit_code", exitCode, "signal", out.Signal, "diagnostics_incomplete", out.DiagnosticsIncomplete,
		"publication", out.Publication, "history", out.History, "error_types", artifacts.CauseTypes(*runErr),
		"deadline_exceeded", errors.Is(primary, context.DeadlineExceeded), "cancelled", errors.Is(primary, context.Canceled)}
	var githubFailure *githubcli.RequestError
	if errors.As(primary, &githubFailure) {
		attrs = append(attrs, "github_reason", githubFailure.Diagnostic.Reason, "github_status", githubFailure.Diagnostic.Status, "github_code", githubFailure.Diagnostic.Code)
	}
	if service, ok := artifacts.ServiceDetails(primary); ok {
		attrs = append(attrs, "service", service.Service, "operation", service.Operation, "error_code", service.Code, "http_status", service.HTTPStatus, "service_request_id", service.RequestID, "transport", service.Transport)
	}
	for _, id := range [][2]string{{"reviewer_id", identity.ReviewerKey}, {logctx.ProviderAttemptID, identity.ProviderAttemptID}, {"normalization_attempt_id", identity.NormalizationAttemptID}} {
		if id[1] != "" {
			attrs = append(attrs, id[0], id[1])
		}
	}
	slog.ErrorContext(ctx, "stage_failure", attrs...)
}

func stageFailureReason(out Outcome, err error) string {
	var classified *reviewer.Error
	if errors.As(err, &classified) && classified.Reason != "" {
		return classified.Reason
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "stage_deadline"
	}
	if errors.Is(err, context.Canceled) {
		return "task_canceled"
	}
	if out.Classification != "" {
		return out.Classification
	}
	if out.Phase != "" {
		return out.Phase + "_failed"
	}
	if out.Status != "" {
		return out.Status
	}
	return "stage_failed"
}

// stageCorrelation is the validated identity a stage request carries. Each
// field is kept only when valid, so a malformed request never puts arbitrary
// text into stage_failure.
type stageCorrelation struct {
	RunID, Provider, ReviewerKey, ProviderAttemptID, NormalizationAttemptID string
	SignInAttemptID                                                         string
}

// StageLogAttrs returns only validated request identities for diagnostics
// emitted by the command after the stage has returned.
func StageLogAttrs(raw []byte) []any {
	id := stageIdentity(raw)
	var attrs []any
	if id.RunID != "" {
		attrs = append(attrs, logctx.RunID, id.RunID)
	}
	if id.Provider != "" {
		attrs = append(attrs, "provider", id.Provider, "reviewer_id", id.ReviewerKey)
	}
	if id.ProviderAttemptID != "" {
		attrs = append(attrs, logctx.ProviderAttemptID, id.ProviderAttemptID)
	} else if id.SignInAttemptID != "" {
		attrs = append(attrs, "attempt_id", id.SignInAttemptID)
	}
	if id.NormalizationAttemptID != "" {
		attrs = append(attrs, "normalization_attempt_id", id.NormalizationAttemptID)
	}
	return attrs
}

func stageIdentity(raw []byte) stageCorrelation {
	var request struct {
		RunID                  string `json:"run_id"`
		Provider               string `json:"provider"`
		ReviewerID             string `json:"reviewer_id"`
		ProviderAttemptID      string `json:"provider_attempt_id"`
		AttemptID              string `json:"attempt_id"`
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
	if out.ProviderAttemptID == "" {
		out.SignInAttemptID = valid(request.AttemptID)
	}
	if manifests.ValidReviewerKey(request.Provider, request.ReviewerID) {
		out.Provider = request.Provider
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
