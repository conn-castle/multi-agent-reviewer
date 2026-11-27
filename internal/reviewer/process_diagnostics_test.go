package reviewer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func processEvents(t *testing.T, dir string) []map[string]any {
	t.Helper()
	var events []map[string]any
	for _, chunk := range readEvidenceIndex(t, dir).Chunks {
		if chunk.Stream != "process" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			var event map[string]any
			if err := json.Unmarshal([]byte(line), &event); err != nil {
				t.Fatal(err)
			}
			events = append(events, event)
		}
	}
	return events
}

func TestProcessDiagnosticsDistinguishNativeExitAndHostTermination(t *testing.T) {
	for _, test := range []struct {
		name, script string
		timeout      time.Duration
		signal       bool
	}{
		{"exit", "printf 'done'; exit 7", time.Second, false},
		{"native-signal", "printf 'done'; kill -KILL $$", time.Second, false},
		{"deadline", "trap '' TERM; printf 'ready'; while :; do :; done", 200 * time.Millisecond, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), test.timeout)
			defer cancel()
			result, err := (NativeRunner{}).Run(ctx, ProcessSpec{Path: "/bin/sh", Args: []string{"-c", test.script}, Evidence: &EvidenceConfig{Directory: dir, Prefix: "output"}})
			defer result.Zero()
			if err == nil {
				t.Fatal("expected failure")
			}
			events := processEvents(t, dir)
			var exited map[string]any
			var signals []string
			for _, event := range events {
				switch event["event"] {
				case "exit":
					exited = event
				case "signal":
					signals = append(signals, event["signal"].(string))
				}
			}
			if exited == nil || exited["max_rss_kib"] == nil || exited["user_cpu_ms"] == nil {
				t.Fatalf("missing exit resource evidence: %v", events)
			}
			if test.signal {
				if len(signals) != 2 || exited["cancellation"] != "context deadline exceeded" || exited["signal"] != "killed" {
					t.Fatalf("termination not traceable: %v", events)
				}
			} else if test.name == "native-signal" {
				if len(signals) != 0 || exited["signal"] != "killed" || exited["cancellation"] != nil {
					t.Fatalf("native signal confused with host termination: %v", events)
				}
			} else if len(signals) != 0 || exited["exit_code"] != float64(7) {
				t.Fatalf("native exit confused with cancellation: %v", events)
			}
			if exited["stdout"].(map[string]any)["bytes"].(float64) == 0 {
				t.Fatal("missing output consumption evidence")
			}
		})
	}
}

func TestKernelSnapshotCountersAndMissingMeasurements(t *testing.T) {
	root := t.TempDir()
	proc := filepath.Join(root, "proc")
	cg := filepath.Join(root, "cgroup")
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(proc, "self/cgroup"), "0::/task\n")
	write(filepath.Join(proc, "self/mountinfo"), "1 0 0:1 / "+cg+" ro - cgroup2 cgroup rw\n")
	write(filepath.Join(cg, "task/cpu.stat"), "usage_usec 100\nnr_throttled 7\nthrottled_usec 900\n")
	write(filepath.Join(cg, "task/memory.events"), "oom 1\noom_kill 1\n")
	write(filepath.Join(proc, "42/stat"), "42 (PRIVATE NAME (nested)) R 1 42 42 0 0 0 0 0 0 0 123 45 0 0 20 0 3 0 99 4096 2\n")
	s := kernelSnapshot(proc, cg, 42)
	if s["cpu.stat"] != "usage_usec 100\nnr_throttled 7\nthrottled_usec 900" || s["memory.events"] != "oom 1\noom_kill 1" {
		t.Fatalf("lost pressure evidence: %v", s)
	}
	ps := s["processes"].([]map[string]any)
	if len(ps) != 1 || ps[0]["user_cpu_ticks"] != int64(123) || ps[0]["rss_pages"] != int64(2) {
		t.Fatalf("wrong process counters: %v", ps)
	}
	b, _ := json.Marshal(s)
	if strings.Contains(string(b), "PRIVATE") {
		t.Fatal("process name leaked")
	}
	if !strings.Contains(string(b), "memory.current") {
		t.Fatal("unavailable measurement silently absent")
	}
}

func TestFargateCgroupMountIsRelativeToContainerNotHost(t *testing.T) {
	const root = "/ecs/f07920548864426fa8cdaec40872ffce/f07920548864426fa8cdaec40872ffce-2112007601"
	mounts := "100 90 0:27 " + root + " /sys/fs/cgroup/cpu,cpuacct ro - cgroup cgroup rw,cpu,cpuacct\n" +
		"101 90 0:28 " + root + " /sys/fs/cgroup/memory ro - cgroup cgroup rw,memory\n"
	for _, controller := range []string{"cpu", "cpuacct", "memory"} {
		want := "/sys/fs/cgroup/cpu,cpuacct"
		if controller == "memory" {
			want = "/sys/fs/cgroup/memory"
		}
		if got := cgroupMountPath(mounts, "/sys/fs/cgroup", root, controller); got != want {
			t.Fatalf("%s: got %q, want %q", controller, got, want)
		}
	}
	if got := cgroupMountPath(mounts, "/sys/fs/cgroup", root, ""); got != "" {
		t.Fatalf("invented v2 mount: %s", got)
	}
}

