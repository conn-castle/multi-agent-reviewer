package prepare

import (
	"context"

	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
)

// Runner executes one host command. Stdout is returned; errors must not include
// credentials or unbounded output.
type Runner = githubcli.Runner

// RunOpts is the subprocess boundary for git and gh.
type RunOpts = githubcli.RunOpts

// CommandError is a secret-safe subprocess failure. Callers may inspect Stdout
// and Stderr for HTTP status tokens only.
type CommandError = githubcli.CommandError

func hostRunner(ctx context.Context, name string, args []string, opts RunOpts) ([]byte, error) {
	opts.ManageProcessGroup = true
	return githubcli.Run(ctx, name, args, opts)
}

func allowEnv(names ...string) []string {
	return githubcli.AllowEnv(names...)
}

func withEnv(base []string, pairs ...string) []string {
	return githubcli.WithEnv(base, pairs...)
}
