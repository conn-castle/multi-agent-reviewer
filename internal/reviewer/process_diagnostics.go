package reviewer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Process diagnostics contain kernel counters, never argv, environment, file
// contents, or process names. They share the invocation's retained evidence.
type processDiagnostics struct {
	mu             sync.Mutex
	stream         io.Writer
	started        time.Time
	stdout, stderr *observedOutput
}

type observedOutput struct {
	mu           sync.Mutex
	writer       io.Writer
	Bytes        int64      `json:"bytes"`
	LastRead     time.Time  `json:"last_read"`
	PendingSince *time.Time `json:"pending_since,omitempty"`
	MaxWriteMS   int64      `json:"max_write_ms"`
}

func (w *observedOutput) Write(p []byte) (int, error) {
	start := time.Now().UTC()
	w.mu.Lock()
	w.LastRead, w.PendingSince = start, &start
	w.mu.Unlock()
	n, err := w.writer.Write(p)
	w.mu.Lock()
	w.Bytes += int64(n)
	w.PendingSince = nil
	if elapsed := time.Since(start).Milliseconds(); elapsed > w.MaxWriteMS {
		w.MaxWriteMS = elapsed
	}
	w.mu.Unlock()
	return n, err
}

func (w *observedOutput) snapshot() map[string]any {
	w.mu.Lock()
	defer w.mu.Unlock()
	return map[string]any{"bytes": w.Bytes, "last_read": w.LastRead, "pending_since": w.PendingSince, "max_write_ms": w.MaxWriteMS}
}

func newProcessDiagnostics(c *evidenceCapture, stdout, stderr io.Writer) *processDiagnostics {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	s := c.stream("process")
	c.mu.Unlock()
	return &processDiagnostics{stream: s, started: time.Now(), stdout: &observedOutput{writer: stdout}, stderr: &observedOutput{writer: stderr}}
}

func (d *processDiagnostics) event(kind string, fields map[string]any) {
	if d == nil {
		return
	}
	fields["event"], fields["time"], fields["elapsed_ms"] = kind, time.Now().UTC(), time.Since(d.started).Milliseconds()
	b, _ := json.Marshal(fields) // Only fixed schemas and kernel scalar data.
	d.mu.Lock()
	defer d.mu.Unlock()
	_, _ = d.stream.Write(append(b, '\n'))
}

func (d *processDiagnostics) monitor(pid int, observe func(map[string]any)) func() {
	if d == nil {
		return func() {}
	}
	stop, done := make(chan struct{}), make(chan struct{})
	sample := func(afterWait bool) {
		fields := kernelSnapshot("/proc", "/sys/fs/cgroup", pid)
		fields["after_wait"] = afterWait
		fields["stdout"], fields["stderr"] = d.stdout.snapshot(), d.stderr.snapshot()
		d.event("sample", fields)
		if !afterWait && observe != nil {
			observe(fields)
		}
	}
	go func() {
		defer close(done)
		sample(false)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				sample(false)
			case <-stop:
				sample(true)
				return
			}
		}
	}()
	return func() { close(stop); <-done }
}

// The native renderer spin is different from a slow model/network request or a
// busy child tool. Require continuous high CPU in the native PID itself and no
// stdout progress. Linux /proc stat CPU counters use USER_HZ (100 ticks/sec).
type antigravityStall struct {
	timeout     time.Duration
	previous    time.Time
	previousCPU int64
	busySince   time.Time
	started     time.Time
}

func (s *antigravityStall) observe(now time.Time, pid int, fields map[string]any) bool {
	if s.timeout <= 0 {
		return false
	}
	if s.started.IsZero() {
		s.started = now
	}
	var cpu int64
	found := false
	processes, _ := fields["processes"].([]map[string]any)
	for _, p := range processes {
		if p["pid"] == pid {
			cpu, found = p["user_cpu_ticks"].(int64)
			break
		}
	}
	stdout, ok := fields["stdout"].(map[string]any)
	if !found || !ok {
		s.previous = time.Time{}
		s.busySince = time.Time{}
		return false
	}
	last, _ := stdout["last_read"].(time.Time)
	if last.IsZero() {
		last = s.started
	}
	pending, _ := stdout["pending_since"].(*time.Time)
	if s.previous.IsZero() || now.Sub(s.previous) <= 0 || cpu < s.previousCPU || float64(cpu-s.previousCPU)/now.Sub(s.previous).Seconds() < 80 || pending != nil {
		s.busySince = time.Time{}
	} else if s.busySince.IsZero() {
		s.busySince = s.previous
	}
	s.previous, s.previousCPU = now, cpu
	return !s.busySince.IsZero() && now.Sub(s.busySince) >= s.timeout && now.Sub(last) >= s.timeout
}

