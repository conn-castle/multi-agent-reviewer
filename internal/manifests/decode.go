package manifests

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

const maxManifestBytes = 1 << 20

var classifications = map[string]struct{}{
	string(reviewer.Success):                {},
	string(reviewer.InvalidRequest):         {},
	string(reviewer.AuthenticationRequired): {},
	string(reviewer.LaunchFailed):           {},
	string(reviewer.NativeFailed):           {},
	string(reviewer.UsageLimit):             {},
	string(reviewer.InvalidOutput):          {},
	string(reviewer.CredentialDetected):     {},
	string(reviewer.TimedOut):               {},
	string(reviewer.Cancelled):              {},
	ClassificationArtifactTransfer:          {},
}

// DecodeJSON decodes exactly one JSON document and rejects unknown fields.
func DecodeJSON(data []byte, dest any) error {
	return decodeJSONLimit(data, dest, maxManifestBytes)
}

func decodeJSONLimit(data []byte, dest any, limit int64) error {
	if int64(len(data)) > limit {
		return fmt.Errorf("manifest exceeds size limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dest); err != nil {
		return fmt.Errorf("manifest is not JSON")
	}
	var extra json.RawMessage
	err := decoder.Decode(&extra)
	switch {
	case errors.Is(err, io.EOF):
		return nil
	case err == nil:
		return fmt.Errorf("manifest is not exactly one JSON document")
	default:
		return fmt.Errorf("manifest is not exactly one JSON document")
	}
}

// DecodeProviderAttempt strictly decodes and validates a provider attempt manifest.
func DecodeProviderAttempt(data []byte) (ProviderAttempt, error) {
	var manifest ProviderAttempt
	if err := DecodeJSON(data, &manifest); err != nil {
		return ProviderAttempt{}, err
	}
	if err := validateProviderAttempt(manifest, false); err != nil {
		return ProviderAttempt{}, err
	}
	return manifest, nil
}

// DecodeConsolidationAttempt strictly decodes and validates a consolidation attempt manifest.
func DecodeConsolidationAttempt(data []byte) (ConsolidationAttempt, error) {
	var manifest ConsolidationAttempt
	if err := DecodeJSON(data, &manifest); err != nil {
		return ConsolidationAttempt{}, err
	}
	if manifest.ExecutionEvidence != nil {
		return ConsolidationAttempt{}, fmt.Errorf("legacy consolidation manifest contains inline evidence")
	}
	if err := validateConsolidationAttempt(manifest); err != nil {
		return ConsolidationAttempt{}, err
	}
	return manifest, nil
}

func validateProviderAttempt(m ProviderAttempt, result bool) error {
	if m.ReviewerID != "" && !reviewsettings.ValidInstanceID(m.ReviewerID) {
		return fmt.Errorf("reviewer instance identity is invalid")
	}
	if utf8.RuneCountInString(m.ReviewerLabel) > 100 || strings.ContainsAny(m.ReviewerLabel, "\r\n") {
		return fmt.Errorf("reviewer instance label is invalid")
	}
	if m.ReviewIntensity != "" && (m.Provider != reviewer.Claude || (m.ReviewIntensity != "low" && m.ReviewIntensity != "medium" && m.ReviewIntensity != "high")) {
		return fmt.Errorf("reviewer intensity is invalid")
	}
	if len(m.Failure) > 2048 || !reviewer.SafeDiagnostic([]byte(m.Failure)) || reviewer.ContainsCredential([]byte(m.Failure)) {
		return fmt.Errorf("unsafe provider failure detail")
	}
	if m.SchemaVersion != ProviderAttemptSchema {
		return fmt.Errorf("provider attempt schema is invalid")
	}
	if (m.RecordedBy == "") != (m.LaunchEvidence == nil) {
		return fmt.Errorf("provider launch provenance is incomplete")
	}
	if m.RecordedBy != "" {
		if m.RecordedBy != "orchestration" || m.Outcome != "failed" || m.Classification != string(reviewer.LaunchFailed) || m.ExecutionEvidence != nil || m.NativeOutput != nil || m.DiscardedNativeOutput != nil {
			return fmt.Errorf("provider launch provenance is invalid")
		}
		if m.LaunchEvidence == nil || m.LaunchEvidence.SizeBytes < 1 || m.LaunchEvidence.SizeBytes > artifacts.MaxManifestBytes || !artifacts.ValidSHA256(m.LaunchEvidence.SHA256) {
			return fmt.Errorf("provider launch evidence identity is invalid")
		}
		step := strings.TrimSuffix(ProviderAttemptPath(m.Provider, m.ProviderAttemptID), "/manifest.json")
		if result {
			step = ReviewPrefix(m.Provider, m.ReviewerKey(), m.ProviderAttemptID)
		}
		if _, err := providerLaunchAttempt(m.LaunchEvidence.Path, step); err != nil {
			return err
		}
	}
	if e := m.ExecutionEvidence; e != nil {
		if result {
			if e.Path != ReviewResultPath(m.Provider, m.ReviewerKey(), m.ProviderAttemptID) ||
				e.SizeBytes != 0 || e.SHA256 != "" || e.Complete != (e.Gap == "") {
				return fmt.Errorf("provider evidence status is invalid")
			}
		} else {
			step := strings.TrimSuffix(ProviderAttemptPath(m.Provider, m.ProviderAttemptID), "/manifest.json")
			parts, err := agentoutput.ValidateReference(step, e.Path, e.SHA256, e.SizeBytes, e.Complete, e.Gap)
			if err != nil || (!parts && e.Path != step+"/evidence/native/index.json") {
				return fmt.Errorf("provider evidence identity is invalid")
			}
			if e.SizeBytes < 0 || (e.SHA256 != "" && (!artifacts.ValidSHA256(e.SHA256) || e.SizeBytes < 1)) {
				return fmt.Errorf("provider evidence digest is invalid")
			}
			if e.Complete != (e.Gap == "") || (e.Complete && e.SHA256 == "") {
				return fmt.Errorf("provider evidence completeness is invalid")
			}
		}
	}
	if !artifacts.ValidID(m.RunID) || !artifacts.ValidID(m.ProviderAttemptID) {
		return fmt.Errorf("provider attempt identity is invalid")
	}
	if !reviewsettings.Known(m.Provider) {
		return fmt.Errorf("provider is invalid")
	}
	if !m.UnverifiedInput() && (m.Input.RunManifestPath != "run-manifest.json" ||
		!artifacts.ValidSHA256(m.Input.RunManifestSHA256) ||
		m.Input.RunManifestSizeBytes < 1) {
		return fmt.Errorf("provider attempt input identity is invalid")
	}
	if strings.TrimSpace(m.Model) == "" || strings.TrimSpace(m.Reasoning) == "" {
		return fmt.Errorf("provider attempt model is invalid")
	}
	if err := ValidateAttemptOutcome(m.Outcome, m.Classification); err != nil {
		return err
	}
	if err := validateTimes(m.StartedAt, m.CompletedAt, m.ElapsedMS); err != nil {
		return err
	}
	if m.CheckoutIntegrity != "" && m.CheckoutIntegrity != "clean" && m.CheckoutIntegrity != "mutated" && m.CheckoutIntegrity != "unknown" {
		return fmt.Errorf("checkout integrity is invalid")
	}
	switch m.Outcome {
	case "success":
		if m.NativeOutput == nil || m.DiscardedNativeOutput != nil {
			return fmt.Errorf("successful provider attempt is missing native output")
		}
		path := "native-output"
		if result {
			path = ""
		}
		if m.NativeOutput.Path != path || m.NativeOutput.SizeBytes < 1 || !artifacts.ValidSHA256(m.NativeOutput.SHA256) {
			return fmt.Errorf("provider native output identity is invalid")
		}
	case "failed":
		if m.NativeOutput != nil {
			return fmt.Errorf("failed provider attempt retained native output")
		}
		if m.Classification == string(reviewer.CredentialDetected) {
			if m.DiscardedNativeOutput == nil || !artifacts.ValidSHA256(m.DiscardedNativeOutput.SHA256) || m.DiscardedNativeOutput.Reason != string(reviewer.CredentialDetected) {
				return fmt.Errorf("credential-rejected provider attempt is missing discarded output identity")
			}
		} else if m.DiscardedNativeOutput != nil {
			return fmt.Errorf("provider attempt discarded output identity is invalid")
		}
	}
	return nil
}

// ProviderLaunchAttempt validates the canonical, run-relative launch evidence
// path and returns its bounded launch number. It accepts no path aliases.
func ProviderLaunchAttempt(value, provider, attemptID string) (int, error) {
	return providerLaunchAttempt(value, strings.TrimSuffix(ProviderAttemptPath(provider, attemptID), "/manifest.json"))
}

func providerLaunchAttempt(value, step string) (int, error) {
	prefix := step + "/evidence/launch/"
	if value == "" || path.Clean(value) != value || !strings.HasPrefix(value, prefix) {
		return 0, fmt.Errorf("provider launch evidence identity is invalid")
	}
	leaf := strings.TrimPrefix(value, prefix)
	if strings.Contains(leaf, "/") || !strings.HasSuffix(leaf, ".json") {
		return 0, fmt.Errorf("provider launch evidence identity is invalid")
	}
	n, err := strconv.Atoi(strings.TrimSuffix(leaf, ".json"))
	if err != nil || n < 0 || n > MaxLaunchAttempt || leaf != strconv.Itoa(n)+".json" {
		return 0, fmt.Errorf("provider launch evidence identity is invalid")
	}
	return n, nil
}

// ProviderLaunchEvidence is the provider-launch-evidence.v1 document that
// launch reconciliation writes for a provider task that failed before starting.
// Exactly one of Task or Failures is present; the v1 schema requires the other
// key to be absent, not null, so both keep omitempty.
type ProviderLaunchEvidence struct {
	SchemaVersion          string                  `json:"schema_version"`
	RecordedAt             string                  `json:"recorded_at"`
	RunID                  string                  `json:"run_id"`
	Provider               string                  `json:"provider"`
	ProviderAttemptID      string                  `json:"provider_attempt_id"`
	LaunchAttempt          int                     `json:"launch_attempt"`
	ExecutionARN           string                  `json:"execution_arn"`
	Error                  string                  `json:"error"`
	OriginalRequestID      string                  `json:"original_request_id"`
	ExpectedCluster        string                  `json:"expected_cluster"`
	ExpectedTaskDefinition string                  `json:"expected_task_definition"`
	ExpectedExecutionRole  string                  `json:"expected_execution_role"`
	ExpectedImage          string                  `json:"expected_image"`
	Task                   *ProviderLaunchTask     `json:"task,omitempty"`
	ECRProbe               ProviderLaunchECRProbe  `json:"ecr_probe"`
	Failures               []ProviderLaunchFailure `json:"failures,omitempty"`
	Retryable              bool                    `json:"retryable"`
	RetryReason            string                  `json:"retry_reason"`
}

// ProviderLaunchTask is the retained terminal ECS task of a pre-start failure.
type ProviderLaunchTask struct {
	TaskARN              string `json:"task_arn"`
	TaskDefinitionARN    string `json:"task_definition_arn"`
	ClusterARN           string `json:"cluster_arn"`
	AvailabilityZone     string `json:"availability_zone,omitempty"`
	LaunchType           string `json:"launch_type,omitempty"`
	PlatformVersion      string `json:"platform_version,omitempty"`
	CreatedAt            string `json:"created_at,omitempty"`
	PullStartedAt        string `json:"pull_started_at,omitempty"`
	PullStoppedAt        string `json:"pull_stopped_at,omitempty"`
	ExecutionStoppedAt   string `json:"execution_stopped_at,omitempty"`
	StartedAt            string `json:"started_at"`
	StoppingAt           string `json:"stopping_at,omitempty"`
	StoppedAt            string `json:"stopped_at"`
	StopCode             string `json:"stop_code"`
	StoppedReason        string `json:"stopped_reason"`
	ContainerARN         string `json:"container_arn,omitempty"`
	ContainerImage       string `json:"container_image"`
	ContainerImageDigest string `json:"container_image_digest,omitempty"`
	ContainerLastStatus  string `json:"container_last_status"`
	ContainerStartedAt   string `json:"container_started_at"`
	ContainerExitCode    *int   `json:"container_exit_code"`
	ContainerReason      string `json:"container_reason"`
}

// ProviderLaunchFailure is one ECS failure reported instead of a task.
type ProviderLaunchFailure struct {
	ARN    string `json:"arn,omitempty"`
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
}

// ProviderLaunchECRProbe records the image lookup made when evidence was written.
type ProviderLaunchECRProbe struct {
	At         string `json:"at"`
	Identity   string `json:"identity"`
	LatencyMS  int64  `json:"latency_ms"`
	Status     string `json:"status"`
	RequestID  string `json:"request_id"`
	Digest     string `json:"digest,omitempty"`
	ErrorCode  string `json:"error_code,omitempty"`
	HTTPStatus int    `json:"http_status,omitempty"`
}

// VerifyProviderLaunchEvidence cross-links verified launch evidence bytes to
// the orchestration manifest that references them. Diagnostic details remain
// private to the evidence object. The complete v1 document is required; linkage
// fields alone are not proof of a pre-start failure.
func VerifyProviderLaunchEvidence(raw []byte, manifest ProviderAttempt) error {
	if manifest.RecordedBy != "orchestration" || manifest.LaunchEvidence == nil {
		return fmt.Errorf("provider launch provenance is invalid")
	}
	step := strings.TrimSuffix(ProviderAttemptPath(manifest.Provider, manifest.ProviderAttemptID), "/manifest.json")
	if strings.HasPrefix(manifest.LaunchEvidence.Path, "review/") {
		step = ReviewPrefix(manifest.Provider, manifest.ReviewerKey(), manifest.ProviderAttemptID)
	}
	wantAttempt, err := providerLaunchAttempt(manifest.LaunchEvidence.Path, step)
	if err != nil {
		return err
	}
	var evidence ProviderLaunchEvidence
	if err := DecodeJSON(raw, &evidence); err != nil {
		return fmt.Errorf("provider launch evidence is invalid")
	}
	if err := validateLaunchEvidence(evidence); err != nil {
		return err
	}
	if evidence.RunID != manifest.RunID || evidence.Provider != manifest.Provider || evidence.ProviderAttemptID != manifest.ProviderAttemptID || evidence.LaunchAttempt != wantAttempt {
		return fmt.Errorf("provider launch evidence linkage is invalid")
	}
	return nil
}

func validateLaunchEvidence(e ProviderLaunchEvidence) error {
	if e.SchemaVersion != LaunchEvidenceSchema || e.RecordedAt == "" || e.ExecutionARN == "" || e.OriginalRequestID == "" || e.ExpectedCluster == "" || e.ExpectedTaskDefinition == "" || e.ExpectedExecutionRole == "" || e.ExpectedImage == "" || e.RetryReason == "" {
		return fmt.Errorf("provider launch evidence is invalid")
	}
	if e.Error != "States.TaskFailed" && e.Error != "AmazonECS.Unknown" && e.Error != "ECS.AmazonECSException" {
		return fmt.Errorf("provider launch evidence is invalid")
	}
	if e.LaunchAttempt < 0 || e.LaunchAttempt > MaxLaunchAttempt {
		return fmt.Errorf("provider launch evidence identity is invalid")
	}
	hasTask := e.Task != nil
	hasFailures := len(e.Failures) > 0
	if hasTask == hasFailures {
		return fmt.Errorf("provider launch evidence is invalid")
	}
	if e.Error == "States.TaskFailed" && !hasTask {
		return fmt.Errorf("provider launch evidence is invalid")
	}
	if hasTask {
		t := e.Task
		if t.StopCode != "TaskFailedToStart" || t.TaskARN == "" || t.TaskDefinitionARN == "" || t.ClusterARN == "" || t.CreatedAt == "" || t.StartedAt != "unavailable" || t.StoppedAt == "" || t.StoppedReason == "" || t.ContainerImage == "" || t.ContainerStartedAt != "unavailable" || t.ContainerExitCode != nil || t.ContainerReason == "" {
			return fmt.Errorf("provider launch evidence is invalid")
		}
		if t.ContainerLastStatus != "STOPPED" && t.ContainerLastStatus != "PENDING" {
			return fmt.Errorf("provider launch evidence is invalid")
		}
	} else {
		if len(e.Failures) > 16 {
			return fmt.Errorf("provider launch evidence is invalid")
		}
		for _, failure := range e.Failures {
			if failure.Reason == "" || len(failure.Reason) > 2048 {
				return fmt.Errorf("provider launch evidence is invalid")
			}
		}
	}
	p := e.ECRProbe
	if p.At == "" || p.Identity == "" || p.LatencyMS < 0 || p.RequestID == "" {
		return fmt.Errorf("provider launch evidence is invalid")
	}
	switch p.Status {
	case "found":
		if p.Digest == "" {
			return fmt.Errorf("provider launch evidence is invalid")
		}
	case "error":
		if p.ErrorCode == "" {
			return fmt.Errorf("provider launch evidence is invalid")
		}
	case "not_found":
	default:
		return fmt.Errorf("provider launch evidence is invalid")
	}
	return nil
}

func validateConsolidationAttempt(m ConsolidationAttempt) error {
	if m.ExecutionEvidence != nil && !validResultEvidence(ConsolidateResultPath(m.ConsolidationAttemptID), m.ExecutionEvidence) {
		return fmt.Errorf("consolidate result evidence identity is invalid")
	}
	// Early failures can precede a verified model selection. Completed model work always names its agent.
	if !reviewsettings.Known(m.Agent) && (m.Agent != "" || m.Model != "" || m.Outcome == "success") {
		return fmt.Errorf("consolidation agent is invalid")
	}
	if len(m.Failure) > 2048 || !reviewer.SafeDiagnostic([]byte(m.Failure)) || reviewer.ContainsCredential([]byte(m.Failure)) {
		return fmt.Errorf("unsafe consolidation failure detail")
	}
	if m.SchemaVersion != ConsolidationAttemptSchema {
		return fmt.Errorf("consolidation attempt schema is invalid")
	}
	if !artifacts.ValidID(m.RunID) || !artifacts.ValidID(m.ConsolidationAttemptID) {
		return fmt.Errorf("consolidation attempt identity is invalid")
	}
	if strings.TrimSpace(m.Model) == "" || strings.TrimSpace(m.Reasoning) == "" {
		return fmt.Errorf("consolidation attempt model is invalid")
	}
	if err := ValidateAttemptOutcome(m.Outcome, m.Classification); err != nil {
		return err
	}
	if err := validateTimes(m.StartedAt, m.CompletedAt, m.ElapsedMS); err != nil {
		return err
	}

	if m.Outcome == "success" {
		missing := m.Input == nil || m.ConsolidatedOutput == nil || m.CallLog == nil || m.Instruction == nil || m.OutputSchema == nil || m.DiscardedConsolidatedOutput != nil
		missing = missing || m.Warnings == nil
		if missing {
			return fmt.Errorf("successful consolidation attempt is missing output")
		}
		if err := validateRetained(m.ConsolidatedOutput, findings.OutputFileName); err != nil {
			return err
		}
	} else {
		if m.ConsolidatedOutput != nil {
			return fmt.Errorf("failed consolidation attempt retained output")
		}
		if m.Classification == string(reviewer.CredentialDetected) {
			if m.DiscardedConsolidatedOutput == nil || !artifacts.ValidSHA256(m.DiscardedConsolidatedOutput.SHA256) || m.DiscardedConsolidatedOutput.Reason != string(reviewer.CredentialDetected) {
				return fmt.Errorf("credential-rejected consolidation attempt is missing discarded output identity")
			}
		} else if m.DiscardedConsolidatedOutput != nil {
			return fmt.Errorf("consolidation discarded output identity is invalid")
		}
	}
	if m.Input != nil {
		if err := validateConsolidationInput(m, *m.Input); err != nil {
			return err
		}
	}
	if err := validateVersioned(m.Instruction, "instruction", findings.ConsolidationInstructionVersion); err != nil {
		return err
	}
	if err := validateVersioned(m.OutputSchema, findings.SchemaObjectName, findings.SchemaVersion); err != nil {
		return err
	}
	for _, item := range []struct {
		obj  *RetainedObject
		path string
	}{{m.CallLog, findings.CallLogFileName}, {m.Warnings, ConsolidationWarningsName}} {
		if err := validateRetained(item.obj, item.path); err != nil {
			return err
		}
	}
	if m.RawModelOutputSHA256 != "" && !artifacts.ValidSHA256(m.RawModelOutputSHA256) {
		return fmt.Errorf("consolidation raw output digest is invalid")
	}
	return nil
}

func validateConsolidationInput(m ConsolidationAttempt, input ConsolidationInput) error {
	if err := validateLinked(input.RunManifest); err != nil || input.RunManifest.Path != "run-manifest.json" {
		return fmt.Errorf("consolidation run manifest identity is invalid")
	}
	if err := validateLinked(input.Diff); err != nil || input.Diff.Path != "diff.patch" {
		return fmt.Errorf("consolidation diff identity is invalid")
	}
	if len(input.Providers) < 1 {
		return fmt.Errorf("consolidation provider list is invalid")
	}
	seen := map[string]struct{}{}
	for _, item := range input.Providers {
		if !reviewsettings.Known(item.Provider) || !artifacts.ValidID(item.ProviderAttemptID) || !ValidReviewerKey(item.Provider, item.ReviewerID) {
			return fmt.Errorf("consolidation provider identity is invalid")
		}
		if _, dup := seen[item.ReviewerKey()]; dup {
			return fmt.Errorf("consolidation provider list is invalid")
		}
		seen[item.ReviewerKey()] = struct{}{}
		if err := validateLinked(item.AttemptManifest); err != nil {
			return fmt.Errorf("consolidation provider attempt identity is invalid")
		}
		if id, ok := ReviewAttemptID(item.AttemptManifest.Path, item.Provider, item.ReviewerKey()); !ok || id != item.ProviderAttemptID {
			return fmt.Errorf("consolidation provider attempt identity is invalid")
		}
		if item.NativeOutput != nil {
			if err := validateLinked(*item.NativeOutput); err != nil {
				return fmt.Errorf("consolidation native output identity is invalid")
			}
			if item.NativeOutput.Path != NativeSourcePath(item.AttemptManifest.Path, item.Provider, item.ProviderAttemptID) || item.NativeOutput.SizeBytes < 1 {
				return fmt.Errorf("consolidation native output identity is invalid")
			}
		}
		// v7: a successful native review is consumed only through its
		// committed normalization; a failed one has no Normalize result. A failed
		// consolidation links only the normalization results that verified.
		if item.NativeOutput == nil && item.Normalization != nil || m.Outcome == "success" && item.NativeOutput != nil && item.Normalization == nil {
			return fmt.Errorf("linked normalization identity is invalid")
		}
		if item.Normalization != nil {
			if err := validateLinked(*item.Normalization); err != nil || item.Normalization.SizeBytes < 1 ||
				!IsNormalizeCommit(item.Normalization.Path, item.ReviewerKey(), m.ConsolidationAttemptID) {
				return fmt.Errorf("linked normalization identity is invalid")
			}
		}
	}
	return nil
}

// validateRetained accepts an absent optional object; required presence is
// checked by the caller.
func validateRetained(obj *RetainedObject, path string) error {
	if obj != nil && (obj.Path != path || obj.SizeBytes < 1 || !artifacts.ValidSHA256(obj.SHA256)) {
		return fmt.Errorf("consolidation %s identity is invalid", path)
	}
	return nil
}

func validateVersioned(obj *VersionedObject, path, version string) error {
	if obj != nil && (obj.Path != path || obj.Version != version || obj.SizeBytes < 1 || !artifacts.ValidSHA256(obj.SHA256)) {
		return fmt.Errorf("consolidation %s identity is invalid", path)
	}
	return nil
}

func validateLinked(obj LinkedObject) error {
	if artifacts.ValidRelativePath(obj.Path) != nil || obj.SizeBytes < 0 || !artifacts.ValidSHA256(obj.SHA256) {
		return fmt.Errorf("linked object identity is invalid")
	}
	return nil
}

// ValidateAttemptOutcome checks the outcome and classification of an attempt.
func ValidateAttemptOutcome(outcome, classification string) error {
	if outcome != "success" && outcome != "failed" {
		return fmt.Errorf("attempt outcome is invalid")
	}
	if _, ok := classifications[classification]; !ok {
		return fmt.Errorf("attempt classification is invalid")
	}
	if outcome == "success" && classification != string(reviewer.Success) {
		return fmt.Errorf("attempt outcome is inconsistent")
	}
	if outcome == "failed" && classification == string(reviewer.Success) {
		return fmt.Errorf("attempt outcome is inconsistent")
	}
	return nil
}

func validateTimes(started, completed string, elapsed int64) error {
	startTime, err := time.Parse(time.RFC3339, started)
	if err != nil {
		return fmt.Errorf("attempt timestamps are invalid")
	}
	endTime, err := time.Parse(time.RFC3339, completed)
	if err != nil {
		return fmt.Errorf("attempt timestamps are invalid")
	}
	if endTime.Before(startTime) || elapsed < 0 {
		return fmt.Errorf("attempt timestamps are invalid")
	}
	return nil
}

// ProviderAttemptPath is the run-relative path for a provider attempt manifest.
func ProviderAttemptPath(provider, attemptID string) string {
	return "providers/" + provider + "/review/" + attemptID + "/manifest.json"
}

// ConsolidationAttemptPath is the run-relative path for the aggregate consolidation manifest.
func ConsolidationAttemptPath(attemptID string) string {
	return artifacts.ConsolidationFolder + "/" + attemptID + "/manifest.json"
}

// ProviderOutputPath is the run-relative path for retained native output.
func ProviderOutputPath(provider, attemptID string) string {
	return "providers/" + provider + "/review/" + attemptID + "/native-output"
}

// ConsolidationOutputPath is the run-relative path for retained normalized output.
func ConsolidationOutputPath(attemptID string) string {
	return artifacts.ConsolidationFolder + "/" + attemptID + "/normalized-output"
}

// ConsolidationInstructionPath is the run-relative instruction artifact path.
func ConsolidationInstructionPath(attemptID string) string {
	return artifacts.ConsolidationFolder + "/" + attemptID + "/instruction"
}

// ConsolidationSchemaPath is the run-relative output-schema artifact path.
func ConsolidationSchemaPath(attemptID string) string {
	return artifacts.ConsolidationFolder + "/" + attemptID + "/output-schema"
}

// ConsolidationCallLogPath is the run-relative per-call history path.
func ConsolidationCallLogPath(attemptID string) string {
	return artifacts.ConsolidationFolder + "/" + attemptID + "/call-log"
}

// ConsolidationWarningsName is the attempt-relative fidelity warnings artifact.
const ConsolidationWarningsName = "warnings"

// ConsolidationWarningsPath is the run-relative protected fidelity warnings path.
func ConsolidationWarningsPath(attemptID string) string {
	return artifacts.ConsolidationFolder + "/" + attemptID + "/" + ConsolidationWarningsName
}
