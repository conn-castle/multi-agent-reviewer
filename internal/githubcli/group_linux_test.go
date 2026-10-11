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
		_, err := Run(ctx, "sh", []string{"-c", "sleep 60 & echo $! > child.pid; wait"}, RunOpts{Dir: root})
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
	_, err := Run(context.Background(), "sh", []string{"-c", "sleep 60 >/dev/null 2>&1 & echo $! > child.pid"}, RunOpts{Dir: root})
	if err != nil {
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
