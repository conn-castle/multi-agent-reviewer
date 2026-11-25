package manifests

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

const (
	NormalizationAttemptSchema        = "extraction-attempt-manifest.v1"
	NormalizationLaunchEvidenceSchema = "extraction-launch-evidence.v1"
	FidelityWarningsSchema            = "fidelity-warnings.v1"

	// Extraction-relative object names. The source stays canonical in the
	// provider attempt: the normalization manifest links it by hash instead of
	// storing a separate source object. The call log still records each call's
	// exact model input, which embeds the source.
	NormalizationInstructionName    = "instruction"
	NormalizationOutputName         = "extraction-output"
	NormalizationCallLogName        = "call-log"
	NormalizationLaunchEvidenceName = "launch-evidence"

	maxLaunchCauseBytes = 64 << 10
	// Warning reasons come from one bounded consolidation response.
	// MaxWarningsBytes bounds both transport and decoding of the warning artifact.
	MaxWarningsBytes = 4 * findings.OutputLimitBytes
)

// NormalizationStatus is a branch's derived normalization outcome. It is never a
// boolean: a failed normalization is not a native reconciliation failure.
type NormalizationStatus string

const (
	// NormalizationRecorded means a verified successful normalization manifest.
	NormalizationRecorded NormalizationStatus = "recorded"
	// NormalizationFailed is terminal but not successful: a failed, missing,
	// invalid or uncommitted normalization manifest.
	NormalizationFailed NormalizationStatus = "failed"
	// NormalizationSkippedNativeFailure means the native review failed, so no
	// normalization was started.
	NormalizationSkippedNativeFailure NormalizationStatus = "skipped_native_failure"
)

// NormalizationAttempt is the immutable per-source normalization completion marker.
// It is written last, after every object it references.
type NormalizationAttempt struct {
	Agent                  string                      `json:"agent,omitempty"`
	SchemaVersion          string                      `json:"schema_version"`
	RunID                  string                      `json:"run_id"`
	ReviewerID             string                      `json:"reviewer_id,omitempty"`
	Provider               string                      `json:"provider"`
	ProviderAttemptID      string                      `json:"provider_attempt_id"`
	ConsolidationAttemptID string                      `json:"normalization_attempt_id"`
	Input                  *NormalizationInput         `json:"input,omitempty"`
	Model                  string                      `json:"model,omitempty"`
	Reasoning              string                      `json:"reasoning,omitempty"`
	Outcome                string                      `json:"outcome"`
	Classification         string                      `json:"classification"`
	Failure                string                      `json:"failure,omitempty"`
	StartedAt              string                      `json:"started_at"`
	CompletedAt            string                      `json:"completed_at"`
	ElapsedMS              int64                       `json:"elapsed_ms"`
	NativeExitCode         *int                        `json:"native_exit_code,omitempty"`
	NativeSignal           string                      `json:"native_signal,omitempty"`
	ContainerExitCode      *int                        `json:"container_exit_code,omitempty"`
	RecordedBy             string                      `json:"recorded_by,omitempty"`
	LaunchEvidence         *LinkedObject               `json:"launch_evidence,omitempty"`
	Instruction            *VersionedObject            `json:"instruction,omitempty"`
	NormalizationOutput    *RetainedObject             `json:"extraction_output,omitempty"`
	CallLog                *RetainedObject             `json:"call_log,omitempty"`
	ExecutionEvidence      *reviewer.EvidenceReference `json:"execution_evidence,omitempty"`
	DiscardedNormalization *DiscardedObject            `json:"discarded_extraction,omitempty"`
}

// NormalizationInput binds a normalization to the exact run snapshot, provider
// completion marker and immutable native source it consumed.
type NormalizationInput struct {
	RunManifest     LinkedObject `json:"run_manifest"`
	ProviderAttempt LinkedObject `json:"provider_attempt"`
	Source          LinkedObject `json:"source"`
}

func (m NormalizationAttempt) ReviewerKey() string { return ReviewerKey(m.Provider, m.ReviewerID) }

// NormalizationPath is the run-relative path of one normalization object.
func NormalizationPath(reviewerKey, consolidationAttemptID, name string) string {
	return artifacts.NormalizationFolder + "/" + reviewerKey + "/" + consolidationAttemptID + "/" + name
}

// NormalizationAttemptPath is the run-relative normalization manifest path.
func NormalizationAttemptPath(reviewerKey, consolidationAttemptID string) string {
	return NormalizationPath(reviewerKey, consolidationAttemptID, "manifest.json")
}

