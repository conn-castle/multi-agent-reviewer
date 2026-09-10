package githubcli

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"testing"
	"time"
)

func TestRunUsesClosedEnvironmentWhenEnvIsNil(t *testing.T) {
	t.Setenv("GH_TOKEN", "should-not-leak")
	out, err := Run(context.Background(), "env", nil, RunOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte("GH_TOKEN")) || bytes.Contains(out, []byte("should-not-leak")) {
		t.Fatalf("inherited parent environment:\n%s", out)
	}
}

func TestRunPreservesExplicitEnv(t *testing.T) {
	out, err := Run(context.Background(), "env", nil, RunOpts{Env: []string{"CUSTOM_VAR=ok"}})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out, []byte("CUSTOM_VAR=ok")) {
		t.Fatalf("explicit env lost:\n%s", out)
	}
}

func TestRunPreservesExecFailureCause(t *testing.T) {
	_, err := Run(context.Background(), "sh", []string{"-c", "printf 'secret-out'; printf 'secret-err' >&2; exit 7"}, RunOpts{})
	var ce *CommandError
	var exitErr *exec.ExitError
	if !errors.As(err, &ce) || !errors.As(err, &exitErr) || ce.ExitCode != 7 || ce.Cause == nil {
		t.Fatalf("lost exec cause: %v", err)
	}
	if !bytes.Equal(ce.Stdout, []byte("secret-out")) || !bytes.Equal(ce.Stderr, []byte("secret-err")) {
		t.Fatalf("lost streams: stdout=%q stderr=%q", ce.Stdout, ce.Stderr)
	}
	if err.Error() != "sh failed" {
		t.Fatalf("unsafe command error: %q", err)
	}
}

func TestRunCancelledCommandUnwrapsContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := Run(ctx, "sleep", []string{"10"}, RunOpts{})
	var ce *CommandError
	if !errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &ce) {
		t.Fatalf("lost cancellation: %v", err)
	}
}

func TestRunOutputOverflowIsCommandError(t *testing.T) {
	_, err := Run(context.Background(), "sh", []string{"-c", "head -c 70000 /dev/zero >&2; exit 1"}, RunOpts{})
	var ce *CommandError
	if !errors.As(err, &ce) || !ce.StderrOverflow || ce.ExitCode != 1 {
		t.Fatalf("lost overflow: %v", err)
	}
}

func TestRunStderrOverflowOnSuccessDoesNotFail(t *testing.T) {
	out, err := Run(context.Background(), "sh", []string{"-c", "printf ok; head -c 70000 /dev/zero >&2"}, RunOpts{})
	if err != nil {
		t.Fatalf("stderr truncation invalidated success: %v", err)
	}
	if !bytes.Equal(out, []byte("ok")) {
		t.Fatalf("stdout=%q", out)
	}
}
