package manifests

const (
	ProviderAttemptSchema          = "provider-attempt-manifest.v1"
	NormalizationAttemptSchema     = "normalization-attempt-manifest.v1"
	RunManifestSchema              = "run-manifest.v1"
	ClassificationArtifactTransfer = "artifact_transfer_failed"
)

// ProviderAttempt is the provider-attempt completion marker.
type ProviderAttempt struct {
	SchemaVersion         string           `json:"schema_version"`
	RunID                 string           `json:"run_id"`
	ProviderAttemptID     string           `json:"provider_attempt_id"`
	Provider              string           `json:"provider"`
	Input                 InputIdentity    `json:"input"`
	Model                 string           `json:"model"`
	Reasoning             string           `json:"reasoning"`
	Outcome               string           `json:"outcome"`
	Classification        string           `json:"classification"`
	StartedAt             string           `json:"started_at"`
	CompletedAt           string           `json:"completed_at"`
	ElapsedMS             int64            `json:"elapsed_ms"`
	NativeExitCode        *int             `json:"native_exit_code,omitempty"`
	NativeSignal          string           `json:"native_signal,omitempty"`
	ContainerExitCode     *int             `json:"container_exit_code,omitempty"`
	CheckoutIntegrity     string           `json:"checkout_integrity,omitempty"`
	NativeOutput          *RetainedObject  `json:"native_output,omitempty"`
	DiscardedNativeOutput *DiscardedObject `json:"discarded_native_output,omitempty"`
}

// InputIdentity binds the attempt to the exact run manifest consumed from S3.
type InputIdentity struct {
	RunManifestPath      string `json:"run_manifest_path"`
	RunManifestSHA256    string `json:"run_manifest_sha256"`
	RunManifestSizeBytes int64  `json:"run_manifest_size_bytes"`
}

// RetainedObject is a valid body stored next to an attempt manifest.
type RetainedObject struct {
	Path      string `json:"path"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

// DiscardedObject retains a credential-rejected digest without a body or size.
type DiscardedObject struct {
	SHA256 string `json:"sha256"`
	Reason string `json:"reason"`
}

// NormalizationAttempt is the normalization-attempt completion marker.
type NormalizationAttempt struct {
	SchemaVersion             string              `json:"schema_version"`
	RunID                     string              `json:"run_id"`
	Provider                  string              `json:"provider"`
	ProviderAttemptID         string              `json:"provider_attempt_id"`
	NormalizationAttemptID    string              `json:"normalization_attempt_id"`
	Input                     *NormalizationInput `json:"input,omitempty"`
	Model                     string              `json:"model"`
	Reasoning                 string              `json:"reasoning"`
	Outcome                   string              `json:"outcome"`
	Classification            string              `json:"classification"`
	StartedAt                 string              `json:"started_at"`
	CompletedAt               string              `json:"completed_at"`
	ElapsedMS                 int64               `json:"elapsed_ms"`
	NativeExitCode            *int                `json:"native_exit_code,omitempty"`
	NativeSignal              string              `json:"native_signal,omitempty"`
	ContainerExitCode         *int                `json:"container_exit_code,omitempty"`
	RawModelOutputSHA256      string              `json:"raw_model_output_sha256,omitempty"`
	AcceptedInlineCount       *int                `json:"accepted_inline_count,omitempty"`
	RelocatedInlineCount      *int                `json:"relocated_inline_count,omitempty"`
	Instruction               *VersionedObject    `json:"instruction,omitempty"`
	OutputSchema              *VersionedObject    `json:"output_schema,omitempty"`
	NormalizedOutput          *RetainedObject     `json:"normalized_output,omitempty"`
	DiscardedNormalizedOutput *DiscardedObject    `json:"discarded_normalized_output,omitempty"`
}

// NormalizationInput binds a normalization attempt to immutable upstream objects.
type NormalizationInput struct {
	RunManifest     LinkedObject `json:"run_manifest"`
	ProviderAttempt LinkedObject `json:"provider_attempt"`
	NativeOutput    LinkedObject `json:"native_output"`
	Diff            LinkedObject `json:"diff"`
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

// ObjectIdentity is a path/size/SHA-256 triple used in finalization requests.
type ObjectIdentity struct {
	Path      string `json:"path"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}
