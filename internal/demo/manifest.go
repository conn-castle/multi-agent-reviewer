package demo

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// Manifest is the safe execution record. It never contains native streams or
// credentials.
type Manifest struct {
	Provider             string `json:"provider"`
	Outcome              string `json:"outcome"`
	BaseCommit           string `json:"base_commit"`
	HeadCommit           string `json:"head_commit"`
	CheckoutDigest       string `json:"checkout_digest"`
	Model                string `json:"model"`
	Reasoning            string `json:"reasoning"`
	ReviewIntensity      string `json:"review_intensity,omitempty"`
	StartedAt            string `json:"started_at"`
	CompletedAt          string `json:"completed_at"`
	Elapsed              string `json:"elapsed"`
	Termination          string `json:"termination"`
	NativeExitCode       *int   `json:"native_exit_code,omitempty"`
	NativeSignal         string `json:"native_signal,omitempty"`
	FailurePhase         string `json:"failure_phase,omitempty"`
	Failure              string `json:"failure,omitempty"`
	CheckoutIntegrity    string `json:"checkout_integrity"`
	ArtifactRelativePath string `json:"artifact_relative_path,omitempty"`
	ArtifactSizeBytes    int64  `json:"artifact_size_bytes,omitempty"`
	ArtifactSHA256       string `json:"artifact_sha256,omitempty"`
}

type providerResult struct {
	Provider  string
	Manifest  Manifest
	Output    string
	Elapsed   time.Duration
	Err       error
	Container string
	HostPIDs  []int
}

func writeManifest(path string, manifest Manifest) error {
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func artifactMeta(path string) (size int64, sum string, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, "", err
	}
	digest := sha256.Sum256(data)
	return int64(len(data)), hex.EncodeToString(digest[:]), nil
}

func relativeArtifact(runDir, outputPath string) string {
	rel, err := filepath.Rel(runDir, outputPath)
	if err != nil {
		return outputPath
	}
	return rel
}

func outcomeOf(class reviewer.Classification) string {
	if class == reviewer.Success {
		return "success"
	}
	return "failed"
}
