package githubcli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

const commandOutputLimit = 32 << 20

// Runner executes one host command. Stdout is returned; errors must not include
// credentials or unbounded output.
type Runner func(ctx context.Context, name string, args []string, opts RunOpts) ([]byte, error)

// RunOpts is the subprocess boundary for git and gh.
type RunOpts struct {
	Dir   string
	Env   []string
	Stdin []byte
	// ManageProcessGroup is for noninteractive preparation commands whose
	// children must stop before the checkout or invocation can be released.
	ManageProcessGroup bool
	// Before, when set, is the last thing a Runner does before it starts the
	// process; if it fails, nothing is started and its error is returned.
	Before func(context.Context) error
}

// Run executes a host command with a closed environment and bounded output.
func Run(ctx context.Context, name string, args []string, opts RunOpts) ([]byte, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	path, err := exec.LookPath(name)
	if err != nil {
		return nil, fmt.Errorf("%s is not installed", name)
	}
	stdout := &limitedBuffer{limit: commandOutputLimit}
	stderr := &limitedBuffer{limit: 1 << 16}
	var storageCause, probeCleanup error
	if name == "git" && opts.Dir != "" {
		// Inspect the live stream, before the caller or Git's next operation can
		// reclaim partial objects. Text only triggers a real local allocation probe;
		// it is never itself exhaustion evidence.
		stderr.observe = func() {
			if storageCause == nil && (bytes.Contains(stderr.buf.Bytes(), []byte("No space left on device")) || bytes.Contains(stderr.buf.Bytes(), []byte("Disk quota exceeded"))) {
				storageCause, probeCleanup = storageProbe(opts.Dir)
				stderr.observe = nil // one bounded probe per command, even on noisy failures
			}
		}
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = opts.Dir
	cmd.Env = opts.Env
	if cmd.Env == nil {
		cmd.Env = []string{}
	}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if len(opts.Stdin) > 0 {
		cmd.Stdin = bytes.NewReader(opts.Stdin)
	} else {
		cmd.Stdin = nil
	}
	cmd.WaitDelay = 4 * time.Second
	if opts.Before != nil {
		if err := opts.Before(ctx); err != nil {
			return nil, err
		}
	}
	runErr := runCommand(ctx, cmd, opts.ManageProcessGroup)
	if probeCleanup != nil {
		runErr = errors.Join(runErr, probeCleanup)
	}
	if runErr != nil || stdout.overflow {
		exitCode := -1
		if cmd.ProcessState != nil {
			exitCode = cmd.ProcessState.ExitCode()
		}
		cause := runErr
		if runErr != nil && storageCause != nil {
			cause = errors.Join(cause, storageCause)
		}
		// Managed commands record cancellation at cmd.Cancel, not after group
		// cleanup. A start rejected with ctx.Err also carries that exact cause.
		if opts.ManageProcessGroup && ctx.Err() != nil && runErr == ctx.Err() {
			cause = errors.Join(cause, context.Cause(ctx))
		}
		if ctxErr := ctx.Err(); !opts.ManageProcessGroup && ctxErr != nil {
			if cause == nil {
				cause = ctxErr
			} else if !errors.Is(cause, ctxErr) {
				cause = errors.Join(cause, ctxErr)
			}
		}
		return stdout.buf.Bytes(), &CommandError{
			Name:           name,
			ExitCode:       exitCode,
			Stdout:         append([]byte(nil), stdout.buf.Bytes()...),
			Stderr:         append([]byte(nil), stderr.buf.Bytes()...),
			Cause:          cause,
			StdoutOverflow: stdout.overflow,
			StderrOverflow: stderr.overflow,
		}
	}
	return stdout.buf.Bytes(), nil
}

type limitedBuffer struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
	observe  func()
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.observe != nil {
		defer b.observe()
	}
	if b.overflow {
		return len(p), nil
	}
	if b.buf.Len()+len(p) > b.limit {
		b.overflow = true
		remain := b.limit - b.buf.Len()
		if remain > 0 {
			_, _ = b.buf.Write(p[:remain])
		}
		return len(p), nil
	}
	return b.buf.Write(p)
}

// Unlink before allocating: the open inode stays on the same filesystem,
// but can never enter the checkout/archive or require removal after Git exits.
func storageProbe(dir string) (cause, cleanup error) {
	f, err := os.CreateTemp(dir, ".mar-capacity-*")
	if err != nil {
		return err, nil
	}
	if err = os.Remove(f.Name()); err != nil {
		return nil, errors.Join(fmt.Errorf("Git capacity probe could not be unlinked: %w", err), f.Close())
	}
	err = allocateStorageProbe(f)
	if err == nil {
		err = f.Sync()
	}
	return err, f.Close()
}

// AllowEnv copies the named process environment variables.
func AllowEnv(names ...string) []string {
	want := map[string]struct{}{}
	for _, name := range names {
		want[name] = struct{}{}
	}
	var env []string
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		if _, ok := want[key]; ok {
			env = append(env, item)
		}
	}
	return env
}

// WithEnv appends KEY=value pairs to a copied environment.
func WithEnv(base []string, pairs ...string) []string {
	out := append([]string{}, base...)
	out = append(out, pairs...)
	return out
}

// Env is the closed environment for gh. It never invents a token.
func Env() []string {
	return WithEnv(AllowEnv(
		"PATH", "HOME", "LANG", "LC_ALL", "LC_CTYPE",
		"CURL_CA_BUNDLE", "SSL_CERT_DIR", "SSL_CERT_FILE", "TMPDIR",
		"GH_TOKEN", "GH_HOST", "GH_CONFIG_DIR", "GH_ENTERPRISE_TOKEN",
		"XDG_CONFIG_HOME", "XDG_STATE_HOME", "GH_ENTERPRISE_HOST",
	), "GH_PROMPT_DISABLED=1", "GH_PAGER=cat")
}

// CommandError is a secret-safe subprocess failure. Callers may inspect Stdout
// and Stderr for HTTP status tokens only.
type CommandError struct {
	Cause          error
	StdoutOverflow bool
	StderrOverflow bool
	Name           string
	ExitCode       int
	Stdout         []byte
	Stderr         []byte
}

func (e *CommandError) Unwrap() error { return e.Cause }

func (e *CommandError) Error() string {
	if e == nil {
		return "command failed"
	}
	return e.Name + " failed"
}
