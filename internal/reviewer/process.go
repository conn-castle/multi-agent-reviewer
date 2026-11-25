package reviewer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/stageprogress"
)

const (
	// NativeUID is the isolated native process identity used by both launch
	// credentials and whole-container termination verification.
	NativeUID      = 65532
	terminateGrace = 2 * time.Second
	waitHangDelay  = 4 * time.Second
)

// Runner executes one native CLI process.
type Runner interface {
	Run(ctx context.Context, spec ProcessSpec) (ProcessResult, error)
}

// ProcessSpec is the native process boundary. Child environments start empty
// plus a short common/provider allowlist and explicit assignments.
type ProcessSpec struct {
	// ManagedSession keeps Agent Layer workers alive across start/inspect/wait/continue.
	// The hosted caller verifies whole-UID termination at actual stage completion.
	ManagedSession          bool
	antigravityStallTimeout time.Duration
	Path                    string
	Args                    []string
	Dir                     string
	ExtraEnv                []EnvAssignment
	ExtraAllow              []string
	Limit                   int
	Stdin                   []byte
	Credential              *syscall.Credential
	Evidence                *EvidenceConfig
	DiagnosticSources       []DiagnosticSource
	// capture is owned and finalized by the Antigravity review when its two
	// bounded native invocations share one immutable evidence index.
	capture *evidenceCapture
	// Codex native review sessions are scoped to this invocation-owned auth root.
	codexSessions string
	// Muse session logs include model usage omitted from headless stdout.
	museSessions string
}

// EnvAssignment is an explicit child environment value. Values are never logged.
type EnvAssignment struct {
	Name  string
	Value string
}

// ProcessResult is transport-only. Callers must not embed Stdout/Stderr in
// errors, logs, or manifests.
type ProcessResult struct {
	stalled   bool
	StartedAt time.Time
	ExitedAt  time.Time
	ExitCode  int
	Signal    string
	Stdout    []byte
	Stderr    []byte
}

func (r ProcessResult) zero() {
	zero(r.Stdout)
	zero(r.Stderr)
}

// Zero clears captured native streams. Callers must not embed those streams
// in errors, logs, or manifests.
func (r ProcessResult) Zero() {
	r.zero()
}

// NativeRunner starts a Linux process group and kills the whole group on
// cancellation or deadline.
type NativeRunner struct {
	terminate func(int, *uint32) error
}

