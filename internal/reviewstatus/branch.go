package reviewstatus

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/launchreconcile"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// NormalizationReport asks for one Map branch's typed normalization result after its
// normalization task ended. TaskFailure is the task's caught Step Functions error;
// when present, the orchestration failure is durably recorded first. Run and
// attempt identities come from the execution input, not this payload.
type NormalizationReport struct {
	ReviewerID        string                   `json:"reviewer_id"`
	Provider          string                   `json:"provider"`
	ProviderAttemptID string                   `json:"provider_attempt_id"`
	TaskFailure       *TaskFailure             `json:"task_failure,omitempty"`
	RetryProbe        *NormalizationRetryProbe `json:"retry_probe,omitempty"`
}

// StageRetryProbe binds an ECS task cause to its immutable workflow identity.
type StageRetryProbe struct {
	ClusterARN        string `json:"cluster_arn"`
	TaskDefinitionARN string `json:"task_definition_arn"`
	Image             string `json:"image"`
}

// NormalizationRetryProbe preserves the branch reporting wire contract.
type NormalizationRetryProbe = StageRetryProbe

// ConsolidationRetryProbe asks the same least-privileged host reader to prove
// a pre-start aggregate pull failure. Fixture flags are frozen by the workflow.
type ConsolidationRetryProbe struct {
	TaskFailure *TaskFailure    `json:"task_failure"`
	Task        StageRetryProbe `json:"task"`
	Fixture     bool            `json:"fixture"`
	SkipGitHub  bool            `json:"skip_github"`
}

func (r Reporter) consolidationRetry(ctx context.Context, req cloudstage.PrepareRequest, probe ConsolidationRetryProbe, result *Result) error {
	if probe.TaskFailure == nil {
		return &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "report", Message: "consolidation retry probe requires a task failure"}
	}
	raw, retry := launchreconcile.PrestartPullRequest(probe.TaskFailure.Error, probe.TaskFailure.Cause, launchreconcile.PullTaskIdentity{ClusterARN: probe.Task.ClusterARN, TaskDefinitionARN: probe.Task.TaskDefinitionARN, Image: probe.Task.Image})
	if retry {
		request, err := cloudstage.DecodeConsolidate(raw)
		retry = err == nil && request.RunID == req.RunID && request.Bucket == req.Bucket && request.Repository == req.Repository && request.PullNumber == req.PullNumber && request.ConsolidationAttemptID == req.ConsolidationAttemptID && request.Fixture == probe.Fixture && request.SkipGitHub == probe.SkipGitHub && request.Recovery == nil
		retry = retry && aggregateInputMatches(req, request.StoredInputPath, request.StoredInput, request.Providers, probe.Fixture)
	}
	if retry {
		slog.DebugContext(ctx, "normalization_prestart_pull_retry", "run_id", req.RunID, "normalization_attempt_id", req.ConsolidationAttemptID, "task_arn", causeTaskARN(probe.TaskFailure.Cause))
	}
	*result = Result{RunID: req.RunID, ConsolidationRetry: &retry}
	return nil
}

// PublicationRetryProbe uses the same frozen task and fixture identity as normalization.
type PublicationRetryProbe = ConsolidationRetryProbe

func (r Reporter) publicationRetry(ctx context.Context, req cloudstage.PrepareRequest, probe PublicationRetryProbe, result *Result) error {
	if probe.TaskFailure == nil {
		return &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "report", Message: "publication retry probe requires a task failure"}
	}
	raw, retry := launchreconcile.PrestartPullRequest(probe.TaskFailure.Error, probe.TaskFailure.Cause, launchreconcile.PullTaskIdentity{ClusterARN: probe.Task.ClusterARN, TaskDefinitionARN: probe.Task.TaskDefinitionARN, Image: probe.Task.Image})
	if retry {
		request, err := cloudstage.DecodePublish(raw)
		retry = err == nil && request.RunID == req.RunID && request.Bucket == req.Bucket && request.Repository == req.Repository && request.PullNumber == req.PullNumber && request.ConsolidationAttemptID == req.ConsolidationAttemptID && request.Fixture == probe.Fixture && request.SkipGitHub == probe.SkipGitHub && request.Recovery == nil && aggregateInputMatches(req, request.StoredInputPath, request.StoredInput, request.Providers, probe.Fixture)
	}
	if retry {
		slog.DebugContext(ctx, "finalization_prestart_pull_retry", "run_id", req.RunID, "normalization_attempt_id", req.ConsolidationAttemptID, "task_arn", causeTaskARN(probe.TaskFailure.Cause))
	}
	*result = Result{RunID: req.RunID, PublicationRetry: &retry}
	return nil
}

