//go:build linux

package githubcli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCancelledTrustedCommandKillsAndVerifiesChildren(t *testing.T) {
	root := t.TempDir()
	pidfile := filepath.Join(root, "child.pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := Run(ctx, "sh", []string{"-c", "sleep 60 & echo $! > child.pid; wait"}, RunOpts{Dir: root, ManageProcessGroup: true})
		done <- err
	}()
	deadline := time.Now().Add(time.Second)
	var pid int
	for {
		raw, err := os.ReadFile(pidfile)
		if err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("child never started")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel failed to join command")
	}
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err == nil && !strings.Contains(string(raw), ") Z ") {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatal("child alive after Run returns", string(raw))
	}
}

func TestSuccessfulTrustedCommandDoesNotLeaveBackgroundChild(t *testing.T) {
	root := t.TempDir()
	_, err := Run(context.Background(), "sh", []string{"-c", "sleep 60 >/dev/null 2>&1 & echo $! > child.pid"}, RunOpts{Dir: root, ManageProcessGroup: true})
	if err != nil {
		// CommandError.Error names only the command; report why it failed.
		var commandErr *CommandError
		if errors.As(err, &commandErr) {
			t.Fatalf("%v: exit=%d cause=%v", err, commandErr.ExitCode, commandErr.Cause)
		}
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "child.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err == nil && !strings.Contains(string(stat), ") Z ") {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatal("background child survived successful trusted command", string(stat))
	}
}

func TestRunProcessGroupsAreScopedToPreparation(t *testing.T) {
	for _, managed := range []bool{false, true} {
		out, err := Run(context.Background(), "sh", []string{"-c", "echo $$; ps -o pgid= -p $$"}, RunOpts{Env: []string{"PATH=" + os.Getenv("PATH")}, ManageProcessGroup: managed})
		if err != nil {
			t.Fatal(err)
		}
		fields := strings.Fields(string(out))
		if len(fields) != 2 {
			t.Fatalf("pid/group output: %q", out)
		}
		pid, _ := strconv.Atoi(fields[0])
		group, _ := strconv.Atoi(fields[1])
		if managed && group != pid || !managed && group != syscall.Getpgrp() {
			t.Fatalf("managed=%t pid=%d group=%d caller_group=%d", managed, pid, group, syscall.Getpgrp())
		}
	}
}

func TestGitCapacityProbeNeverLeavesCheckoutFiles(t *testing.T) {
	root := t.TempDir()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\necho 'No space left on device' >&2\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	_, err := Run(context.Background(), "git", nil, RunOpts{Dir: root, ManageProcessGroup: true})
	if err == nil || errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		t.Fatalf("stderr on healthy storage must not prove capacity: %v", err)
	}
	entries, readErr := os.ReadDir(root)
	if readErr != nil || len(entries) != 0 {
		t.Fatalf("probe contaminated checkout: %v %v", entries, readErr)
	}
}

func TestManagedCommandRetainsActualCancellationCause(t *testing.T) {
	original := errors.New("original captured budget exhausted")
	ctx, cancel := context.WithTimeoutCause(context.Background(), 20*time.Millisecond, original)
	defer cancel()
	_, err := Run(ctx, "sh", []string{"-c", "sleep 60 & wait"}, RunOpts{ManageProcessGroup: true, Env: []string{"PATH=" + os.Getenv("PATH")}})
	if !errors.Is(err, original) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("managed cancellation lost actual budget cause: %v", err)
	}
}