var commonAllow = []string{
	"PATH",
	"USER",
	"LOGNAME",
	"LANG",
	"LANGUAGE",
	"LC_ALL",
	"LC_COLLATE",
	"LC_CTYPE",
	"LC_MESSAGES",
	"LC_MONETARY",
	"LC_NUMERIC",
	"LC_TIME",
	"CURL_CA_BUNDLE",
	"SSL_CERT_DIR",
	"SSL_CERT_FILE",
	"TMPDIR",
	"TZ",
}

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (n NativeRunner) Run(ctx context.Context, spec ProcessSpec) (returned ProcessResult, returnedErr error) {
	capture := spec.capture
	if capture == nil {
		capture = startEvidence(ctx, spec.Evidence)
	}
	defer func() {
		if spec.capture != nil {
			return
		}
		evidenceErr := capture.finish(returned, returnedErr)
		if returnedErr == nil {
			return
		}
		returnedErr = WithSecondary(returnedErr, evidenceErr)
	}()
	if ctx == nil {
		return ProcessResult{}, classified("", "process", LaunchFailed, "nil context")
	}
	if spec.Path == "" || !filepath.IsAbs(spec.Path) {
		return ProcessResult{}, classified("", "process", LaunchFailed, "command path must be absolute")
	}
	limit := spec.Limit
	if limit <= 0 {
		limit = TransportLimitBytes
	}
	env, err := childEnv(spec)
	if err != nil {
		return ProcessResult{}, classified("", "process", LaunchFailed, "process environment is invalid")
	}

	if capture != nil && spec.codexSessions != "" {
		capture.mu.Lock()
		capture.codex = newCodexReviewCapture()
		capture.mu.Unlock()
		stop := capture.followCodexSessions(spec.codexSessions)
		defer stop()
	}
	if capture != nil && spec.museSessions != "" {
		capture.mu.Lock()
		capture.muse = newMuseReviewCapture()
		capture.mu.Unlock()
		stop := capture.followMuseSessions(spec.museSessions)
		defer stop()
	}

	stdin, err := stdinReader(spec.Stdin)
	if err != nil {
		return ProcessResult{}, classified("", "process", LaunchFailed, "stdin could not be opened")
	}
	defer stdin.Close()

	progress := stageprogress.NativeReview(ctx)
	stdout := &cappedWriter{limit: limit, progress: progress}
	stderr := &cappedWriter{limit: limit, progress: progress}
	cmd := exec.CommandContext(ctx, spec.Path, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = env
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if capture != nil {
		capture.mu.Lock()
		cmd.Stdout = io.MultiWriter(stdout, capture.stream("stdout"))
		cmd.Stderr = io.MultiWriter(stderr, capture.stream("stderr"))
		invocation := capture.stream("invocation")
		capture.mu.Unlock()
		metadata, _ := json.Marshal(struct {
			Executable  string   `json:"executable"`
			Args        []string `json:"args"`
			StdinBytes  int      `json:"stdin_bytes"`
			StdinSHA256 string   `json:"stdin_sha256"`
		}{spec.Path, spec.Args, len(spec.Stdin), sha256Hex(spec.Stdin)})
		_, _ = invocation.Write(append(metadata, '\n'))
		zero(metadata)
		capture.input(spec.Stdin)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if spec.Credential != nil {
		cred := *spec.Credential
		cmd.SysProcAttr.Credential = &cred
	}
	cmd.WaitDelay = waitHangDelay
	diagnostics := newProcessDiagnostics(capture, cmd.Stdout, cmd.Stderr)
	if diagnostics == nil && spec.antigravityStallTimeout > 0 {
		diagnostics = &processDiagnostics{stream: io.Discard, started: time.Now(), stdout: &observedOutput{writer: cmd.Stdout}, stderr: &observedOutput{writer: cmd.Stderr}}
	}
	if diagnostics != nil {
		cmd.Stdout, cmd.Stderr = diagnostics.stdout, diagnostics.stderr
	}
	var stopMu sync.Mutex
	signalled := false
	stop := func(pid int, sig syscall.Signal, reason string) error {
		stopMu.Lock()
		defer stopMu.Unlock()
		if !signalled && reason != "" {
			var attrs []slog.Attr
			if progress != nil && progress.AgentOutputBytes.Load() > 0 {
				attrs = append(attrs, slog.Bool("output_saved", false))
			}
			logctx.StopRequested(ctx, reason, "native_process", attrs...)
		}
		signalled = true
		return syscall.Kill(pid, sig)
	}
	attachProcessGroupCancel(cmd, diagnostics, func(pid int) error {
		return stop(-pid, syscall.SIGTERM, logctx.StopReason(ctx))
	})

	finishFiles := capture.followDiagnostics(spec.DiagnosticSources)
	defer finishFiles()
	startedAt := time.Now()
	if err := cmd.Start(); err != nil {
		diagnostics.event("launch_failed", map[string]any{"error_type": fmt.Sprintf("%T", err), "errno": int(signalErrno(err)), "cancelled": ctx.Err() != nil})
		return ProcessResult{}, classified("", "process", LaunchFailed, "native process could not start")
	}
	deadline, hasDeadline := ctx.Deadline()
	diagnostics.event("started", map[string]any{"pid": cmd.Process.Pid, "deadline": deadline, "has_deadline": hasDeadline})
	stalled := false
	detector := antigravityStall{timeout: spec.antigravityStallTimeout}
	finishDiagnostics := diagnostics.monitor(cmd.Process.Pid, func(fields map[string]any) {
		if ctx.Err() != nil || stalled || !detector.observe(time.Now(), cmd.Process.Pid, fields) {
			return
		}
		stalled = true
		diagnostics.event("antigravity_stall", map[string]any{"pid": cmd.Process.Pid, "silence_threshold_ms": spec.antigravityStallTimeout.Milliseconds(), "minimum_user_cpu_fraction": 0.8})
		// SIGQUIT asks the native Go runtime for stacks. Keep file followers alive
		// while it flushes, then use the existing bounded process-group cleanup.
		err := stop(cmd.Process.Pid, syscall.SIGQUIT, "renderer_stall")
		signalDiagnostic(diagnostics, cmd.Process.Pid, syscall.SIGQUIT, err)
		timer := time.NewTimer(terminateGrace)
		select {
		case <-timer.C:
		case <-ctx.Done():
		}
		timer.Stop()
		_ = cmd.Cancel()
	})
	defer func() {
		if finishDiagnostics != nil {
			finishDiagnostics()
		}
	}()
	waitErr := cmd.Wait()
	if capture != nil && errors.Is(waitErr, exec.ErrWaitDelay) {
		capture.mu.Lock()
		capture.gap("native output pipe did not drain before its wait deadline")
		capture.mu.Unlock()
	}
	var terminationErr error
	if !spec.ManagedSession || ctx.Err() != nil {
		terminate := terminateNative
		if n.terminate != nil {
			terminate = n.terminate
		}
		if err := terminate(cmd.Process.Pid, nil); err != nil {
			terminationErr = classified("", "termination", NativeFailed, "native process group termination could not be verified")
		}
	}
	exitedAt := time.Now()
	finishDiagnostics()
	finishDiagnostics = nil
	finishFiles()
	result := ProcessResult{Stdout: stdout.bytes(), Stderr: stderr.bytes(), StartedAt: startedAt, ExitedAt: exitedAt}
	if cmd.ProcessState != nil {
		result.ExitCode, result.Signal = processOutcome(cmd.ProcessState)
	}
	diagnostics.exit(ctx, result, cmd.ProcessState, waitErr)
	// Keep cleanup failure explicit while retaining the native result and
	// primary cancellation/timeout classification. It must never become success.
	defer func() { returnedErr = WithSecondary(returnedErr, terminationErr) }()
	if ctx.Err() != nil {
		if terminationErr != nil {
			return result, errors.Join(ctx.Err(), context.Cause(ctx))
		}
		return result, ctx.Err()
	}
	if stalled {
		result.stalled = true
		// The stall error carries the stopped process's exit code or signal.
		failure := processResultError(Antigravity, "print", NativeFailed, "native renderer stalled: no stdout progress with sustained CPU use; diagnostic stacks requested and process stopped", result).(*Error)
		failure.Reason = "renderer_stall"
		return result, failure
	}
	if stdout.overflow || stderr.overflow {
		return result, classified("", "process", InvalidOutput, "native transport output exceeded the parsing limit; consult execution evidence")
	}
	if waitErr == nil {
		return result, nil
	}
	if errors.Is(waitErr, exec.ErrWaitDelay) && result.ExitCode == 0 && result.Signal == "" {
		return result, nil
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		failure := classifiedReason("", "process", NativeFailed, "native process exited nonzero", "native_exit_nonzero").(*Error)
		failure.Cause = waitErr
		return result, failure
	}
	return result, &Error{Classification: NativeFailed, Phase: "process", Message: "native process wait failed", Cause: waitErr}
}

func attachProcessGroupCancel(cmd *exec.Cmd, diagnostics *processDiagnostics, terminate func(int) error) {
	var once sync.Once
	var cancelErr error
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		pid := cmd.Process.Pid
		once.Do(func() {
			cancelErr = terminate(pid)
			signalDiagnostic(diagnostics, pid, syscall.SIGTERM, cancelErr)
			if errors.Is(cancelErr, syscall.ESRCH) {
				cancelErr = nil
				return
			}
			deadline := time.NewTimer(terminateGrace)
			defer deadline.Stop()
			poll := time.NewTicker(25 * time.Millisecond)
			defer poll.Stop()
			for {
				select {
				case <-poll.C:
					if err := syscall.Kill(-pid, 0); errors.Is(err, syscall.ESRCH) {
						return
					}
				case <-deadline.C:
					err := syscall.Kill(-pid, syscall.SIGKILL)
					signalDiagnostic(diagnostics, pid, syscall.SIGKILL, err)
					if err != nil && !errors.Is(err, syscall.ESRCH) && cancelErr == nil {
						cancelErr = err
					}
					return
				}
			}
		})
		return cancelErr
	}
}

func childEnv(spec ProcessSpec) ([]string, error) {
	allow := map[string]struct{}{}
	for _, name := range commonAllow {
		if err := validateEnvName(name); err != nil {
			return nil, err
		}
		allow[name] = struct{}{}
	}
	for _, name := range spec.ExtraAllow {
		if err := validateEnvName(name); err != nil {
			return nil, err
		}
		allow[name] = struct{}{}
	}

	env := map[string]string{}
	for _, item := range os.Environ() {
		key, value, _ := strings.Cut(item, "=")
		if _, ok := allow[key]; ok {
			env[key] = value
		}
	}
	assigned := map[string]struct{}{}
	for _, item := range spec.ExtraEnv {
		if err := validateEnvName(item.Name); err != nil {
			return nil, err
		}
		if _, dup := assigned[item.Name]; dup {
			return nil, errors.New("duplicate environment assignment")
		}
		assigned[item.Name] = struct{}{}
		env[item.Name] = item.Value
	}
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, name+"="+env[name])
	}
	return out, nil
}

