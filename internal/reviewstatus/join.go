package reviewstatus

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// JoinObservation is the gate's control-plane result, not native review output.
// Results holds one typed BranchResult per Map iteration. RawMessage allows
// malformed branch values to be diagnosed without logging them.
type JoinObservation struct {
	Decision string            `json:"decision"`
	Results  []json.RawMessage `json:"results"`
}

// branchObservation is one instance's join outcome. InvalidReason names why a
// branch value was rejected, so a workflow wiring bug (undecodable,
// identity_mismatch) is distinguishable from a status-contract violation
// (invalid_report_error, invalid_unreconciled_error, invalid_status_combination).
type branchObservation struct {
	Reconciliation    string
	Normalization     string
	ReportError       string
	UnreconciledError string
	InvalidReason     string
}

func invalidBranch(reason string) branchObservation {
	return branchObservation{Reconciliation: "invalid", Normalization: "invalid", InvalidReason: reason}
}

// observedBranch strictly decodes one workflow branch result for the expected
// selection. Anything else is "invalid"; it is never coerced to a status.
func observedBranch(raw json.RawMessage, p cloudstage.ProviderWork) branchObservation {
	var b BranchResult
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&b) != nil || decoder.More() {
		return invalidBranch("undecodable")
	}
	if b.ReviewerID != p.ReviewerKey() || b.Provider != p.Provider || b.ProviderAttemptID != p.ProviderAttemptID {
		return invalidBranch("identity_mismatch")
	}
	switch {
	case b.ReportError != "" && (b.Normalization != manifests.NormalizationFailed || !safeName(b.ReportError)):
		return invalidBranch("invalid_report_error")
	case b.UnreconciledError != "" && (b.Reconciliation != ReconciliationUnreconciled || !safeName(b.UnreconciledError)):
		return invalidBranch("invalid_unreconciled_error")
	case b.Reconciliation == ReconciliationRecorded && (b.Normalization == manifests.NormalizationRecorded || b.Normalization == manifests.NormalizationFailed || b.Normalization == manifests.NormalizationSkippedNativeFailure):
	case b.Reconciliation == ReconciliationUnreconciled && b.Normalization == manifests.NormalizationSkippedNativeFailure && b.ReportError == "":
	default:
		return invalidBranch("invalid_status_combination")
	}
	return branchObservation{Reconciliation: b.Reconciliation, Normalization: string(b.Normalization), ReportError: b.ReportError, UnreconciledError: b.UnreconciledError}
}

// normalizedDecision is the gate decision as retained; unknown values are invalid.
func normalizedDecision(decision string) string {
	if decision != "passed" && decision != "blocked" {
		return "invalid"
	}
	return decision
}

// logUnretainedJoin keeps the gate outcome visible when reporting stops before
// the join record can be retained. reason is a stable slug.
func logUnretainedJoin(ctx context.Context, arn string, observation *JoinObservation, reason string) {
	if observation == nil {
		return
	}
	attrs := []any{"execution_arn", logctx.ExecutionARN(arn), "decision", normalizedDecision(observation.Decision), "received_count", len(observation.Results), "reason", reason}
	// An out-of-scope request and a rejected canary target are refusals, not
	// lost evidence.
	if reason == "outside_workflow" || reason == "canary_target_rejected" {
		slog.InfoContext(ctx, "review_join_unretained", attrs...)
		return
	}
	slog.ErrorContext(ctx, "review_join_unretained", attrs...)
}