// aggregateInputMatches binds the recovery generation's immutable stored object,
// or every fixture instance identity, without loading mutable artifact state.
func aggregateInputMatches(req cloudstage.PrepareRequest, path string, stored *manifests.FixedObjectIdentity, providers []cloudstage.ProviderWork, fixture bool) bool {
	if path != req.StoredInputPath {
		return false
	}
	if req.StoredInput != nil {
		return reflect.DeepEqual(stored, req.StoredInput) && len(providers) == 0
	}
	return fixture && stored == nil && reflect.DeepEqual(providers, req.Providers)
}

// TaskFailure is a caught Step Functions task error name and cause.
type TaskFailure struct {
	Error string `json:"error"`
	Cause string `json:"cause"`
}

// Native reconciliation and normalization are separate typed outcomes: an
// normalization failure is never reported as a native reconciliation failure.
const (
	ReconciliationRecorded     = "recorded"
	ReconciliationUnreconciled = "unreconciled"
)

// BranchResult is one Map iteration's typed result. ReportError names the
// reporting failure when the workflow could not obtain a derived status.
// UnreconciledError is the Step Functions error name (never its Cause) that
// left an unreconciled branch without a canonical native outcome.
type BranchResult struct {
	ReviewerID        string                        `json:"reviewer_id"`
	Provider          string                        `json:"provider"`
	ProviderAttemptID string                        `json:"provider_attempt_id"`
	Reconciliation    string                        `json:"reconciliation"`
	Normalization     manifests.NormalizationStatus `json:"extraction"`
	ReportError       string                        `json:"extraction_report_error,omitempty"`
	UnreconciledError string                        `json:"unreconciled_error,omitempty"`
}

// BranchIdentity names one Map branch; run and attempt identities are checked
// against the trusted execution input.
type BranchIdentity struct {
	ReviewerID        string `json:"reviewer_id"`
	Provider          string `json:"provider"`
	ProviderAttemptID string `json:"provider_attempt_id"`
}

// NativeOutcome is a branch's verified native review outcome: success or
// failed. Only a committed failure lets the workflow skip Normalize.
type NativeOutcome struct {
	BranchIdentity
	Outcome string `json:"outcome"`
}

func branchOf(req cloudstage.PrepareRequest, id BranchIdentity) (cloudstage.ProviderWork, bool) {
	for _, p := range req.Providers {
		if p.ReviewerKey() == id.ReviewerID && p.Provider == id.Provider && p.ProviderAttemptID == id.ProviderAttemptID {
			return p, true
		}
	}
	return cloudstage.ProviderWork{}, false
}

// nativeOutcome applies the normalization stage's rule to one branch. An attempt
// that cannot be verified yields no outcome: the workflow then runs the
// normalization task, whose own guard classifies it.
func (r Reporter) nativeOutcome(ctx context.Context, req cloudstage.PrepareRequest, branch cloudstage.ProviderWork) *NativeOutcome {
	if r.Evidence == nil {
		return nil
	}
	loaded, err := stage.LoadProviderAttempts(ctx, r.Evidence, req.Bucket, req.RunID, []stage.ProviderAttemptIdentity{{ReviewerID: branch.ReviewerID, Provider: branch.Provider, AttemptID: branch.ProviderAttemptID}})
	if err != nil {
		slog.WarnContext(ctx, "review_native_outcome_unverified", "run_id", req.RunID, "reviewer_id", branch.ReviewerKey(), "provider", branch.Provider,
			"provider_attempt_id", branch.ProviderAttemptID, "detail", reviewer.FailureMessage(err))
		return nil
	}
	outcome := "success"
	if stage.AllProvidersFailed(loaded) {
		outcome = "failed"
	}
	return &NativeOutcome{BranchIdentity: BranchIdentity{ReviewerID: branch.ReviewerKey(), Provider: branch.Provider, ProviderAttemptID: branch.ProviderAttemptID}, Outcome: outcome}
}