func (d *processDiagnostics) exit(ctx context.Context, result ProcessResult, state *os.ProcessState, waitErr error) {
	if d == nil {
		return
	}
	f := map[string]any{"exit_code": result.ExitCode, "signal": result.Signal, "stdout": d.stdout.snapshot(), "stderr": d.stderr.snapshot(), "wait_failed": waitErr != nil}
	if waitErr != nil {
		f["wait_error_type"], f["wait_errno"], f["pipe_wait_timeout"] = fmt.Sprintf("%T", waitErr), int(signalErrno(waitErr)), result.waitDelay || errors.Is(waitErr, exec.ErrWaitDelay)
	}
	if ctx.Err() != nil {
		f["cancellation"] = ctx.Err().Error()
	}
	if state != nil {
		if status, ok := state.Sys().(syscall.WaitStatus); ok {
			f["core_dumped"] = status.CoreDump()
		}
		f["user_cpu_ms"], f["system_cpu_ms"] = state.UserTime().Milliseconds(), state.SystemTime().Milliseconds()
		if usage, ok := state.SysUsage().(*syscall.Rusage); ok {
			f["max_rss_kib"], f["major_page_faults"], f["involuntary_context_switches"] = usage.Maxrss, usage.Majflt, usage.Nivcsw
		}
	}
	d.event("exit", f)
}

// Kernel counters are allowlisted. Unreadable/malformed measurements are
// explicit; an absent measurement must not be interpreted as a zero counter.
func kernelSnapshot(proc, cgroup string, group int) map[string]any {
	metrics := map[string]any{}
	unavailable := []string{}
	processes := []map[string]any{}
	entries, err := os.ReadDir(proc)
	if err != nil {
		unavailable = append(unavailable, "process_list")
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join(proc, e.Name(), "stat"))
		if err != nil {
			if pid == group {
				unavailable = append(unavailable, "native_process_stat")
			}
			continue
		}
		// comm may contain spaces and parentheses; exclude it from telemetry.
		end := strings.LastIndexByte(string(b), ')')
		if end < 0 {
			if pid == group {
				unavailable = append(unavailable, "native_process_stat")
			}
			continue
		}
		f := strings.Fields(string(b[end+1:]))
		if len(f) < 22 || f[2] != strconv.Itoa(group) {
			continue
		}
		p := map[string]any{"pid": pid, "state": f[0]}
		for name, index := range map[string]int{"parent_pid": 1, "user_cpu_ticks": 11, "system_cpu_ticks": 12, "threads": 17, "start_ticks": 19, "virtual_bytes": 20, "rss_pages": 21} {
			n, err := strconv.ParseInt(f[index], 10, 64)
			if err == nil {
				p[name] = n
			} else {
				unavailable = append(unavailable, "process_"+name)
			}
		}
		if b, err := os.ReadFile(filepath.Join(proc, e.Name(), "schedstat")); err == nil {
			fields := strings.Fields(string(b))
			if len(fields) == 3 {
				for i, name := range []string{"scheduled_ns", "runqueue_wait_ns", "timeslices"} {
					if n, err := strconv.ParseUint(fields[i], 10, 64); err == nil {
						p[name] = n
					} else {
						unavailable = append(unavailable, "process_schedstat")
					}
				}
			} else {
				unavailable = append(unavailable, "process_schedstat")
			}
		} else {
			unavailable = append(unavailable, "process_schedstat")
		}
		processes = append(processes, p)
	}
	if len(processes) == 0 {
		unavailable = append(unavailable, "native_process_group")
	}
	metrics["processes"], metrics["page_size_bytes"] = processes, os.Getpagesize()
	// Resolve membership relative to the actual mount root. Fargate v1 mounts
	// /ecs/task/container at /sys/fs/cgroup/<controller>, not at its host path.
	mounts, mountErr := os.ReadFile(filepath.Join(proc, "self", "mountinfo"))
	if mountErr != nil {
		unavailable = append(unavailable, "cgroup_mountinfo")
	}
	metrics["resource_scope"] = "visible cgroup; ancestor task/host limits and counters may be hidden"
	b, err := os.ReadFile(filepath.Join(proc, "self", "cgroup"))
	if err != nil {
		unavailable = append(unavailable, "cgroup_membership")
	} else {
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			parts := strings.SplitN(line, ":", 3)
			if len(parts) != 3 {
				unavailable = append(unavailable, "cgroup_membership_format")
				continue
			}
			if parts[0] == "0" && parts[1] == "" {
				root := cgroupMountPath(string(mounts), cgroup, parts[2], "")
				if root == "" {
					continue
				} // Hybrid v1 hosts can list an unmounted v2 membership.
				for _, file := range []string{"cpu.stat", "cpu.max", "memory.current", "memory.peak", "memory.max", "memory.events", "pids.current", "pids.max", "cpu.pressure", "memory.pressure", "io.pressure"} {
					readKernelMetric(root, file, metrics, &unavailable)
				}
			} else {
				for _, controller := range strings.Split(parts[1], ",") {
					var files []string
					switch controller {
					case "cpu":
						files = []string{"cpu.stat", "cpu.cfs_quota_us", "cpu.cfs_period_us"}
					case "cpuacct":
						files = []string{"cpuacct.usage"}
					case "memory":
						files = []string{"memory.usage_in_bytes", "memory.max_usage_in_bytes", "memory.limit_in_bytes", "memory.failcnt", "memory.oom_control"}
					case "pids":
						files = []string{"pids.current", "pids.max"}
					}
					if len(files) == 0 {
						continue
					}
					root := cgroupMountPath(string(mounts), cgroup, parts[2], controller)
					if root == "" {
						unavailable = append(unavailable, "cgroup_mount_"+controller)
						continue
					}
					for _, file := range files {
						readKernelMetric(root, file, metrics, &unavailable)
					}
				}
			}
		}
	}
	if metrics["memory.current"] == nil && metrics["memory.usage_in_bytes"] == nil {
		unavailable = append(unavailable, "cgroup_memory_measurements")
	}
	if metrics["cpu.stat"] == nil {
		unavailable = append(unavailable, "cgroup_cpu_measurements")
	}
	metrics["unavailable"] = unavailable
	return metrics
}

