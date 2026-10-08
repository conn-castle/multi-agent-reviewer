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

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

const maxManifestBytes = 1 << 20

var canonicalProviders = map[string]struct{}{
	reviewer.Codex:       {},
	reviewer.Claude:      {},
	reviewer.Antigravity: {},
	reviewer.Grok:        {},
	reviewer.Muse:        {},
}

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
	if err := validateProviderAttempt(manifest); err != nil {
		return ProviderAttempt{}, err
	}
	return manifest, nil
}

// DecodeNormalizationAttempt strictly decodes and validates a normalization attempt manifest.
func DecodeNormalizationAttempt(data []byte) (NormalizationAttempt, error) {
	var manifest NormalizationAttempt
	if err := DecodeJSON(data, &manifest); err != nil {
		return NormalizationAttempt{}, err
	}
	if err := validateNormalizationAttempt(manifest); err != nil {
		return NormalizationAttempt{}, err
	}
	return manifest, nil
}

func validateProviderAttempt(m ProviderAttempt) error {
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
	if m.SchemaVersion != ProviderAttemptSchema && m.SchemaVersion != "provider-attempt-manifest.v2" && m.SchemaVersion != "provider-attempt-manifest.v1" {
		return fmt.Errorf("provider attempt schema is invalid")
	}
	if m.SchemaVersion == ProviderAttemptSchema {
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
			if _, err := ProviderLaunchAttempt(m.LaunchEvidence.Path, m.Provider, m.ProviderAttemptID); err != nil {
				return err
			}
		}
	} else if m.RecordedBy != "" || m.LaunchEvidence != nil {
		return fmt.Errorf("provider launch provenance schema is invalid")
	}
	if e := m.ExecutionEvidence; e != nil {
		if m.SchemaVersion == "provider-attempt-manifest.v1" || e.Path != strings.TrimSuffix(ProviderAttemptPath(m.Provider, m.ProviderAttemptID), "manifest.json")+"evidence/native/index.json" {
			return fmt.Errorf("provider evidence identity is invalid")
		}
		if e.SizeBytes < 0 || (e.SHA256 != "" && (!artifacts.ValidSHA256(e.SHA256) || e.SizeBytes < 1)) {
			return fmt.Errorf("provider evidence digest is invalid")
		}
		if e.Complete && (e.SHA256 == "" || e.Gap != "") {
			return fmt.Errorf("provider evidence completeness is invalid")
		}
		if !e.Complete && e.Gap == "" {
			return fmt.Errorf("provider evidence gap is missing")
		}
	}
	if !artifacts.ValidID(m.RunID) || !artifacts.ValidID(m.ProviderAttemptID) {
		return fmt.Errorf("provider attempt identity is invalid")
	}
	if !validProvider(m.Provider) {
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
	if err := validateOutcome(m.Outcome, m.Classification); err != nil {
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
		if m.NativeOutput.Path != "native-output" || m.NativeOutput.SizeBytes < 1 || !artifacts.ValidSHA256(m.NativeOutput.SHA256) {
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
	prefix := strings.TrimSuffix(ProviderAttemptPath(provider, attemptID), "manifest.json") + "evidence/launch/"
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
	wantAttempt, err := ProviderLaunchAttempt(manifest.LaunchEvidence.Path, manifest.Provider, manifest.ProviderAttemptID)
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

// Released aggregate normalization history. Those attempts extracted and
// grouped in one task and retained a composed model input; only v7 is written.
const (
	normalizationV5 = "normalization-attempt-manifest.v5"
	normalizationV6 = "normalization-attempt-manifest.v6"
)

func normalizationInstructionVersion(schema string) string {
	switch schema {
	case normalizationV5:
		return "normalization-instruction.v5"
	case normalizationV6:
		return "normalization-instruction.v6"
	}
	return normalize.GroupingInstructionVersion
}

func normalizationOutputSchemaVersion(schema string) string {
	if schema == NormalizationAttemptSchema {
		return normalize.SchemaVersion
	}
	return "normalized-review.v3"
}

func validateNormalizationAttempt(m NormalizationAttempt) error {
	if len(m.Failure) > 2048 || !reviewer.SafeDiagnostic([]byte(m.Failure)) || reviewer.ContainsCredential([]byte(m.Failure)) {
		return fmt.Errorf("unsafe normalization failure detail")
	}
	current := m.SchemaVersion == NormalizationAttemptSchema
	if !current && m.SchemaVersion != normalizationV6 && m.SchemaVersion != normalizationV5 {
		return fmt.Errorf("normalization attempt schema is invalid")
	}
	if !artifacts.ValidID(m.RunID) || !artifacts.ValidID(m.NormalizationAttemptID) {
		return fmt.Errorf("normalization attempt identity is invalid")
	}
	if strings.TrimSpace(m.Model) == "" || strings.TrimSpace(m.Reasoning) == "" {
		return fmt.Errorf("normalization attempt model is invalid")
	}
	if err := validateOutcome(m.Outcome, m.Classification); err != nil {
		return err
	}
	if err := validateTimes(m.StartedAt, m.CompletedAt, m.ElapsedMS); err != nil {
		return err
	}
	if current && (m.ModelInput != nil || m.DraftOutput != nil) {
		return fmt.Errorf("normalization attempt retained an obsolete composed input")
	}
	if !current && m.Warnings != nil {
		return fmt.Errorf("normalization warnings identity is invalid")
	}
	if m.Outcome == "success" {
		missing := m.Input == nil || m.NormalizedOutput == nil || m.CallLog == nil || m.Instruction == nil || m.OutputSchema == nil || m.DiscardedNormalizedOutput != nil
		if current {
			missing = missing || m.Warnings == nil
		} else {
			missing = missing || m.ModelInput == nil || m.RawModelOutputSHA256 == "" || (m.DraftOutput == nil && m.SchemaVersion == normalizationV5)
		}
		if missing {
			return fmt.Errorf("successful normalization attempt is missing output")
		}
		if err := validateRetained(m.NormalizedOutput, normalize.OutputFileName); err != nil {
			return err
		}
	} else {
		if m.NormalizedOutput != nil {
			return fmt.Errorf("failed normalization attempt retained output")
		}
		if m.Classification == string(reviewer.CredentialDetected) {
			if m.DiscardedNormalizedOutput == nil || !artifacts.ValidSHA256(m.DiscardedNormalizedOutput.SHA256) || m.DiscardedNormalizedOutput.Reason != string(reviewer.CredentialDetected) {
				return fmt.Errorf("credential-rejected normalization attempt is missing discarded output identity")
			}
		} else if m.DiscardedNormalizedOutput != nil {
			return fmt.Errorf("normalization discarded output identity is invalid")
		}
	}
	if m.Input != nil {
		if err := validateNormalizationInput(m, *m.Input); err != nil {
			return err
		}
	}
	instructionVersion := normalizationInstructionVersion(m.SchemaVersion)
	// The helper-runtime prompt update preserves the grouping contract.
	if current && m.Instruction != nil && m.Instruction.Version == normalize.PreviousGroupingInstructionVersion {
		instructionVersion = normalize.PreviousGroupingInstructionVersion
	}
	if err := validateVersioned(m.Instruction, "instruction", instructionVersion); err != nil {
		return err
	}
	if err := validateVersioned(m.OutputSchema, normalize.SchemaObjectName, normalizationOutputSchemaVersion(m.SchemaVersion)); err != nil {
		return err
	}
	for _, item := range []struct {
		obj  *RetainedObject
		path string
	}{{m.ModelInput, normalize.ModelInputFileName}, {m.DraftOutput, normalize.DraftOutputFileName}, {m.CallLog, normalize.CallLogFileName}, {m.Warnings, NormalizationWarningsName}} {
		if err := validateRetained(item.obj, item.path); err != nil {
			return err
		}
	}
	if m.RawModelOutputSHA256 != "" && !artifacts.ValidSHA256(m.RawModelOutputSHA256) {
		return fmt.Errorf("normalization raw output digest is invalid")
	}
	return nil
}

func validateNormalizationInput(m NormalizationAttempt, input NormalizationInput) error {
	current := m.SchemaVersion == NormalizationAttemptSchema
	if err := validateLinked(input.RunManifest); err != nil || input.RunManifest.Path != "run-manifest.json" {
		return fmt.Errorf("normalization run manifest identity is invalid")
	}
	if err := validateLinked(input.Diff); err != nil || input.Diff.Path != "diff.patch" {
		return fmt.Errorf("normalization diff identity is invalid")
	}
	if current != (input.ModelInput == nil) {
		return fmt.Errorf("normalization model input identity is invalid")
	}
	if input.ModelInput != nil {
		if err := validateLinked(*input.ModelInput); err != nil || input.ModelInput.Path != normalize.ModelInputFileName {
			return fmt.Errorf("normalization model input identity is invalid")
		}
	}
	if len(input.Providers) < 1 {
		return fmt.Errorf("normalization provider list is invalid")
	}
	seen := map[string]struct{}{}
	for _, item := range input.Providers {
		if !validProvider(item.Provider) || !artifacts.ValidID(item.ProviderAttemptID) || (current && !ValidReviewerKey(item.Provider, item.ReviewerID)) {
			return fmt.Errorf("normalization provider identity is invalid")
		}
		if _, dup := seen[item.ReviewerKey()]; dup {
			return fmt.Errorf("normalization provider list is invalid")
		}
		seen[item.ReviewerKey()] = struct{}{}
		if err := validateLinked(item.AttemptManifest); err != nil {
			return fmt.Errorf("normalization provider attempt identity is invalid")
		}
		if item.AttemptManifest.Path != ProviderAttemptPath(item.Provider, item.ProviderAttemptID) {
			return fmt.Errorf("normalization provider attempt identity is invalid")
		}
		if item.NativeOutput != nil {
			if err := validateLinked(*item.NativeOutput); err != nil {
				return fmt.Errorf("normalization native output identity is invalid")
			}
			if item.NativeOutput.Path != ProviderOutputPath(item.Provider, item.ProviderAttemptID) || item.NativeOutput.SizeBytes < 1 {
				return fmt.Errorf("normalization native output identity is invalid")
			}
		}
		// v7: a successful native review is consumed only through its
		// committed extraction; a failed one never has an extraction. A failed
		// grouping links only the extractions that verified.
		if (!current || item.NativeOutput == nil) && item.Extraction != nil || current && m.Outcome == "success" && item.NativeOutput != nil && item.Extraction == nil {
			return fmt.Errorf("normalization extraction identity is invalid")
		}
		if item.Extraction != nil {
			if err := validateLinked(*item.Extraction); err != nil || item.Extraction.SizeBytes < 1 ||
				item.Extraction.Path != ExtractionAttemptPath(item.ReviewerKey(), m.NormalizationAttemptID) {
				return fmt.Errorf("normalization extraction identity is invalid")
			}
		}
	}
	return nil
}

// validateRetained accepts an absent optional object; required presence is
// checked by the caller.
func validateRetained(obj *RetainedObject, path string) error {
	if obj != nil && (obj.Path != path || obj.SizeBytes < 1 || !artifacts.ValidSHA256(obj.SHA256)) {
		return fmt.Errorf("normalization %s identity is invalid", path)
	}
	return nil
}

func validateVersioned(obj *VersionedObject, path, version string) error {
	if obj != nil && (obj.Path != path || obj.Version != version || obj.SizeBytes < 1 || !artifacts.ValidSHA256(obj.SHA256)) {
		return fmt.Errorf("normalization %s identity is invalid", path)
	}
	return nil
}

func validateLinked(obj LinkedObject) error {
	if artifacts.ValidRelativePath(obj.Path) != nil || obj.SizeBytes < 0 || !artifacts.ValidSHA256(obj.SHA256) {
		return fmt.Errorf("linked object identity is invalid")
	}
	return nil
}

func validateOutcome(outcome, classification string) error {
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

func validProvider(provider string) bool {
	_, ok := canonicalProviders[provider]
	return ok
}

// ProviderAttemptPath is the run-relative path for a provider attempt manifest.
func ProviderAttemptPath(provider, attemptID string) string {
	return "providers/" + provider + "/review/" + attemptID + "/manifest.json"
}

// NormalizationAttemptPath is the run-relative path for the aggregate normalization manifest.
func NormalizationAttemptPath(attemptID string) string {
	return "normalization/" + attemptID + "/manifest.json"
}

// ProviderOutputPath is the run-relative path for retained native output.
func ProviderOutputPath(provider, attemptID string) string {
	return "providers/" + provider + "/review/" + attemptID + "/native-output"
}

// NormalizationOutputPath is the run-relative path for retained normalized output.
func NormalizationOutputPath(attemptID string) string {
	return "normalization/" + attemptID + "/normalized-output"
}

// NormalizationInstructionPath is the run-relative instruction artifact path.
func NormalizationInstructionPath(attemptID string) string {
	return "normalization/" + attemptID + "/instruction"
}

// NormalizationSchemaPath is the run-relative output-schema artifact path.
func NormalizationSchemaPath(attemptID string) string {
	return "normalization/" + attemptID + "/output-schema"
}

// NormalizationModelInputPath is the run-relative composed model-input path.
func NormalizationModelInputPath(attemptID string) string {
	return "normalization/" + attemptID + "/model-input"
}

// NormalizationDraftPath is the run-relative canonical draft output path.
func NormalizationDraftPath(attemptID string) string {
	return "normalization/" + attemptID + "/draft-output"
}

// NormalizationCallLogPath is the run-relative per-call history path.
func NormalizationCallLogPath(attemptID string) string {
	return "normalization/" + attemptID + "/call-log"
}

// NormalizationWarningsName is the attempt-relative fidelity warnings artifact.
const NormalizationWarningsName = "warnings"

// NormalizationWarningsPath is the run-relative protected fidelity warnings path.
func NormalizationWarningsPath(attemptID string) string {
	return "normalization/" + attemptID + "/" + NormalizationWarningsName
}
