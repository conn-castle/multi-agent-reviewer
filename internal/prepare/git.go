package prepare

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/retry"
)

var gitInherit = []string{
	"PATH",
	"HOME",
	"LANG",
	"LC_ALL",
	"LC_CTYPE",
	"CURL_CA_BUNDLE",
	"SSL_CERT_DIR",
	"SSL_CERT_FILE",
	"TMPDIR",
}

func gitEnv() []string {
	env := allowEnv(gitInherit...)
	return withEnv(env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_LFS_SKIP_SMUDGE=1",
		"GIT_OPTIONAL_LOCKS=0",
		// This short-lived checkout is archived immediately. Background Git
		// maintenance must not mutate its object database after fetch returns.
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=maintenance.auto",
		"GIT_CONFIG_VALUE_0=false",
		"GIT_ASKPASS=",
		"SSH_ASKPASS=",
		"GCM_INTERACTIVE=never",
	)
}

func gitFetchEnv() []string {
	env := gitEnv()
	env = append(env, allowEnv("GH_TOKEN", "GH_HOST", "GH_CONFIG_DIR", "GH_ENTERPRISE_TOKEN", "XDG_CONFIG_HOME", "XDG_STATE_HOME")...)
	return env
}

func (d Deps) git(ctx context.Context, dir string, args ...string) (string, error) {
	return d.gitEnv(ctx, dir, gitEnv(), args...)
}

func (d Deps) gitEnv(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	out, err := d.Run(ctx, "git", args, RunOpts{Dir: dir, Env: env})
	if err != nil {
		return "", failure.Wrap("git "+safeGitOp(args)+" failed", err)
	}
	return string(bytes.TrimRight(out, "\r\n")), nil
}

func (d Deps) gitFetch(ctx context.Context, dir, url string, refspecs []string) error {
	args := []string{
		"-c", "advice.detachedHead=false",
		"fetch", "--quiet", "--no-progress", "--no-tags", "--no-recurse-submodules",
		"--no-filter", "--no-write-fetch-head", "--end-of-options",
		url,
	}
	env := gitEnv()
	if strings.HasPrefix(url, "https://") || strings.HasPrefix(url, "http://") {
		args = append([]string{
			"-c", "credential.helper=",
			"-c", "credential.helper=!gh auth git-credential",
		}, args...)
		env = gitFetchEnv()
	}
	args = append(args, refspecs...)
	return retry.Do(ctx, "git_fetch", func() error {
		_, err := d.Run(ctx, "git", args, RunOpts{Dir: dir, Env: env})
		if err != nil {
			return classifyFetchFailure(err)
		}
		return nil
	}, transientFetchFailure)
}

// gitStepFailure is the MAR-authored failure of one snapshot git step. A git
// failure keeps its command error as the cause, and the message adds the
// MAR-read diagnosis that separates it from other git failures: output over
// the command output limit, or git's exit code. It never includes git output.
// A nil err (the command ran but its result was rejected) keeps message alone.
func gitStepFailure(message string, err error) error {
	if err == nil {
		return failure.New(message)
	}
	var command *CommandError
	if errors.As(err, &command) {
		switch {
		case command.StdoutOverflow:
			return failure.Wrap(message+": git output exceeds the preparation command output limit", err)
		case command.ExitCode >= 0:
			return failure.Wrap(fmt.Sprintf("%s (git exit code %d)", message, command.ExitCode), err)
		}
	}
	return failure.Wrap(message, err)
}

func safeGitOp(args []string) string {
	if len(args) == 0 {
		return "command"
	}
	for i, arg := range args {
		if arg == "--end-of-options" && i+1 < len(args) {
			return args[0]
		}
		if strings.Contains(arg, "://") {
			return args[0]
		}
	}
	if len(args) > 2 {
		return args[0]
	}
	return strings.Join(args, " ")
}
