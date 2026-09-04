package reviewer

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestNativeRunnerAllowlistExcludesMeteredKeys(t *testing.T) {
	bin := buildFakeCLI(t)
	t.Setenv("OPENAI_API_KEY", "sk-test-openai-should-not-leak")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test-should-not-leak")
	t.Setenv("GITHUB_TOKEN", "ghp_should-not-leak")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-should-not-leak")
	t.Setenv("DATABASE_URL", "postgres://user:pass@localhost/db")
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
	for _, leaked := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GITHUB_TOKEN", "AWS_SECRET_ACCESS_KEY", "DATABASE_URL", "sk-test-openai", "ghp_"} {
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

func TestNativeRunnerTreatsWaitDelayAsSuccess(t *testing.T) {
	bin := buildFakeCLI(t)
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{
		Path: bin,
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
	if !strings.Contains(string(result.Stdout), "native review") {
		t.Fatalf("stdout=%q", result.Stdout)
	}
}
