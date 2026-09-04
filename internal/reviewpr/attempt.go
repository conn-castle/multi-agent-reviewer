package reviewpr

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

const attemptManifestSchema = "provider-attempt-manifest.v1"

// ClassificationArtifactTransfer is a handoff failure, distinct from model failure.
const ClassificationArtifactTransfer reviewer.Classification = "artifact_transfer_failed"

// AttemptManifest is the provider-attempt completion marker.
type AttemptManifest struct {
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

// RetainedObject is a valid native body stored next to the attempt manifest.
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

func encodeAttempt(manifest AttemptManifest) ([]byte, error) {
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("provider attempt manifest could not be encoded")
	}
	return append(raw, '\n'), nil
}

func outcomeOf(class reviewer.Classification) string {
	if class == reviewer.Success {
		return "success"
	}
	return "failed"
}

func elapsedMS(started, completed time.Time) int64 {
	ms := completed.Sub(started).Milliseconds()
	if ms < 0 {
		return 0
	}
	return ms
}
