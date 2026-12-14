package reviewer

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
)

func TestNativeRunnerPreservesRunResultWhenCleanupFails(t *testing.T) {
	for _, kind := range []string{"success", "nonzero", "timeout"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			command := "printf native-output; printf native-error >&2"
			cutoff := errors.New("native cutoff cause")
			want := NativeFailed
			if kind == "nonzero" {
				command += "; exit 7"
			}
			if kind == "timeout" {
				command += "; exec sleep 30"
				ctx, cancel = context.WithTimeoutCause(ctx, 250*time.Millisecond, cutoff)
				defer cancel()
				want = TimedOut
			}
			runner := NativeRunner{terminate: func(pid int, uid *uint32) error {
				// Actually stop our own child scope before injecting the
				// verification failure; no live test process is left behind.
				if err := terminateNative(pid, uid); err != nil {
					return err
				}
				return errors.New("forced cleanup failure PRIVATE_DIAGNOSTIC")
			}}
			result, err := runner.Run(ctx, ProcessSpec{Path: "/bin/sh", Args: []string{"-c", command}})
			defer result.Zero()
			if err == nil || Classify(err) != want || string(result.Stdout) != "native-output" || string(result.Stderr) != "native-error" || result.StartedAt.IsZero() || result.ExitedAt.IsZero() {
				t.Fatalf("lost native result: %+v, error=%v", result, err)
			}
			if kind == "nonzero" && result.ExitCode != 7 {
				t.Fatalf("exit code=%d", result.ExitCode)
			}
			var exit *exec.ExitError
			if kind == "nonzero" && (!errors.As(err, &exit) || exit.ExitCode() != 7) {
				t.Fatal("original native exit error lost")
			}
			if kind == "timeout" && (!errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, cutoff)) {
				t.Fatal("original timeout cause lost")
			}
			if !strings.Contains(FailureSummary(err), "termination") || strings.Contains(err.Error(), "PRIVATE_DIAGNOSTIC") {
				t.Fatal("cleanup failure missing or unsafe")
			}
		})
	}
}

func TestNativeRunnerAllowlistExcludesMeteredKeys(t *testing.T) {
	bin := buildFakeCLI(t)
	t.Setenv("OPENAI_API_KEY", "sk-test-openai-should-not-leak")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test-should-not-leak")
	t.Setenv("GITHUB_TOKEN", "ghp_should-not-leak")
	t.Setenv("GH_TOKEN", "gh-should-not-leak")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-should-not-leak")
	t.Setenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "/v2/credentials/secret")
	t.Setenv("DATABASE_URL", "postgres://user:pass@localhost/db")
	t.Setenv("MAR_DATABASE_URL", "postgres://user:pass@localhost/db")
	result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{
		Path: bin,
		ExtraEnv: []EnvAssignment{
			{Name: "REVIEW_FAKE_BEHAVIOR", Value: "print-env"},
			{Name: "HOME", Value: t.TempDir()},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	env := string(result.Stdout)
	for _, leaked := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GITHUB_TOKEN", "GH_TOKEN", "AWS_SECRET_ACCESS_KEY", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "DATABASE_URL", "MAR_DATABASE_URL", "sk-test-openai", "ghp_"} {
		if strings.Contains(env, leaked) {
			t.Fatalf("child environment leaked %q", leaked)
		}
	}
	if !strings.Contains(env, "HOME=") || !strings.Contains(env, "PATH=") {
		t.Fatalf("allowlisted names missing: %s", env)
	}
}