// Run in the actual provider container, with Docker CPU/memory limits and no
// credentials or network, to prove we can observe the deployed kernel surface.
func TestContainerResourceDiagnostics(t *testing.T) {
	if os.Getenv("MAR_RESOURCE_DIAGNOSTICS_TEST") != "1" {
		t.Skip("explicit container check")
	}
	s := kernelSnapshot("/proc", "/sys/fs/cgroup", syscall.Getpgrp())
	for _, alternatives := range [][]string{{"cpu.stat"}, {"memory.current", "memory.usage_in_bytes"}, {"memory.max", "memory.limit_in_bytes"}, {"memory.events", "memory.oom_control"}} {
		found := false
		for _, key := range alternatives {
			if _, ok := s[key]; ok {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing container resource measurement %v: %v", alternatives, s["unavailable"])
		}
	}
	if len(s["processes"].([]map[string]any)) == 0 {
		t.Fatal("container process group missing")
	}
}

func TestResourceDiagnosticsOOMChild(t *testing.T) {
	if os.Getenv("MAR_DIAGNOSTICS_OOM_CHILD") != "1" {
		t.Skip("subprocess only")
	}
	if err := os.WriteFile("/proc/self/oom_score_adj", []byte("1000"), 0600); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 256<<20)
	for i := range b {
		b[i] = 1
	}
	time.Sleep(10 * time.Second)
	runtime.KeepAlive(b)
}

func TestContainerOOMIsDistinguishableFromHostCancellation(t *testing.T) {
	if os.Getenv("MAR_DIAGNOSTICS_OOM_TEST") != "1" {
		t.Skip("explicit memory-limited container check")
	}
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	result, err := (NativeRunner{}).Run(ctx, ProcessSpec{Path: exe, Args: []string{"-test.run=^TestResourceDiagnosticsOOMChild$"}, ExtraEnv: []EnvAssignment{{Name: "MAR_DIAGNOSTICS_OOM_CHILD", Value: "1"}}, Evidence: &EvidenceConfig{Directory: dir, Prefix: "output"}})
	defer result.Zero()
	if err == nil || ctx.Err() != nil || result.Signal != "killed" {
		t.Fatalf("expected native OOM kill without host cancellation: %v, %v", result.Signal, err)
	}
	found := false
	for _, event := range processEvents(t, dir) {
		if event["event"] == "signal" {
			t.Fatal("host sent a termination signal")
		}
		if events, ok := event["memory.events"].(string); ok && strings.Contains(events, "oom_kill 1") {
			found = true
		}
	}
	if !found {
		t.Fatal("native kill lacks OOM evidence")
	}
}

type stalledDiagnosticWriter struct{ entered, release chan struct{} }

func (w stalledDiagnosticWriter) Write(p []byte) (int, error) {
	close(w.entered)
	<-w.release
	return len(p), nil
}

func TestOutputConsumptionStallIsObservable(t *testing.T) {
	inner := stalledDiagnosticWriter{make(chan struct{}), make(chan struct{})}
	w := &observedOutput{writer: inner}
	done := make(chan struct{})
	go func() { _, _ = w.Write([]byte("secret native output")); close(done) }()
	<-inner.entered
	if w.snapshot()["pending_since"] == (*time.Time)(nil) {
		t.Fatal("blocked consumer looks idle")
	}
	close(inner.release)
	<-done
	s := w.snapshot()
	if s["bytes"] != int64(20) || s["pending_since"] != (*time.Time)(nil) {
		t.Fatalf("bad consumption evidence: %v", s)
	}
}

func TestBlockedEvidenceUploadDoesNotDelayNativeTermination(t *testing.T) {
	store := &blockedEvidenceStore{started: make(chan struct{}), release: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	pidFile, payload := filepath.Join(dir, "pid"), filepath.Join(dir, "payload")
	if err := os.WriteFile(payload, fullEvidencePart(), 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	defer func() {
		cancel()
		close(store.release)
		select {
		case err := <-done:
			if Classify(err) != Cancelled {
				t.Errorf("lost cancellation cause: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("runner did not finish after uploader release")
		}
	}()
	go func() {
		result, err := (NativeRunner{}).Run(ctx, ProcessSpec{Path: "/bin/sh", Args: []string{"-c", `echo $$ > "$1"; trap '' TERM; cat "$2"; while :; do sleep 1; done`, "sh", pidFile, payload}, Evidence: &EvidenceConfig{Store: store, Bucket: "test", Prefix: "output", Sealed: &SealedCaptureConfig{Identity: testCaptureIdentity()}}})
		result.Zero()
		done <- err
	}()
	select {
	case <-store.started:
	case <-time.After(3 * time.Second):
		t.Fatal("native output did not reach blocked uploader")
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if syscall.Kill(pid, 0) == syscall.ESRCH {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("logging blocked termination of the native process")
}