func cgroupMountPath(mountinfo, base, membership, controller string) string {
	for _, line := range strings.Split(mountinfo, "\n") {
		fields := strings.Fields(line)
		separator := -1
		for i, f := range fields {
			if f == "-" {
				separator = i
				break
			}
		}
		if separator < 6 || len(fields) <= separator+3 {
			continue
		}
		kind := fields[separator+1]
		if controller == "" && kind != "cgroup2" || controller != "" && kind != "cgroup" {
			continue
		}
		if controller != "" && !strings.Contains(","+fields[separator+3]+",", ","+controller+",") {
			continue
		}
		unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\134`, `\`)
		mountRoot, mountpoint := unescape.Replace(fields[3]), unescape.Replace(fields[4])
		if mountpoint != base && !strings.HasPrefix(mountpoint, base+string(os.PathSeparator)) {
			continue
		}
		rel, err := filepath.Rel(mountRoot, membership)
		if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
			continue
		}
		return filepath.Join(mountpoint, rel)
	}
	return ""
}

func readKernelMetric(root, file string, metrics map[string]any, unavailable *[]string) {
	b, err := os.ReadFile(filepath.Join(root, file))
	if err != nil {
		*unavailable = append(*unavailable, file)
		return
	}
	// These fixed kernel files contain counters/labels only. Bound malformed
	// files defensively without copying arbitrary filesystem data into evidence.
	if len(b) > 4096 {
		*unavailable = append(*unavailable, file+":oversized")
		return
	}
	metrics[file] = strings.TrimSpace(string(b))
}

func signalDiagnostic(d *processDiagnostics, pid int, signal syscall.Signal, err error) {
	if d == nil {
		return
	}
	result := "sent"
	if errors.Is(err, syscall.ESRCH) {
		result = "already_exited"
	} else if err != nil {
		result = "failed"
	}
	d.event("signal", map[string]any{"pid": pid, "signal": signal.String(), "result": result, "errno": int(signalErrno(err))})
}

func signalErrno(err error) syscall.Errno {
	var errno syscall.Errno
	_ = errors.As(err, &errno)
	return errno
}