// DecodeNormalizationAttempt strictly decodes and validates a normalization manifest.
func DecodeNormalizationAttempt(data []byte) (NormalizationAttempt, error) {
	var m NormalizationAttempt
	if err := DecodeJSON(data, &m); err != nil {
		return NormalizationAttempt{}, err
	}
	if err := validateNormalizationAttempt(m, false); err != nil {
		return NormalizationAttempt{}, err
	}
	return m, nil
}

// ValidReviewerKey accepts a reviewer instance ID or a canonical provider name.
func ValidReviewerKey(provider, reviewerID string) bool {
	if !reviewsettings.Known(provider) {
		return false
	}
	return reviewerID == "" || reviewsettings.ValidInstanceID(reviewerID)
}

func validateNormalizationAttempt(m NormalizationAttempt, result bool) error {
	if m.SchemaVersion != NormalizationAttemptSchema {
		return fmt.Errorf("normalization attempt schema is invalid")
	}
	if !artifacts.ValidID(m.RunID) || !artifacts.ValidID(m.ProviderAttemptID) || !artifacts.ValidID(m.ConsolidationAttemptID) || !ValidReviewerKey(m.Provider, m.ReviewerID) {
		return fmt.Errorf("normalization attempt identity is invalid")
	}
	if len(m.Failure) > 2048 || !reviewer.SafeDiagnostic([]byte(m.Failure)) || reviewer.ContainsCredential([]byte(m.Failure)) {
		return fmt.Errorf("unsafe normalization failure detail")
	}
	if err := ValidateAttemptOutcome(m.Outcome, m.Classification); err != nil {
		return err
	}
	if err := validateTimes(m.StartedAt, m.CompletedAt, m.ElapsedMS); err != nil {
		return err
	}
	key, norm := m.ReviewerKey(), m.ConsolidationAttemptID
	if m.Input != nil {
		in := m.Input
		if validateLinked(in.RunManifest) != nil || in.RunManifest.Path != "run-manifest.json" || in.RunManifest.SizeBytes < 1 {
			return fmt.Errorf("normalization run manifest identity is invalid")
		}
		id, ok := ReviewAttemptID(in.ProviderAttempt.Path, m.Provider, m.ReviewerKey())
		if validateLinked(in.ProviderAttempt) != nil || !ok || id != m.ProviderAttemptID || in.ProviderAttempt.SizeBytes < 1 {
			return fmt.Errorf("normalization provider attempt identity is invalid")
		}
		if validateLinked(in.Source) != nil || in.Source.Path != NativeSourcePath(in.ProviderAttempt.Path, m.Provider, m.ProviderAttemptID) || in.Source.SizeBytes < 1 {
			return fmt.Errorf("normalization source identity is invalid")
		}
	}
	// Early failures can precede a verified model selection. Completed model work always names its agent.
	if !reviewsettings.Known(m.Agent) && (m.Agent != "" || m.Model != "" || m.Outcome == "success") {
		return fmt.Errorf("normalization agent is invalid")
	}
	if (m.Model == "") != (m.Reasoning == "") || strings.TrimSpace(m.Model) != m.Model || strings.TrimSpace(m.Reasoning) != m.Reasoning {
		return fmt.Errorf("normalization attempt model is invalid")
	}
	if m.Input != nil && m.Model == "" {
		return fmt.Errorf("normalization attempt model is invalid")
	}
	if (m.RecordedBy == "") != (m.LaunchEvidence == nil) {
		return fmt.Errorf("normalization launch provenance is incomplete")
	}
	launchPath := NormalizationPath(key, norm, NormalizationLaunchEvidenceName)
	if result {
		launchPath = NormalizePrefix(key, norm) + "/" + NormalizationLaunchEvidenceName
	}
	if m.RecordedBy != "" {
		if m.RecordedBy != "orchestration" || m.Outcome != "failed" || (m.Classification != string(reviewer.LaunchFailed) && m.Classification != string(reviewer.TimedOut)) ||
			m.Instruction != nil || m.NormalizationOutput != nil || m.CallLog != nil || m.ExecutionEvidence != nil || m.DiscardedNormalization != nil {
			return fmt.Errorf("normalization launch provenance is invalid")
		}
		if validateLinked(*m.LaunchEvidence) != nil || m.LaunchEvidence.SizeBytes < 1 || m.LaunchEvidence.SizeBytes > artifacts.MaxManifestBytes ||
			m.LaunchEvidence.Path != launchPath {
			return fmt.Errorf("normalization launch evidence identity is invalid")
		}
	}
	if m.Instruction != nil {
		version := m.Instruction.Version
		if m.Instruction.Path != NormalizationInstructionName || version != findings.NormalizationInstructionVersion || m.Instruction.SizeBytes < 1 || !artifacts.ValidSHA256(m.Instruction.SHA256) {
			return fmt.Errorf("normalization instruction identity is invalid")
		}
	}
	if m.CallLog != nil && (m.CallLog.Path != NormalizationCallLogName || m.CallLog.SizeBytes < 1 || !artifacts.ValidSHA256(m.CallLog.SHA256)) {
		return fmt.Errorf("normalization call log identity is invalid")
	}
	if e := m.ExecutionEvidence; e != nil && result {
		if !validResultEvidence(NormalizeResultPath(key, norm), e) {
			return fmt.Errorf("normalize result evidence identity is invalid")
		}
	} else if e != nil {
		prefix := NormalizationPath(key, norm, "evidence/")
		step := strings.TrimSuffix(prefix, "/evidence/")
		parts, err := agentoutput.ValidateReference(step, e.Path, e.SHA256, e.SizeBytes, e.Complete, e.Gap)
		if err != nil || (!parts && (artifacts.ValidRelativePath(e.Path) != nil || !strings.HasPrefix(e.Path, prefix) || !strings.HasSuffix(e.Path, "/index.json"))) {
			return fmt.Errorf("normalization evidence identity is invalid")
		}
		if e.Complete && (!artifacts.ValidSHA256(e.SHA256) || e.SizeBytes < 1 || e.Gap != "") {
			return fmt.Errorf("normalization evidence completeness is invalid")
		}
		if !e.Complete && (e.Gap == "" || (e.SHA256 != "" && !artifacts.ValidSHA256(e.SHA256))) {
			return fmt.Errorf("normalization evidence gap is missing")
		}
	}
	switch m.Outcome {
	case "success":
		if m.Input == nil || m.Instruction == nil || m.CallLog == nil || m.ExecutionEvidence == nil || m.NormalizationOutput == nil || m.DiscardedNormalization != nil {
			return fmt.Errorf("successful normalization attempt is missing a required reference")
		}
		if m.NormalizationOutput.Path != NormalizationOutputName || m.NormalizationOutput.SizeBytes < 1 || !artifacts.ValidSHA256(m.NormalizationOutput.SHA256) {
			return fmt.Errorf("normalization output identity is invalid")
		}
	case "failed":
		if m.NormalizationOutput != nil {
			return fmt.Errorf("failed normalization attempt retained output")
		}
		if m.Classification == string(reviewer.CredentialDetected) {
			if m.DiscardedNormalization == nil || !artifacts.ValidSHA256(m.DiscardedNormalization.SHA256) || m.DiscardedNormalization.Reason != string(reviewer.CredentialDetected) {
				return fmt.Errorf("credential-rejected normalization is missing discarded output identity")
			}
		} else if m.DiscardedNormalization != nil {
			return fmt.Errorf("normalization discarded output identity is invalid")
		}
	}
	return nil
}