// reportBranch derives the typed result from artifacts. The payload identity
// must name a branch of this execution; run and attempt identities come from
// the trusted execution input.
func (r Reporter) reportBranch(ctx context.Context, arn string, req cloudstage.PrepareRequest, report NormalizationReport, result *Result) error {
	branch, found := branchOf(req, BranchIdentity{ReviewerID: report.ReviewerID, Provider: report.Provider, ProviderAttemptID: report.ProviderAttemptID})
	if !found {
		return &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "report", Message: "normalization report does not name a branch of this execution"}
	}
	if r.Evidence == nil {
		return &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "report", Message: "normalization reporting requires the artifact store"}
	}
	ctx = telemetry.Reviewer(ctx, branch.Provider, branch.ReviewerKey(), branch.ProviderAttemptID)
	ctx = logctx.With(ctx, "provider_attempt_id", branch.ProviderAttemptID, "normalization_attempt_id", req.ConsolidationAttemptID)
	if probe := report.RetryProbe; probe != nil {
		if report.TaskFailure == nil {
			return &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "report", Message: "normalization retry probe requires a task failure"}
		}
		retry := launchreconcile.RetryableNormalizationPull(report.TaskFailure.Error, report.TaskFailure.Cause, launchreconcile.NormalizationPullFailure{
			RunID: req.RunID, Bucket: req.Bucket, Provider: branch.Provider, ReviewerID: branch.ReviewerKey(),
			ProviderAttemptID: branch.ProviderAttemptID, ConsolidationAttemptID: req.ConsolidationAttemptID,
			ClusterARN: probe.ClusterARN, TaskDefinitionARN: probe.TaskDefinitionARN, Image: probe.Image,
		})
		if retry {
			slog.DebugContext(ctx, "extraction_prestart_pull_retry", "run_id", req.RunID, "reviewer_id", branch.ReviewerKey(), "provider", branch.Provider, "provider_attempt_id", branch.ProviderAttemptID, "normalization_attempt_id", req.ConsolidationAttemptID, "task_arn", causeTaskARN(report.TaskFailure.Cause))
		}
		*result = Result{RunID: req.RunID, NormalizationRetry: &retry}
		return nil
	}
	var recordErr error
	taskARN := ""
	if f := report.TaskFailure; f != nil {
		taskARN = causeTaskARN(f.Cause)
		logctx.Phase(ctx, "commit_extraction_failure", logctx.TaskARN, logctx.LogTaskARN(taskARN))
		finish := telemetry.Start(ctx, "record_extraction_failure")
		_, recordErr = stage.RecordNormalizationLaunchFailure(ctx, r.Evidence, nil, stage.NormalizationLaunchFailure{
			Identity: stage.NormalizationIdentity{RunID: req.RunID, ReviewerID: branch.ReviewerID, Provider: branch.Provider, ProviderAttemptID: branch.ProviderAttemptID, ConsolidationAttemptID: req.ConsolidationAttemptID},
			Bucket:   req.Bucket, ExecutionARN: arn, TaskARN: taskARN, Error: f.Error, Cause: f.Cause,
		})
		finish(recordErr)
	}
	logctx.Phase(ctx, "verify_extraction_evidence")
	finish := telemetry.Start(ctx, "derive_extraction_status")
	run, err := stage.LoadRunManifest(ctx, r.Evidence, req.Bucket, req.RunID)
	var state normalizationState
	if err == nil {
		state, err = r.deriveNormalization(ctx, req.Bucket, run, branch, req.ConsolidationAttemptID)
	} else {
		err = evidenceFailure("run manifest could not be verified", err)
	}
	finish(err)
	attrs := []any{"run_id", req.RunID, "reviewer_id", branch.ReviewerKey(), "provider", branch.Provider, "provider_attempt_id", branch.ProviderAttemptID,
		"normalization_attempt_id", req.ConsolidationAttemptID, "task_failure", report.TaskFailure != nil, "task_arn", taskARN,
		"failure_recorded", report.TaskFailure != nil && recordErr == nil, "extraction", state.status, "reason", state.reason, "classification", state.class}
	if report.TaskFailure != nil && safeName(report.TaskFailure.Error) {
		attrs = append(attrs, "workflow_error", report.TaskFailure.Error)
	}
	if recordErr != nil {
		attrs = append(attrs, "record_failure", reviewer.FailureMessage(recordErr))
	}
	if err != nil {
		slog.ErrorContext(ctx, "review_extraction_branch", append(attrs, "derivation_failed", true)...)
		return joinFailures(recordErr, err)
	}
	// A failed native review has no normalization to record; otherwise an
	// unrecorded orchestration failure must stay a visible reporting error.
	if recordErr != nil && state.status != manifests.NormalizationSkippedNativeFailure {
		slog.ErrorContext(ctx, "review_extraction_branch", attrs...)
		return recordErr
	}
	level := slog.LevelDebug
	switch state.status {
	case manifests.NormalizationFailed:
		level = slog.LevelWarn
	case manifests.NormalizationSkippedNativeFailure:
		level = slog.LevelInfo
	}
	if state.manifest != nil && state.manifest.Failure != "" {
		attrs = append(attrs, "failure", state.manifest.Failure)
	}
	slog.Log(ctx, level, "review_extraction_branch", attrs...)
	*result = Result{RunID: req.RunID, Branch: &BranchResult{ReviewerID: report.ReviewerID, Provider: branch.Provider, ProviderAttemptID: branch.ProviderAttemptID, Reconciliation: ReconciliationRecorded, Normalization: state.status}}
	return nil
}