func (r Reporter) retainJoin(ctx context.Context, execution string, req cloudstage.PrepareRequest, observation JoinObservation) error {
	type instance struct {
		ReviewerID            string `json:"reviewer_id"`
		Provider              string `json:"provider"`
		AttemptID             string `json:"attempt_id"`
		Reconciliation        string `json:"reconciliation"`
		Normalization         string `json:"extraction"`
		ReportError           string `json:"extraction_report_error,omitempty"`
		UnreconciledError     string `json:"unreconciled_error,omitempty"`
		InvalidReason         string `json:"invalid_reason,omitempty"`
		Manifest              string `json:"manifest"`
		NormalizationManifest string `json:"extraction_manifest"`
	}
	decision := normalizedDecision(observation.Decision)
	// The gate checks only result type, count and reconciliation; an instance
	// the reporter cannot confirm is a contract failure even when it passed.
	degraded := decision != "passed"
	instances := make([]instance, 0, len(req.Providers))
	for i, p := range req.Providers {
		observed := branchObservation{Reconciliation: "missing", Normalization: "missing"}
		if i < len(observation.Results) {
			observed = observedBranch(observation.Results[i], p)
		}
		if observed.Reconciliation == "missing" || observed.InvalidReason != "" {
			degraded = true
		}
		// Each selection has its own attempt, including repeated providers.
		// Unreachable for a decoded execution input, which validates these
		// identities; kept so the gate decision is never silently lost.
		path, err := artifacts.RunKey(req.RunID, manifests.ProviderAttemptPath(p.Provider, p.ProviderAttemptID))
		var normalizationPath string
		if err == nil {
			normalizationPath, err = artifacts.RunKey(req.RunID, manifests.NormalizationAttemptPath(p.ReviewerKey(), req.ConsolidationAttemptID))
		}
		if err != nil {
			logUnretainedJoin(ctx, execution, &observation, "invalid_instance_identity")
			return &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "evidence", Message: "join evidence instance identity is invalid"}
		}
		instances = append(instances, instance{p.ReviewerKey(), p.Provider, p.ProviderAttemptID, observed.Reconciliation, observed.Normalization, observed.ReportError, observed.UnreconciledError, observed.InvalidReason, path, normalizationPath})
	}
	requestID := ""
	if invocation, ok := lambdacontext.FromContext(ctx); ok {
		requestID = invocation.AwsRequestID
	}
	body, err := json.Marshal(struct {
		Version   string     `json:"version"`
		Time      time.Time  `json:"time"`
		Execution string     `json:"execution_arn"`
		RunID     string     `json:"run_id"`
		RequestID string     `json:"lambda_request_id,omitempty"`
		Bucket    string     `json:"bucket"`
		Decision  string     `json:"decision"`
		Expected  int        `json:"expected_count"`
		Received  int        `json:"received_count"`
		Instances []instance `json:"instances"`
	}{"review-join.v2", time.Now().UTC(), execution, req.RunID, requestID, req.Bucket, decision, len(req.Providers), len(observation.Results), instances})
	if err != nil {
		logUnretainedJoin(ctx, execution, &observation, "encoding_failed")
		return &reviewer.Error{Classification: reviewer.ArtifactTransfer, Phase: "evidence", Message: "join evidence could not be encoded", Cause: err}
	}
	level := slog.LevelInfo
	if decision != "passed" {
		level = slog.LevelError
	} else if degraded {
		level = slog.LevelWarn
	}
	// Each join writes one review_join. Before an upload it is a slim line, so
	// a reporter that ends during the upload still leaves the decision; a
	// failed upload's own line then carries the document. With no upload,
	// review_join carries the document itself.
	logFull := func() {
		slog.Log(ctx, level, "review_join", "event", json.RawMessage(body))
	}
	if r.Evidence == nil {
		logFull()
		return nil
	}
	id, err := artifacts.NewID()
	if err != nil {
		logFull()
		return &reviewer.Error{Classification: reviewer.ArtifactTransfer, Phase: "evidence", Message: "join evidence identifier could not be minted", Cause: err}
	}
	size, hash := artifacts.HashBytes(body)
	key := "runs/" + req.RunID + "/status/join/" + id + ".json"
	attrs := []any{"run_id", req.RunID, "execution_arn", execution, "decision", decision,
		"expected_count", len(req.Providers), "received_count", len(observation.Results), "key", key}
	if id := logctx.Token(requestID); id != "" {
		attrs = append(attrs, logctx.LambdaRequestID, id)
	}
	slog.Log(ctx, level, "review_join", attrs...)
	if err := r.Evidence.PutImmutable(ctx, req.Bucket, key, bytes.NewReader(body), size, hash, "application/json"); err != nil {
		attrs := []any{"execution_arn", execution, "run_id", req.RunID, "key", key, "event", json.RawMessage(body), "error_type", fmt.Sprintf("%T", err)}
		if detail, ok := artifacts.ServiceDetails(err); ok {
			attrs = append(attrs, detail.LogAttr())
		}
		slog.ErrorContext(ctx, "review_join_storage_failed", attrs...)
		return &reviewer.Error{Classification: reviewer.ArtifactTransfer, Phase: "evidence", Message: "join evidence could not be retained", Cause: err}
	}
	return nil
}