// NormalizationLaunchEvidence retains the trusted orchestration failure for an
// normalization task that never produced a container manifest.
type NormalizationLaunchEvidence struct {
	SchemaVersion          string `json:"schema_version"`
	RecordedAt             string `json:"recorded_at"`
	RunID                  string `json:"run_id"`
	ReviewerID             string `json:"reviewer_id,omitempty"`
	Provider               string `json:"provider"`
	ProviderAttemptID      string `json:"provider_attempt_id"`
	ConsolidationAttemptID string `json:"normalization_attempt_id"`
	ExecutionARN           string `json:"execution_arn"`
	TaskARN                string `json:"task_arn,omitempty"`
	Error                  string `json:"error"`
	Cause                  string `json:"cause,omitempty"`
	CauseWithheld          bool   `json:"cause_withheld,omitempty"`
}

// SafeLaunchCause reports whether an orchestration cause may be retained.
func SafeLaunchCause(cause string) bool {
	return len(cause) <= maxLaunchCauseBytes && utf8.ValidString(cause) && reviewer.SafeDiagnostic([]byte(cause)) && !reviewer.ContainsCredential([]byte(cause))
}

// ValidateNormalizationLaunchEvidence checks one evidence document in isolation.
func ValidateNormalizationLaunchEvidence(e NormalizationLaunchEvidence) error {
	if e.SchemaVersion != NormalizationLaunchEvidenceSchema || !artifacts.ValidID(e.RunID) || !artifacts.ValidID(e.ProviderAttemptID) ||
		!artifacts.ValidID(e.ConsolidationAttemptID) || !ValidReviewerKey(e.Provider, e.ReviewerID) {
		return fmt.Errorf("normalization launch evidence is invalid")
	}
	if _, err := time.Parse(time.RFC3339Nano, e.RecordedAt); err != nil {
		return fmt.Errorf("normalization launch evidence is invalid")
	}
	for _, field := range []string{e.ExecutionARN, e.TaskARN, e.Error} {
		if len(field) > 2048 || !reviewer.SafeDiagnostic([]byte(field)) || reviewer.ContainsCredential([]byte(field)) {
			return fmt.Errorf("normalization launch evidence is invalid")
		}
	}
	if e.ExecutionARN == "" || e.Error == "" || (e.CauseWithheld && e.Cause != "") || !SafeLaunchCause(e.Cause) {
		return fmt.Errorf("normalization launch evidence is invalid")
	}
	return nil
}

