package manifests

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

const (
	ExtractionAttemptSchema        = "extraction-attempt-manifest.v1"
	ExtractionLaunchEvidenceSchema = "extraction-launch-evidence.v1"
	FidelityWarningsSchema         = "fidelity-warnings.v1"

	// Extraction-relative object names. The source stays canonical in the
	// provider attempt: the extraction manifest links it by hash instead of
	// storing a separate source object. The call log still records each call's
	// exact model input, which embeds the source.
	ExtractionInstructionName    = "instruction"
	ExtractionOutputName         = "extraction-output"
	ExtractionCallLogName        = "call-log"
	ExtractionLaunchEvidenceName = "launch-evidence"

	maxLaunchCauseBytes = 64 << 10
	// Warning reasons come from one bounded grouping response.
	// MaxWarningsBytes bounds both transport and decoding of the warning artifact.
	MaxWarningsBytes = 4 * normalize.OutputLimitBytes
)

// ExtractionStatus is a branch's derived extraction outcome. It is never a
// boolean: a failed extraction is not a native reconciliation failure.
type ExtractionStatus string

const (
	// ExtractionRecorded means a verified successful extraction manifest.
	ExtractionRecorded ExtractionStatus = "recorded"
	// ExtractionFailed is terminal but not successful: a failed, missing,
	// invalid or uncommitted extraction manifest.
	ExtractionFailed ExtractionStatus = "failed"
	// ExtractionSkippedNativeFailure means the native review failed, so no
	// extraction was started.
	ExtractionSkippedNativeFailure ExtractionStatus = "skipped_native_failure"
)

// ExtractionAttempt is the immutable per-source extraction completion marker.
// It is written last, after every object it references.
type ExtractionAttempt struct {
	Agent                  string                      `json:"agent,omitempty"`
	SchemaVersion          string                      `json:"schema_version"`
	RunID                  string                      `json:"run_id"`
	ReviewerID             string                      `json:"reviewer_id,omitempty"`
	Provider               string                      `json:"provider"`
	ProviderAttemptID      string                      `json:"provider_attempt_id"`
	NormalizationAttemptID string                      `json:"normalization_attempt_id"`
	Input                  *ExtractionInput            `json:"input,omitempty"`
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
	ExtractionOutput       *RetainedObject             `json:"extraction_output,omitempty"`
	CallLog                *RetainedObject             `json:"call_log,omitempty"`
	ExecutionEvidence      *reviewer.EvidenceReference `json:"execution_evidence,omitempty"`
	DiscardedExtraction    *DiscardedObject            `json:"discarded_extraction,omitempty"`
}

// ExtractionInput binds an extraction to the exact run snapshot, provider
// completion marker and immutable native source it consumed.
type ExtractionInput struct {
	RunManifest     LinkedObject `json:"run_manifest"`
	ProviderAttempt LinkedObject `json:"provider_attempt"`
	Source          LinkedObject `json:"source"`
}

func (m ExtractionAttempt) ReviewerKey() string { return ReviewerKey(m.Provider, m.ReviewerID) }

// ExtractionPath is the run-relative path of one extraction object.
func ExtractionPath(reviewerKey, normalizationAttemptID, name string) string {
	return "extraction/" + reviewerKey + "/" + normalizationAttemptID + "/" + name
}

// ExtractionAttemptPath is the run-relative extraction manifest path.
func ExtractionAttemptPath(reviewerKey, normalizationAttemptID string) string {
	return ExtractionPath(reviewerKey, normalizationAttemptID, "manifest.json")
}

