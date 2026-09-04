package reviewpr

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func gitRevParse(ctx context.Context, dir string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "HEAD")
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
	}
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func checkoutIntegrity(ctx context.Context, dir, wantHead string) string {
	head, err := gitRevParse(ctx, dir)
	if err != nil || head != wantHead {
		return "mutated"
	}
	cmd := exec.CommandContext(ctx, "git", "status", "--porcelain", "--untracked-files=all", "--ignored")
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
	}
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) != "" {
		return "mutated"
	}
	return "clean"
}

func isAcceptableStatusClassification(class reviewer.Classification) bool {
	switch class {
	case reviewer.InvalidRequest,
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
		Classification reviewer.Classification `json:"classification"`
		Phase          string                  `json:"phase"`
		Message        string                  `json:"message"`
		ExitCode       *int                    `json:"exit_code"`
		Signal         string                  `json:"signal"`
	}
	if err := json.Unmarshal(data, &status); err != nil {
		return reviewerClass(provider, reviewer.InvalidOutput, "status", "status file could not be parsed")
	}
	if !isAcceptableStatusClassification(status.Classification) {
		return reviewerClass(provider, reviewer.InvalidOutput, "status", "status file contains unrecognized classification")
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
		Provider:       provider,
		Classification: status.Classification,
		Phase:          phase,
		Message:        message,
		ExitCode:       status.ExitCode,
		Signal:         status.Signal,
	}
}
