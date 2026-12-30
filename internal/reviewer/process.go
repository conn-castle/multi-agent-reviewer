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
	// verifyWholeNativeLifetime makes a non-managed invocation also prove
	// container-wide NativeUID termination, which an in-process retry requires.
	verifyWholeNativeLifetime bool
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
	// waitDelay reports an output pipe that did not drain in time.
	// streamsComplete reports that both streams reached EOF within the parsing
	// limit. terminationConfirmed reports whole-NativeUID termination proof.
	waitDelay            bool
	streamsComplete      bool
	terminationConfirmed bool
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
	// Test seams for whole-NativeUID termination proof and the pipe drain bound.
	terminateContainer func() error
	waitDelay          time.Duration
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

const nativeExitMessage = "the provider's tool stopped with an error"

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
		return ProcessResult{}, classified("", "process", LaunchFailed, "the provider's command must be an absolute path")
	}
	limit := spec.Limit
	if limit <= 0 {
		limit = TransportLimitBytes
	}
	env, err := childEnv(spec)
	if err != nil {
		return ProcessResult{}, classified("", "process", LaunchFailed, "MAR could not prepare the environment for the provider's tool")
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
		return ProcessResult{}, classified("", "process", LaunchFailed, "MAR could not send input to the provider's tool")
	}
	defer stdin.Close()

	progress := stageprogress.NativeReview(ctx)
	stdout := &cappedWriter{limit: limit, progress: progress}
	stderr := &cappedWriter{limit: limit, progress: progress}
	cmd := exec.CommandContext(ctx, spec.Path, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = env
	cmd.Stdin = stdin
	stdoutDst := io.Writer(stdout)
	stderrDst := io.Writer(stderr)
	if capture != nil {
		capture.mu.Lock()
		stdoutDst = io.MultiWriter(stdout, capture.stream("stdout"))
		stderrDst = io.MultiWriter(stderr, capture.stream("stderr"))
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
	drainDelay := waitHangDelay
	if n.waitDelay > 0 {
		drainDelay = n.waitDelay
	}
	cmd.WaitDelay = drainDelay
	diagnostics := newProcessDiagnostics(capture, stdoutDst, stderrDst)
	if diagnostics == nil && spec.antigravityStallTimeout > 0 {
		diagnostics = &processDiagnostics{stream: io.Discard, started: time.Now(), stdout: &observedOutput{writer: stdoutDst}, stderr: &observedOutput{writer: stderrDst}}
	}
	if diagnostics != nil {
		stdoutDst, stderrDst = diagnostics.stdout, diagnostics.stderr
	}
	// Own the output pipes so each stream's EOF is confirmed independently of
	// cmd.Wait, which discards exec.ErrWaitDelay when the process exits nonzero.
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return ProcessResult{}, classified("", "process", LaunchFailed, "MAR could not capture output from the provider's tool")
	}
	defer stdoutR.Close()
	defer stdoutW.Close()
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		return ProcessResult{}, classified("", "process", LaunchFailed, "MAR could not capture output from the provider's tool")
	}
	defer stderrR.Close()
	defer stderrW.Close()
	cmd.Stdout, cmd.Stderr = stdoutW, stderrW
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
	AttachProcessGroupCancel(cmd, terminateGrace, func(pid int) error {
		err := stop(-pid, syscall.SIGTERM, logctx.StopReason(ctx))
		signalDiagnostic(diagnostics, pid, syscall.SIGTERM, err)
		return err
	}, func(pid int) error {
		err := syscall.Kill(-pid, syscall.SIGKILL)
		signalDiagnostic(diagnostics, pid, syscall.SIGKILL, err)
		return err
	})

	finishFiles := capture.followDiagnostics(spec.DiagnosticSources)
	defer finishFiles()
	startedAt := time.Now()
	if err := cmd.Start(); err != nil {
		diagnostics.event("launch_failed", map[string]any{"error_type": fmt.Sprintf("%T", err), "errno": int(signalErrno(err)), "cancelled": ctx.Err() != nil})
		return ProcessResult{}, classified("", "process", LaunchFailed, "the provider's tool could not start; check that it is installed and executable in the MAR worker image")
	}
	_ = stdoutW.Close()
	_ = stderrW.Close()
	stdoutDone, stderrDone := make(chan error, 1), make(chan error, 1)
	go func() { _, err := io.Copy(stdoutDst, stdoutR); stdoutDone <- err }()
	go func() { _, err := io.Copy(stderrDst, stderrR); stderrDone <- err }()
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
	// Closing the read ends unblocks a copy held open by a surviving descendant.
	drain := time.AfterFunc(drainDelay, func() { _ = stdoutR.Close(); _ = stderrR.Close() })
	stdoutErr, stderrErr := <-stdoutDone, <-stderrDone
	drain.Stop()
	waitDelay := errors.Is(stdoutErr, os.ErrClosed) || errors.Is(stderrErr, os.ErrClosed) || errors.Is(waitErr, exec.ErrWaitDelay)
	if waitErr == nil && waitDelay {
		waitErr = exec.ErrWaitDelay
	}
	if capture != nil && waitDelay {
		capture.mu.Lock()
		capture.gap("native output pipe did not drain before its wait deadline")
		capture.mu.Unlock()
	}
	var terminationErr error
	terminationConfirmed := false
	if !spec.ManagedSession || ctx.Err() != nil {
		terminate := terminateNative
		if n.terminate != nil {
			terminate = n.terminate
		}
		if err := terminate(cmd.Process.Pid, nil); err != nil {
			terminationErr = classified("", "termination", NativeFailed, "MAR could not confirm that the provider's tool had stopped")
		} else if spec.verifyWholeNativeLifetime && !spec.ManagedSession {
			// Whole-UID proof covers only a child launched as NativeUID in the
			// hosted native container; a local run cannot prove that an escaped
			// setsid child did not survive, so it is never confirmed.
			verify := n.terminateContainer
			if verify == nil && spec.Credential != nil && spec.Credential.Uid == NativeUID {
				verify = VerifyContainerNativeTerminated
			}
			terminationConfirmed = verify != nil && verify() == nil
		}
	}
	exitedAt := time.Now()
	finishDiagnostics()
	finishDiagnostics = nil
	finishFiles()
	result := ProcessResult{Stdout: stdout.bytes(), Stderr: stderr.bytes(), StartedAt: startedAt, ExitedAt: exitedAt}
	result.waitDelay, result.terminationConfirmed = waitDelay, terminationConfirmed
	result.streamsComplete = stdoutErr == nil && stderrErr == nil && !waitDelay && !stdout.overflow && !stderr.overflow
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
		failure := processResultError(Antigravity, "print", NativeFailed, "Antigravity kept using CPU without producing output, so MAR stopped it; check the saved provider output for this run", result).(*Error)
		failure.Reason = "renderer_stall"
		return result, failure
	}
	if stdout.overflow || stderr.overflow {
		return result, classified("", "process", InvalidOutput, "the provider's output was too large for MAR to read; check the saved provider output for this run")
	}
	if waitErr == nil {
		return result, nil
	}
	if errors.Is(waitErr, exec.ErrWaitDelay) && result.ExitCode == 0 && result.Signal == "" {
		return result, nil
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		failure := classifiedReason("", "process", NativeFailed, nativeExitMessage, "native_exit_nonzero").(*Error)
		failure.Cause = waitErr
		return result, failure
	}
	return result, &Error{Classification: NativeFailed, Phase: "process", Message: "MAR lost track of the provider's tool before it finished", Cause: waitErr}
}

// AttachProcessGroupCancel makes cancelling cmd stop its whole process group
// once: terminate asks the group to stop, and kill runs if any member is still
// there after grace. Both receive the group leader's PID and return the signal
// error; a group that has already gone is not a failure.
func AttachProcessGroupCancel(cmd *exec.Cmd, grace time.Duration, terminate, kill func(pid int) error) {
	var once sync.Once
	var cancelErr error
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		pid := cmd.Process.Pid
		once.Do(func() {
			cancelErr = terminate(pid)
			if errors.Is(cancelErr, syscall.ESRCH) {
				cancelErr = nil
				return
			}
			deadline := time.NewTimer(grace)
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
					if err := kill(pid); err != nil && !errors.Is(err, syscall.ESRCH) && cancelErr == nil {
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