type normalizationState struct {
	status manifests.NormalizationStatus
	reason string // stage load failure reason
	class  string // Check outcome class; "missing" is resolved against workflow state
	// manifest is the decoded normalization record, for its safe diagnostics only.
	manifest *manifests.NormalizationAttempt
}

// deriveNormalization applies the one canonical rule: native failure skips
// normalization; otherwise only a record that passes stage.LoadNormalization is
// recorded. Missing, failed, invalid or uncommitted records are failed. A
// storage failure while reading the record is an error, so the report is
// retried instead of recording a failed Normalize attempt.
func (r Reporter) deriveNormalization(ctx context.Context, bucket string, run stage.LoadedRun, p cloudstage.ProviderWork, consolidationAttemptID string) (normalizationState, error) {
	if r.Evidence == nil {
		return normalizationState{}, failure.New("artifact store is not configured")
	}
	loaded, err := stage.LoadProviderAttempts(ctx, r.Evidence, bucket, run.Manifest.RunID, []stage.ProviderAttemptIdentity{{ReviewerID: p.ReviewerID, Provider: p.Provider, AttemptID: p.ProviderAttemptID}})
	if err != nil {
		return normalizationState{}, evidenceFailure("provider attempt could not be verified", err)
	}
	if loaded[0].Manifest.Outcome != "success" {
		return normalizationState{status: manifests.NormalizationSkippedNativeFailure, class: string(manifests.NormalizationSkippedNativeFailure)}, nil
	}
	key, keyErr := artifacts.RunKey(run.Manifest.RunID, manifests.NormalizationAttemptPath(p.ReviewerKey(), consolidationAttemptID))
	if keyErr == nil {
		// Before Normalize runs, absence is the normal state here. Under the
		// status role's prefix-conditioned ListBucket grant, S3 answers an
		// absent key's GetObject with 403, which the store logs as an ERROR
		// service_failure, so absence is proven by the exact-key probe first.
		// A denied probe is a failure, never absence.
		found, probed, err := artifacts.ProbeExists(ctx, r.Evidence, bucket, key)
		if err != nil {
			return normalizationState{}, evidenceFailure("normalization manifest existence could not be checked", err)
		}
		if probed && !found {
			return normalizationState{status: manifests.NormalizationFailed, reason: stage.NormalizationMissing, class: "missing"}, nil
		}
	}
	normalization, err := stage.LoadNormalization(ctx, r.Evidence, bucket, run, loaded[0], consolidationAttemptID)
	if err == nil {
		return normalizationState{status: manifests.NormalizationRecorded, class: "success", manifest: &normalization.Manifest}, nil
	}
	var failed *stage.NormalizationLoadError
	if !errors.As(err, &failed) {
		return normalizationState{}, err
	}
	if failed.Reason == stage.NormalizationTransfer {
		// A storage failure says nothing about the record: it is a
		// retryable reporting error, never a failed or invalid Normalize attempt.
		return normalizationState{}, &reviewer.Error{Classification: reviewer.ArtifactTransfer, Phase: "evidence", Message: "normalization record could not be read from storage", Cause: err}
	}
	state := normalizationState{status: manifests.NormalizationFailed, reason: failed.Reason}
	switch failed.Reason {
	case stage.NormalizationMissing:
		state.class = "missing"
	case stage.NormalizationNotOK:
		state.class = string(failed.Classification)
		var raw bytes.Buffer
		if keyErr == nil {
			if _, _, err := r.Evidence.GetExact(ctx, bucket, key, &raw, artifacts.MaxManifestBytes); err == nil {
				if m, err := manifests.DecodeNormalizationAttempt(raw.Bytes()); err == nil {
					state.manifest = &m
				}
			}
		}
	default:
		state.class = "invalid_manifest"
	}
	return state, nil
}

