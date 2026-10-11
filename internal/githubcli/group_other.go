//go:build !linux

package githubcli

import "os/exec"

// Trusted Lambda runs on Linux; other supported local hosts retain the
// existing CommandContext process cancellation behavior.
func commandGroup(cmd *exec.Cmd) func() error { return func() error { return nil } }