// VerifyNormalizationLaunchEvidence cross-links verified launch evidence bytes to
// the orchestration manifest that references them.
func VerifyNormalizationLaunchEvidence(raw []byte, m NormalizationAttempt) error {
	if m.RecordedBy != "orchestration" || m.LaunchEvidence == nil {
		return fmt.Errorf("normalization launch provenance is invalid")
	}
	var e NormalizationLaunchEvidence
	if err := DecodeJSON(raw, &e); err != nil {
		return fmt.Errorf("normalization launch evidence is invalid")
	}
	if err := ValidateNormalizationLaunchEvidence(e); err != nil {
		return err
	}
	if e.RunID != m.RunID || e.Provider != m.Provider || e.ReviewerID != m.ReviewerID || e.ProviderAttemptID != m.ProviderAttemptID || e.ConsolidationAttemptID != m.ConsolidationAttemptID {
		return fmt.Errorf("normalization launch evidence linkage is invalid")
	}
	if (e.Error == "States.Timeout") != (m.Classification == string(reviewer.TimedOut)) {
		return fmt.Errorf("normalization timeout classification does not match orchestration evidence")
	}
	return nil
}

// FidelityWarnings is the protected advisory-warning artifact of one Consolidate attempt.
// Reasons are model judgments: keep them in this artifact, never in logs.
type FidelityWarnings struct {
	SchemaVersion          string                  `json:"schema_version"`
	RunID                  string                  `json:"run_id"`
	ConsolidationAttemptID string                  `json:"normalization_attempt_id"`
	Warnings               []FidelityWarningRecord `json:"warnings"`
}

// FidelityWarningRecord links one flagged finding to its reviewer instance,
// committed normalization (original span and normalized comment) and published group.
type FidelityWarningRecord struct {
	FindingID           string       `json:"finding_id"`
	ReviewerID          string       `json:"reviewer_id,omitempty"`
	Provider            string       `json:"provider"`
	ProviderAttemptID   string       `json:"provider_attempt_id"`
	Normalization       LinkedObject `json:"extraction"`
	GroupRepresentative string       `json:"group_representative"`
	Selected            bool         `json:"selected"`
	Reason              string       `json:"reason"`
}

// DecodeFidelityWarnings strictly decodes and validates a warnings artifact.
func DecodeFidelityWarnings(data []byte) (FidelityWarnings, error) {
	var doc FidelityWarnings
	if err := decodeJSONLimit(data, &doc, MaxWarningsBytes); err != nil {
		return FidelityWarnings{}, err
	}
	if err := ValidateFidelityWarnings(doc); err != nil {
		return FidelityWarnings{}, err
	}
	return doc, nil
}

// ValidateFidelityWarnings checks identities; it cannot judge the reasons.
func ValidateFidelityWarnings(doc FidelityWarnings) error {
	if doc.SchemaVersion != FidelityWarningsSchema || !artifacts.ValidID(doc.RunID) || !artifacts.ValidID(doc.ConsolidationAttemptID) || doc.Warnings == nil {
		return fmt.Errorf("fidelity warnings identity is invalid")
	}
	for _, w := range doc.Warnings {
		if w.FindingID == "" || w.GroupRepresentative == "" || w.Selected != (w.FindingID == w.GroupRepresentative) ||
			!ValidReviewerKey(w.Provider, w.ReviewerID) || !artifacts.ValidID(w.ProviderAttemptID) {
			return fmt.Errorf("fidelity warning identity is invalid")
		}
		if validateLinked(w.Normalization) != nil || !IsNormalizeCommit(w.Normalization.Path, ReviewerKey(w.Provider, w.ReviewerID), doc.ConsolidationAttemptID) {
			return fmt.Errorf("fidelity warning normalization identity is invalid")
		}
		if strings.TrimSpace(w.Reason) == "" || !utf8.ValidString(w.Reason) || reviewer.ContainsCredential([]byte(w.Reason)) {
			return fmt.Errorf("fidelity warning reason is invalid")
		}
	}
	return nil
}
