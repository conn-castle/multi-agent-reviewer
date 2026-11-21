//go:build !linux

package githubcli

import (
	"context"
	"os/exec"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

// Trusted Lambda runs on Linux; other supported local hosts retain the
// existing CommandContext process cancellation behavior.
func runCommand(ctx context.Context, cmd *exec.Cmd, managed bool) error {
	// Only a CommandContext command has a cancel to wrap; setting one on any
	// other command would make Start fail.
	if cancel := cmd.Cancel; managed && cancel != nil {
		cmd.Cancel = func() error {
			logctx.StopRequested(ctx, logctx.StopReason(ctx), "native_process")
			return cancel()
		}
	}
	return cmd.Run()
}