func validateEnvName(name string) error {
	if !envNamePattern.MatchString(name) {
		return errors.New("environment variable name is invalid")
	}
	return nil
}

func processOutcome(state *os.ProcessState) (int, string) {
	if state == nil {
		return 0, ""
	}
	exitCode := state.ExitCode()
	status, ok := state.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() {
		return exitCode, ""
	}
	return exitCode, status.Signal().String()
}

func stdinReader(data []byte) (*os.File, error) {
	if len(data) == 0 {
		return os.Open(os.DevNull)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	go func() {
		defer writer.Close()
		_, _ = writer.Write(data)
	}()
	return reader, nil
}

func absoluteCommand(path string) (string, error) {
	if filepath.IsAbs(path) {
		info, err := os.Stat(path)
		if err != nil || info.IsDir() {
			return "", errors.New("command is not an executable file")
		}
		return path, nil
	}
	resolved, err := exec.LookPath(path)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(resolved) {
		resolved, err = filepath.Abs(resolved)
		if err != nil {
			return "", err
		}
	}
	return resolved, nil
}

type cappedWriter struct {
	progress *stageprogress.Progress
	buf      []byte
	limit    int
	overflow bool
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if w.progress != nil {
		w.progress.AgentOutputBytes.Add(uint64(len(p)))
	}
	if w.overflow || len(w.buf) >= w.limit {
		w.overflow = true
		return len(p), nil
	}
	remaining := w.limit - len(w.buf)
	if len(p) > remaining {
		w.buf = append(w.buf, p[:remaining]...)
		w.overflow = true
		return len(p), nil
	}
	w.buf = append(w.buf, p...)
	return len(p), nil
}

func (w *cappedWriter) bytes() []byte {
	if len(w.buf) == 0 {
		return nil
	}
	return append([]byte(nil), w.buf...)
}

var _ io.Writer = (*cappedWriter)(nil)
