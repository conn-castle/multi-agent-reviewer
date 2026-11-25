package manifests

import "github.com/conn-castle/multi-agent-reviewer/internal/reviewer"

const (
	ProviderAttemptSchema          = "provider-attempt-manifest.v3"
	ConsolidationAttemptSchema     = "normalization-attempt-manifest.v7"
	LaunchEvidenceSchema           = "provider-launch-evidence.v1"
	RunManifestSchema              = "run-manifest.v2"
	ClassificationArtifactTransfer = "artifact_transfer_failed"
	ScopeAggregate                 = "aggregate"
	ScopeNormalize                 = "normalize"
	MaxLaunchAttempt               = 2
	// UnresolvedSelection is the model and reasoning of an attempt that failed
	// before its snapshot and settings were resolved. It is never a model name.
	UnresolvedSelection = "unresolved"
)

// ProviderAttempt is the provider-attempt completion marker.
type ProviderAttempt struct {
	ReviewerLabel         string                      `json:"reviewer_label,omitempty"`
	ReviewIntensity       string                      `json:"review_intensity,omitempty"`
	ReviewerID            string                      `json:"reviewer_id,omitempty"`
	Failure               string                      `json:"failure,omitempty"`
	ExecutionEvidence     *reviewer.EvidenceReference `json:"execution_evidence,omitempty"`
	RecordedBy            string                      `json:"recorded_by,omitempty"`
	LaunchEvidence        *LinkedObject               `json:"launch_evidence,omitempty"`
	SchemaVersion         string                      `json:"schema_version"`
	RunID                 string                      `json:"run_id"`
	ProviderAttemptID     string                      `json:"provider_attempt_id"`
	Provider              string                      `json:"provider"`
	Input                 InputIdentity               `json:"input"`
	Model                 string                      `json:"model"`
	Reasoning             string                      `json:"reasoning"`
	Outcome               string                      `json:"outcome"`
	Classification        string                      `json:"classification"`
	StartedAt             string                      `json:"started_at"`
	CompletedAt           string                      `json:"completed_at"`
	ElapsedMS             int64                       `json:"elapsed_ms"`
	NativeExitCode        *int                        `json:"native_exit_code,omitempty"`
	NativeSignal          string                      `json:"native_signal,omitempty"`
	ContainerExitCode     *int                        `json:"container_exit_code,omitempty"`
	CheckoutIntegrity     string                      `json:"checkout_integrity,omitempty"`
	NativeOutput          *RetainedObject             `json:"native_output,omitempty"`
	DiscardedNativeOutput *DiscardedObject            `json:"discarded_native_output,omitempty"`
}

func ReviewerKey(provider, id string) string {
	if id != "" {
		return id
	}
	return provider
}
func (p ProviderAttempt) ReviewerKey() string { return ReviewerKey(p.Provider, p.ReviewerID) }

// UnverifiedInput identifies a v3 failure recorded before the run snapshot was
// consumed. The canonical path is known, but no digest or size is asserted.
// Successful reviews and partially populated identities never use this state.
func (p ProviderAttempt) UnverifiedInput() bool {
	return p.SchemaVersion == ProviderAttemptSchema && p.Outcome == "failed" && p.RecordedBy == "" &&
		p.Input.RunManifestPath == "run-manifest.json" &&
		p.Input.RunManifestSHA256 == "" && p.Input.RunManifestSizeBytes == 0
}
func (p ConsolidationProviderInput) ReviewerKey() string {
	return ReviewerKey(p.Provider, p.ReviewerID)
}

// InputIdentity binds the attempt to the exact run manifest consumed from S3.
type InputIdentity struct {
	RunManifestPath      string `json:"run_manifest_path"`
	RunManifestSHA256    string `json:"run_manifest_sha256"`
	RunManifestSizeBytes int64  `json:"run_manifest_size_bytes"`
}

// RetainedObject identifies the body. Inline bodies have no separate path.
type RetainedObject struct {
	Path      string `json:"path,omitempty"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

// DiscardedObject retains a credential-rejected digest without a body or size.
type DiscardedObject struct {
	SHA256 string `json:"sha256"`
	Reason string `json:"reason"`
}

// ConsolidationAttempt is the run-scoped normalization-attempt completion marker.
type ConsolidationAttempt struct {
	Agent                       string                      `json:"agent,omitempty"`
	Failure                     string                      `json:"failure,omitempty"`
	SchemaVersion               string                      `json:"schema_version"`
	RunID                       string                      `json:"run_id"`
	ConsolidationAttemptID      string                      `json:"normalization_attempt_id"`
	Input                       *ConsolidationInput         `json:"input,omitempty"`
	Model                       string                      `json:"model"`
	Reasoning                   string                      `json:"reasoning"`
	Outcome                     string                      `json:"outcome"`
	Classification              string                      `json:"classification"`
	StartedAt                   string                      `json:"started_at"`
	CompletedAt                 string                      `json:"completed_at"`
	ElapsedMS                   int64                       `json:"elapsed_ms"`
	NativeExitCode              *int                        `json:"native_exit_code,omitempty"`
	NativeSignal                string                      `json:"native_signal,omitempty"`
	ContainerExitCode           *int                        `json:"container_exit_code,omitempty"`
	RawModelOutputSHA256        string                      `json:"raw_model_output_sha256,omitempty"`
	Instruction                 *VersionedObject            `json:"instruction,omitempty"`
	OutputSchema                *VersionedObject            `json:"output_schema,omitempty"`
	ConsolidatedOutput          *RetainedObject             `json:"normalized_output,omitempty"`
	CallLog                     *RetainedObject             `json:"call_log,omitempty"`
	ExecutionEvidence           *reviewer.EvidenceReference `json:"execution_evidence,omitempty"`
	Warnings                    *RetainedObject             `json:"warnings,omitempty"`
	DiscardedConsolidatedOutput *DiscardedObject            `json:"discarded_normalized_output,omitempty"`
}

// ConsolidationInput binds a run-scoped consolidation attempt to immutable
// objects. Consolidation reads verified per-reviewer Normalize results.
type ConsolidationInput struct {
	RunManifest LinkedObject                 `json:"run_manifest"`
	Diff        LinkedObject                 `json:"diff"`
	Providers   []ConsolidationProviderInput `json:"providers"`
}

// ConsolidationProviderInput names one committed provider attempt consumed by
// aggregate normalization. Failed attempts have no native body. In v7 every
// successful attempt links its committed normalization manifest.
type ConsolidationProviderInput struct {
	ReviewerID        string        `json:"reviewer_id,omitempty"`
	Provider          string        `json:"provider"`
	ProviderAttemptID string        `json:"provider_attempt_id"`
	AttemptManifest   LinkedObject  `json:"attempt_manifest"`
	NativeOutput      *LinkedObject `json:"native_output,omitempty"`
	Normalization     *LinkedObject `json:"extraction,omitempty"`
}

// LinkedObject is one immutable S3 object identity relative to the run prefix.
type LinkedObject struct {
	Path      string `json:"path"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

// VersionedObject is a retained config artifact with a stable version identifier.
type VersionedObject struct {
	Path      string `json:"path"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
	Version   string `json:"version"`
}

// FixedObjectIdentity binds immutable bytes whose path is defined by the contract.
type FixedObjectIdentity struct {
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

// ObjectIdentity names and binds immutable bytes at a dynamic path.
type ObjectIdentity struct {
	Path      string `json:"path"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}