// causeTaskARN retains only a well-formed ECS task ARN from a JSON task cause.
func causeTaskARN(cause string) string {
	var task struct {
		TaskARN string `json:"TaskArn"`
	}
	if json.Unmarshal([]byte(cause), &task) != nil || logctx.ECSTaskARN(task.TaskARN) == "" {
		return ""
	}
	return task.TaskARN
}

func safeName(s string) bool {
	return len(s) > 0 && len(s) <= 128 && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-')
	}) < 0
}

// fidelityWarnings verifies the protected warnings record of a successful
// consolidation against its manifest identity. It returns an outcome class; a
// missing or corrupt record fails. The record may exceed the status read
// limit, so it is read through the artifact store with its own bound.
func (r Reporter) fidelityWarnings(ctx context.Context, bucket string, m manifests.ConsolidationAttempt) (manifests.FidelityWarnings, string, error) {
	if r.Evidence == nil {
		return manifests.FidelityWarnings{}, "artifact_transfer_failed", failure.New("fidelity warnings could not be read: artifact store is not configured")
	}
	key, err := artifacts.RunKey(m.RunID, manifests.ConsolidationWarningsPath(m.ConsolidationAttemptID))
	if err != nil || m.Warnings.Path != manifests.ConsolidationWarningsName {
		return manifests.FidelityWarnings{}, "invalid_manifest", nil
	}
	// Under a prefix-conditioned ListBucket grant, S3 answers an absent key's
	// GetObject with 403, so absence is proven by the exact-key probe first.
	// A denied probe is a failure, never absence.
	found, probed, err := artifacts.ProbeExists(ctx, r.Evidence, bucket, key)
	if err != nil {
		return manifests.FidelityWarnings{}, "artifact_transfer_failed", err
	}
	if probed && !found {
		return manifests.FidelityWarnings{}, "missing_outcome", nil
	}
	var raw bytes.Buffer
	size, sum, err := r.Evidence.GetExact(ctx, bucket, key, &raw, manifests.MaxWarningsBytes)
	if artifacts.IsNotFound(err) {
		return manifests.FidelityWarnings{}, "missing_outcome", nil
	}
	if err != nil {
		return manifests.FidelityWarnings{}, "artifact_transfer_failed", err
	}
	doc, err := manifests.DecodeFidelityWarnings(raw.Bytes())
	if err != nil || size != m.Warnings.SizeBytes || sum != m.Warnings.SHA256 || doc.RunID != m.RunID || doc.ConsolidationAttemptID != m.ConsolidationAttemptID {
		return manifests.FidelityWarnings{}, "invalid_manifest", nil
	}
	return doc, "success", nil
}

const maxListedWarnings = 20

// writeWarnings shows advisory warnings by identity only. Reasons and source
// text stay in the protected artifact, never in the Check or logs.
func writeWarnings(summary *strings.Builder, run prepare.Manifest, runID string, doc manifests.FidelityWarnings) {
	if len(doc.Warnings) == 0 {
		return
	}
	fmt.Fprintf(summary, "- **Fidelity warnings:** %d advisory; the review was published normally. A model judged that these normalized comments may differ in meaning from their source; they are not verified defects.\n", len(doc.Warnings))
	for i, w := range doc.Warnings {
		if i == maxListedWarnings {
			fmt.Fprintf(summary, "  - …and %d more.\n", len(doc.Warnings)-maxListedWarnings)
			break
		}
		role := "grouped duplicate, not the published comment"
		if w.Selected {
			role = "published comment"
		}
		key := manifests.ReviewerKey(w.Provider, w.ReviewerID)
		fmt.Fprintf(summary, "  - Finding %s from %s: %s.\n", findings.EscapeMarkdown(w.FindingID), findings.EscapeMarkdown(run.ReviewerDisplay(key)), role)
	}
	fmt.Fprintf(summary, "  Reasons and source evidence are retained privately for run `%s`; ask the operator to inspect them.\n", runID)
}
