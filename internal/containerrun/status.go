package containerrun

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// MaxStatusBytes bounds a container-written status.json.
const MaxStatusBytes = 64 * 1024

// ReadStatusFile reads the status.json a reviewer or normalizer container
// wrote to outputDir. It returns nil when no status exists, or when the status
// is success and allowSuccess is set (the container exited zero). Otherwise it
// returns the recorded classified failure, or invalid_output when the file is
// not a bounded regular file, is malformed, or names a classification a
// container may not claim.
func ReadStatusFile(outputDir, provider string, allowSuccess bool) error {
	path := filepath.Join(outputDir, "status.json")
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return reviewerClass(reviewer.InvalidOutput, provider, "status", "status file could not be read")
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return reviewerClass(reviewer.InvalidOutput, provider, "status", "status file is not a regular file")
	}
	if info.Size() > MaxStatusBytes {
		_ = file.Close()
		return reviewerClass(reviewer.InvalidOutput, provider, "status", "status file exceeds size limit")
	}
	data, err := io.ReadAll(io.LimitReader(file, MaxStatusBytes+1))
	_ = file.Close()
	if err != nil || int64(len(data)) > MaxStatusBytes {
		return reviewerClass(reviewer.InvalidOutput, provider, "status", "status file could not be read")
	}
	var status struct {
		DiscardedSHA256 string                  `json:"discarded_sha256"`
		Classification  reviewer.Classification `json:"classification"`
		Phase           string                  `json:"phase"`
		Message         string                  `json:"message"`
		ExitCode        *int                    `json:"exit_code"`
		Signal          string                  `json:"signal"`
	}
	if err := json.Unmarshal(data, &status); err != nil {
		return reviewerClass(reviewer.InvalidOutput, provider, "status", "status file could not be parsed")
	}
	if allowSuccess && status.Classification == reviewer.Success {
		return nil
	}
	if !acceptableStatusClassification(status.Classification) {
		return reviewerClass(reviewer.InvalidOutput, provider, "status", "status file contains unrecognized classification")
	}
	if status.Classification == reviewer.CredentialDetected && !artifacts.ValidSHA256(status.DiscardedSHA256) {
		return reviewerClass(reviewer.InvalidOutput, provider, "status", "credential rejection has no valid discarded digest")
	}
	if status.ExitCode != nil && (*status.ExitCode < 0 || *status.ExitCode > 255) {
		return reviewerClass(reviewer.InvalidOutput, provider, "status", "status file contains invalid exit code")
	}
	if len(status.Signal) > 64 {
		return reviewerClass(reviewer.InvalidOutput, provider, "status", "status file contains invalid signal")
	}
	phase := status.Phase
	if phase == "" {
		phase = "review"
	} else if len(phase) > 64 {
		return reviewerClass(reviewer.InvalidOutput, provider, "status", "status file contains invalid phase")
	}
	message := status.Message
	if message == "" {
		message = string(status.Classification)
	}
	return &reviewer.Error{
		DiscardedSHA256: status.DiscardedSHA256,
		Provider:        provider,
		Classification:  status.Classification,
		Phase:           phase,
		Message:         message,
		ExitCode:        status.ExitCode,
		Signal:          status.Signal,
	}
}

// acceptableStatusClassification lists the failures a container may report.
// Success is never a failure, and artifact transfer is host-only.
func acceptableStatusClassification(class reviewer.Classification) bool {
	switch class {
	case reviewer.InvalidRequest,
		reviewer.CredentialDetected,
		reviewer.UsageLimit,
		reviewer.AuthenticationRequired,
		reviewer.LaunchFailed,
		reviewer.NativeFailed,
		reviewer.InvalidOutput,
		reviewer.TimedOut,
		reviewer.Cancelled:
		return true
	default:
		return false
	}
}
