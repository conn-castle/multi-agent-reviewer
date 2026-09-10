package reviewpr

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func classifyRunFailure(provider string, err error) error {
	if err == nil {
		return nil
	}
	var classified *reviewer.Error
	if errors.As(err, &classified) {
		return err
	}
	class := reviewer.Classify(err)
	if class == reviewer.Success {
		class = reviewer.NativeFailed
	}
	return reviewerClass(provider, class, "docker-wait", err.Error())
}

func isAcceptableStatusClassification(class reviewer.Classification) bool {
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

const maxStatusBytes = 64 * 1024

func readStatus(outputDir, provider string) error {
	path := filepath.Join(outputDir, "status.json")
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return reviewerClass(provider, reviewer.InvalidOutput, "status", "status file could not be read")
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return reviewerClass(provider, reviewer.InvalidOutput, "status", "status file is not a regular file")
	}
	if info.Size() > maxStatusBytes {
		_ = file.Close()
		return reviewerClass(provider, reviewer.InvalidOutput, "status", "status file exceeds size limit")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxStatusBytes+1))
	_ = file.Close()
	if err != nil || int64(len(data)) > maxStatusBytes {
		return reviewerClass(provider, reviewer.InvalidOutput, "status", "status file could not be read")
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
		return reviewerClass(provider, reviewer.InvalidOutput, "status", "status file could not be parsed")
	}
	if !isAcceptableStatusClassification(status.Classification) {
		return reviewerClass(provider, reviewer.InvalidOutput, "status", "status file contains unrecognized classification")
	}
	if status.Classification == reviewer.CredentialDetected && !artifacts.ValidSHA256(status.DiscardedSHA256) {
		return reviewerClass(provider, reviewer.InvalidOutput, "status", "credential rejection has no valid discarded digest")
	}
	if status.ExitCode != nil && (*status.ExitCode < 0 || *status.ExitCode > 255) {
		return reviewerClass(provider, reviewer.InvalidOutput, "status", "status file contains invalid exit code")
	}
	if len(status.Signal) > 64 {
		return reviewerClass(provider, reviewer.InvalidOutput, "status", "status file contains invalid signal")
	}
	phase := status.Phase
	if phase == "" {
		phase = "review"
	} else if len(phase) > 64 {
		return reviewerClass(provider, reviewer.InvalidOutput, "status", "status file contains invalid phase")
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