func TestNativeRunnerKillsDescendants(t *testing.T) {
	bin := buildFakeCLI(t)
	ready := filepath.Join(t.TempDir(), "ready")
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := (NativeRunner{}).Run(ctx, ProcessSpec{
			Path: bin,
			ExtraEnv: []EnvAssignment{
				{Name: "REVIEW_FAKE_BEHAVIOR", Value: "hang-descendant"},
				{Name: "REVIEW_FAKE_READY", Value: ready},
				{Name: "REVIEW_FAKE_CHILD_PID", Value: pidFile},
				{Name: "HOME", Value: t.TempDir()},
			},
		})
		done <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("descendant did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	err := <-done
	if Classify(err) != Cancelled && Classify(err) != TimedOut {
		t.Fatalf("classification = %s err=%v", Classify(err), err)
	}
	time.Sleep(terminateGrace + 500*time.Millisecond)
	data, readErr := os.ReadFile(pidFile)
	if readErr != nil {
		t.Fatalf("read child pid file: %v", readErr)
	}
	pid, convErr := strconv.Atoi(strings.TrimSpace(string(data)))
	if convErr != nil || pid <= 1 {
		t.Fatalf("child pid %q", data)
	}
	if err := syscall.Kill(pid, 0); err == nil {
		t.Fatalf("descendant pid %d survived cancellation", pid)
	}
}

func TestNativeRunnerAppliesCredentialAndClosedEnvironment(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("SysProcAttr.Credential requires root")
	}
	t.Setenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "/v2/credentials/secret")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-should-not-leak")
	t.Setenv("GH_TOKEN", "gh-should-not-leak")
	t.Setenv("MAR_DATABASE_URL", "postgres://user:pass@localhost/db")
	const uid, gid = 65532, 65532
	result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{
		Path:       "/bin/sh",
		Args:       []string{"-c", "id -u; id -g; if test -r /proc/" + strconv.Itoa(os.Getpid()) + "/environ; then exit 42; fi; env"},
		Credential: &syscall.Credential{Uid: uid, Gid: gid},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(result.Stdout), "65532\n65532\n") {
		t.Fatal("native process did not drop to the unprivileged identity")
	}
	env := string(result.Stdout)
	for _, leaked := range []string{"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_SECRET_ACCESS_KEY", "GH_TOKEN", "MAR_DATABASE_URL"} {
		if strings.Contains(env, leaked) {
			t.Fatalf("child environment leaked %q", leaked)
		}
	}
}

func TestNativeRunnerTreatsWaitDelayAsSuccess(t *testing.T) {
	bin := buildFakeCLI(t)
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	var evidence SealedEvidence
	result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{
		Path: bin,
		Evidence: &EvidenceConfig{Directory: t.TempDir(), Sealed: &SealedCaptureConfig{
			Identity: agentoutput.Invocation{Local: "localinvocation1"}, Result: &evidence,
		}},
		ExtraEnv: []EnvAssignment{
			{Name: "REVIEW_FAKE_BEHAVIOR", Value: "exit-holding-stdout"},
			{Name: "REVIEW_FAKE_CHILD_PID", Value: pidFile},
			{Name: "HOME", Value: t.TempDir()},
		},
	})
	defer func() {
		data, readErr := os.ReadFile(pidFile)
		if readErr != nil {
			return
		}
		pid, convErr := strconv.Atoi(strings.TrimSpace(string(data)))
		if convErr == nil && pid > 1 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}()
	if err != nil {
		t.Fatalf("wait delay classified as failure: %v", err)
	}
	if evidence.Metadata.Complete || evidence.Metadata.Gap != "native output pipe did not drain before its wait deadline" {
		t.Fatalf("pipe wait cut off capture without a gap: %+v", evidence.Metadata)
	}
	if !strings.Contains(string(result.Stdout), "native review") {
		t.Fatalf("stdout=%q", result.Stdout)
	}
}

func TestCancelledManagedSessionDoesNotCallContainerTerminator(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	groupCalled, containerCalled := false, false
	runner := NativeRunner{
		terminate: func(pid int, uid *uint32) error {
			groupCalled = true
			return terminateNative(pid, uid)
		},
		terminateContainer: func() error {
			containerCalled = true
			return nil
		},
	}
	result, err := runner.Run(ctx, ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "sleep 20"}, ManagedSession: true, verifyWholeNativeLifetime: true})
	defer result.Zero()
	if !errors.Is(err, context.DeadlineExceeded) || len(SecondaryFailures(err)) > 0 {
		t.Fatalf("err=%v, want DeadlineExceeded", err)
	}
	if !groupCalled || containerCalled || result.terminationConfirmed {
		t.Fatalf("group=%v container=%v confirmed=%v, want only its own process group terminated", groupCalled, containerCalled, result.terminationConfirmed)
	}
}
