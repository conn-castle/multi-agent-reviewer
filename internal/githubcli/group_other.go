//go:build !linux

package githubcli

import (
	"context"
	"os/exec"
)

// Trusted Lambda runs on Linux; other supported local hosts retain the
// existing CommandContext process cancellation behavior.
func runCommand(_ context.Context, cmd *exec.Cmd, _ bool) error { return cmd.Run() }