// DecodeExtractionAttempt strictly decodes and validates an extraction manifest.
func DecodeExtractionAttempt(data []byte) (ExtractionAttempt, error) {
	var m ExtractionAttempt
	if err := DecodeJSON(data, &m); err != nil {
		return ExtractionAttempt{}, err
	}
	if err := validateExtractionAttempt(m); err != nil {
		return ExtractionAttempt{}, err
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

func validateExtractionAttempt(m ExtractionAttempt) error {
	if m.SchemaVersion != ExtractionAttemptSchema {
		return fmt.Errorf("extraction attempt schema is invalid")
	}
	if !artifacts.ValidID(m.RunID) || !artifacts.ValidID(m.ProviderAttemptID) || !artifacts.ValidID(m.NormalizationAttemptID) || !ValidReviewerKey(m.Provider, m.ReviewerID) {
		return fmt.Errorf("extraction attempt identity is invalid")
	}
	if len(m.Failure) > 2048 || !reviewer.SafeDiagnostic([]byte(m.Failure)) || reviewer.ContainsCredential([]byte(m.Failure)) {
		return fmt.Errorf("unsafe extraction failure detail")
	}
	if err := ValidateAttemptOutcome(m.Outcome, m.Classification); err != nil {
		return err
	}
	if err := validateTimes(m.StartedAt, m.CompletedAt, m.ElapsedMS); err != nil {
		return err
	}
	key, norm := m.ReviewerKey(), m.NormalizationAttemptID
	if m.Input != nil {
		in := m.Input
		if validateLinked(in.RunManifest) != nil || in.RunManifest.Path != "run-manifest.json" || in.RunManifest.SizeBytes < 1 {
			return fmt.Errorf("extraction run manifest identity is invalid")
		}
		if validateLinked(in.ProviderAttempt) != nil || in.ProviderAttempt.Path != ProviderAttemptPath(m.Provider, m.ProviderAttemptID) || in.ProviderAttempt.SizeBytes < 1 {
			return fmt.Errorf("extraction provider attempt identity is invalid")
		}
		if validateLinked(in.Source) != nil || in.Source.Path != ProviderOutputPath(m.Provider, m.ProviderAttemptID) || in.Source.SizeBytes < 1 {
			return fmt.Errorf("extraction source identity is invalid")
		}
	}
	// Early failures can precede a verified model selection. Completed model work always names its agent.
	if !reviewsettings.Known(m.Agent) && (m.Agent != "" || m.Model != "" || m.Outcome == "success") {
		return fmt.Errorf("extraction agent is invalid")
	}
	if (m.Model == "") != (m.Reasoning == "") || strings.TrimSpace(m.Model) != m.Model || strings.TrimSpace(m.Reasoning) != m.Reasoning {
		return fmt.Errorf("extraction attempt model is invalid")
	}
	if m.Input != nil && m.Model == "" {
		return fmt.Errorf("extraction attempt model is invalid")
	}
	if (m.RecordedBy == "") != (m.LaunchEvidence == nil) {
		return fmt.Errorf("extraction launch provenance is incomplete")
	}
	if m.RecordedBy != "" {
		if m.RecordedBy != "orchestration" || m.Outcome != "failed" || (m.Classification != string(reviewer.LaunchFailed) && m.Classification != string(reviewer.TimedOut)) ||
			m.Instruction != nil || m.ExtractionOutput != nil || m.CallLog != nil || m.ExecutionEvidence != nil || m.DiscardedExtraction != nil {
			return fmt.Errorf("extraction launch provenance is invalid")
		}
		if validateLinked(*m.LaunchEvidence) != nil || m.LaunchEvidence.SizeBytes < 1 || m.LaunchEvidence.SizeBytes > artifacts.MaxManifestBytes ||
			m.LaunchEvidence.Path != ExtractionPath(key, norm, ExtractionLaunchEvidenceName) {
			return fmt.Errorf("extraction launch evidence identity is invalid")
		}
	}
	if m.Instruction != nil {
		version := m.Instruction.Version
		if m.Instruction.Path != ExtractionInstructionName || version != normalize.ExtractionInstructionVersion || m.Instruction.SizeBytes < 1 || !artifacts.ValidSHA256(m.Instruction.SHA256) {
			return fmt.Errorf("extraction instruction identity is invalid")
		}
	}
	if m.CallLog != nil && (m.CallLog.Path != ExtractionCallLogName || m.CallLog.SizeBytes < 1 || !artifacts.ValidSHA256(m.CallLog.SHA256)) {
		return fmt.Errorf("extraction call log identity is invalid")
	}
	if e := m.ExecutionEvidence; e != nil {
		prefix := ExtractionPath(key, norm, "evidence/")
		step := strings.TrimSuffix(prefix, "/evidence/")
		parts, err := agentoutput.ValidateReference(step, e.Path, e.SHA256, e.SizeBytes, e.Complete, e.Gap)
		if err != nil || (!parts && (artifacts.ValidRelativePath(e.Path) != nil || !strings.HasPrefix(e.Path, prefix) || !strings.HasSuffix(e.Path, "/index.json"))) {
			return fmt.Errorf("extraction evidence identity is invalid")
		}
		if e.Complete && (!artifacts.ValidSHA256(e.SHA256) || e.SizeBytes < 1 || e.Gap != "") {
			return fmt.Errorf("extraction evidence completeness is invalid")
		}
		if !e.Complete && (e.Gap == "" || (e.SHA256 != "" && !artifacts.ValidSHA256(e.SHA256))) {
			return fmt.Errorf("extraction evidence gap is missing")
		}
	}
	switch m.Outcome {
	case "success":
		if m.Input == nil || m.Instruction == nil || m.CallLog == nil || m.ExecutionEvidence == nil || m.ExtractionOutput == nil || m.DiscardedExtraction != nil {
			return fmt.Errorf("successful extraction attempt is missing a required reference")
		}
		if m.ExtractionOutput.Path != ExtractionOutputName || m.ExtractionOutput.SizeBytes < 1 || !artifacts.ValidSHA256(m.ExtractionOutput.SHA256) {
			return fmt.Errorf("extraction output identity is invalid")
		}
	case "failed":
		if m.ExtractionOutput != nil {
			return fmt.Errorf("failed extraction attempt retained output")
		}
		if m.Classification == string(reviewer.CredentialDetected) {
			if m.DiscardedExtraction == nil || !artifacts.ValidSHA256(m.DiscardedExtraction.SHA256) || m.DiscardedExtraction.Reason != string(reviewer.CredentialDetected) {
				return fmt.Errorf("credential-rejected extraction is missing discarded output identity")
			}
		} else if m.DiscardedExtraction != nil {
			return fmt.Errorf("extraction discarded output identity is invalid")
		}
	}
	return nil
}

// ExtractionLaunchEvidence retains the trusted orchestration failure for an
// extraction task that never produced a container manifest.
type ExtractionLaunchEvidence struct {
	SchemaVersion          string `json:"schema_version"`
	RecordedAt             string `json:"recorded_at"`
	RunID                  string `json:"run_id"`
	ReviewerID             string `json:"reviewer_id,omitempty"`
	Provider               string `json:"provider"`
	ProviderAttemptID      string `json:"provider_attempt_id"`
	NormalizationAttemptID string `json:"normalization_attempt_id"`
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

// ValidateExtractionLaunchEvidence checks one evidence document in isolation.
func ValidateExtractionLaunchEvidence(e ExtractionLaunchEvidence) error {
	if e.SchemaVersion != ExtractionLaunchEvidenceSchema || !artifacts.ValidID(e.RunID) || !artifacts.ValidID(e.ProviderAttemptID) ||
		!artifacts.ValidID(e.NormalizationAttemptID) || !ValidReviewerKey(e.Provider, e.ReviewerID) {
		return fmt.Errorf("extraction launch evidence is invalid")
	}
	if _, err := time.Parse(time.RFC3339Nano, e.RecordedAt); err != nil {
		return fmt.Errorf("extraction launch evidence is invalid")
	}
	for _, field := range []string{e.ExecutionARN, e.TaskARN, e.Error} {
		if len(field) > 2048 || !reviewer.SafeDiagnostic([]byte(field)) || reviewer.ContainsCredential([]byte(field)) {
			return fmt.Errorf("extraction launch evidence is invalid")
		}
	}
	if e.ExecutionARN == "" || e.Error == "" || (e.CauseWithheld && e.Cause != "") || !SafeLaunchCause(e.Cause) {
		return fmt.Errorf("extraction launch evidence is invalid")
	}
	return nil
}

// VerifyExtractionLaunchEvidence cross-links verified launch evidence bytes to
// the orchestration manifest that references them.
func VerifyExtractionLaunchEvidence(raw []byte, m ExtractionAttempt) error {
	if m.RecordedBy != "orchestration" || m.LaunchEvidence == nil {
		return fmt.Errorf("extraction launch provenance is invalid")
	}
	var e ExtractionLaunchEvidence
	if err := DecodeJSON(raw, &e); err != nil {
		return fmt.Errorf("extraction launch evidence is invalid")
	}
	if err := ValidateExtractionLaunchEvidence(e); err != nil {
		return err
	}
	if e.RunID != m.RunID || e.Provider != m.Provider || e.ReviewerID != m.ReviewerID || e.ProviderAttemptID != m.ProviderAttemptID || e.NormalizationAttemptID != m.NormalizationAttemptID {
		return fmt.Errorf("extraction launch evidence linkage is invalid")
	}
	if (e.Error == "States.Timeout") != (m.Classification == string(reviewer.TimedOut)) {
		return fmt.Errorf("extraction timeout classification does not match orchestration evidence")
	}
	return nil
}

// FidelityWarnings is the protected advisory-warning artifact of one grouping.
// Reasons are model judgments: keep them in this artifact, never in logs.
type FidelityWarnings struct {
	SchemaVersion          string                  `json:"schema_version"`
	RunID                  string                  `json:"run_id"`
	NormalizationAttemptID string                  `json:"normalization_attempt_id"`
	Warnings               []FidelityWarningRecord `json:"warnings"`
}

// FidelityWarningRecord links one flagged finding to its reviewer instance,
// committed extraction (original span and normalized comment) and published group.
type FidelityWarningRecord struct {
	FindingID           string       `json:"finding_id"`
	ReviewerID          string       `json:"reviewer_id,omitempty"`
	Provider            string       `json:"provider"`
	ProviderAttemptID   string       `json:"provider_attempt_id"`
	Extraction          LinkedObject `json:"extraction"`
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
	if doc.SchemaVersion != FidelityWarningsSchema || !artifacts.ValidID(doc.RunID) || !artifacts.ValidID(doc.NormalizationAttemptID) || doc.Warnings == nil {
		return fmt.Errorf("fidelity warnings identity is invalid")
	}
	for _, w := range doc.Warnings {
		if w.FindingID == "" || w.GroupRepresentative == "" || w.Selected != (w.FindingID == w.GroupRepresentative) ||
			!ValidReviewerKey(w.Provider, w.ReviewerID) || !artifacts.ValidID(w.ProviderAttemptID) {
			return fmt.Errorf("fidelity warning identity is invalid")
		}
		if validateLinked(w.Extraction) != nil || w.Extraction.Path != ExtractionAttemptPath(ReviewerKey(w.Provider, w.ReviewerID), doc.NormalizationAttemptID) {
			return fmt.Errorf("fidelity warning extraction identity is invalid")
		}
		if strings.TrimSpace(w.Reason) == "" || !utf8.ValidString(w.Reason) || reviewer.ContainsCredential([]byte(w.Reason)) {
			return fmt.Errorf("fidelity warning reason is invalid")
		}
	}
	return nil
}
