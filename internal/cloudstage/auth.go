package cloudstage

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/creack/pty"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/authhandoff"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

const (
	codexDeviceURL     = "https://auth.openai.com/codex/device"
	hostedAuthDeadline = 15 * time.Minute
	authWaitHangDelay  = 4 * time.Second
	authTerminateGrace = 2 * time.Second
)

var (
	ansiEscapePattern = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
	httpsURLPattern   = regexp.MustCompile(`https://[A-Za-z0-9._~:/?#\[\]@!$&'()*+,;=%-]+`)
	deviceCodePattern = regexp.MustCompile(`(?i:one-time code(?:[ \t]+is)?|enter this code|device code|confirm this code in your browser|confirm this code matches)[ \t]*(?:\([^\r\n]*\))?[: \t\r\n]*([A-Z0-9]{4,16}(?:-[A-Z0-9]{2,12}){0,5})[ \t]*\r?\n`)
)

// Authenticate runs one provider login task. Every failure returns an
// auth_failed outcome with a stable classification, phase and MAR-authored
// message, and logs one ERROR record carrying the same fields.
func Authenticate(ctx context.Context, raw []byte, host Host) (out Outcome, resultErr error) {
	req, err := DecodeAuth(raw)
	if err != nil {
		return rejectAuthRequest(ctx, err)
	}
	// Every record logged with ctx from here on (SSM handoff service
	// failures, native progress) carries the validated attempt's correlation.
	ctx = logctx.With(ctx, "provider", req.Provider, "attempt_id", req.AttemptID)
	if taskARN, metadataErr := host.defaults().TaskIdentity(ctx); metadataErr != nil {
		slog.WarnContext(ctx, "auth_task_identity_unavailable", "reason", "metadata_unavailable", "detail", reviewer.FailureMessage(metadataErr))
	} else if taskARN != "" {
		ctx = logctx.With(ctx, "task_arn", taskARN)
	}
	started := time.Now()
	// provider and attempt_id come from ctx, like every later record.
	slog.InfoContext(ctx, "provider_auth_progress", "event", "task_entered", "time_unix_ms", started.UnixMilli())
	defer func() { out, resultErr = finishAuthTask(ctx, req, started, out, resultErr) }()
	ctx, cancel := withStageTimeout(ctx, hostedAuthDeadline)
	defer cancel()
	if req.Operation == "disconnect" {
		return disconnectProvider(ctx, req)
	}
	if req.Provider == reviewer.Claude {
		return authenticateClaude(ctx, req)
	}
	if err := requireDurableAuthIsolated(durableAuthMount); err != nil {
		return Outcome{Status: StatusStageFailed, Provider: req.Provider}, err
	}
	if err := PrepareNativeRuntime(); err != nil {
		return Outcome{Status: StatusStageFailed, Provider: req.Provider}, err
	}
	source, err := reviewer.ResolveCredentials(durableAuthMount)
	if err != nil {
		return Outcome{Status: StatusStageFailed, Provider: req.Provider}, authClass(req.Provider, reviewer.AuthenticationRequired, "credential-store", "MAR could not read this provider's sign-in storage; check the provider sign-in storage mount in AWS", err)
	}
	home, auth, completeLogin, err := (reviewer.Config{
		AuthSource: source, Runtime: RuntimeRoot, Credential: NativeCredential(),
	}).LoginRuntime(req.Provider)
	if err != nil {
		return Outcome{Status: StatusStageFailed, Provider: req.Provider}, err
	}
	cfg, err := awsbody.LoadConfig(ctx)
	if err != nil {
		return Outcome{Status: StatusStageFailed, Provider: req.Provider}, authClass(req.Provider, reviewer.LaunchFailed, "aws-config", "AWS credentials or configuration are not available", err)
	}
	handoff, err := authhandoff.New(ssm.NewFromConfig(maintenance.Configure(cfg, os.Getenv("MAR_LIFECYCLE_TABLE"))), authhandoff.Binding{
		Provider:            req.Provider,
		AttemptID:           req.AttemptID,
		HandoffID:           req.HandoffID,
		CheckpointParameter: req.CheckpointParameter,
		ResponseParameter:   req.ResponseParameter,
		ResultParameter:     req.ResultParameter,
	})
	if err != nil {
		return Outcome{Status: StatusStageFailed, Provider: req.Provider}, err
	}
	runErr := runNativeAuth(ctx, req.Provider, home, auth, handoff)
	logctx.Phase(ctx, "commit_credentials")
	authErr := reviewer.CurrentCredentials(ctx, durableAuthMount, source, func() error { return completeLogin(runErr) })
	if authErr == nil {
		handoff.Progress(ctx, "credentials_saved")
		account, identityErr := savedAccount(req.Provider, source)
		if identityErr != nil {
			// Identity is display metadata, not a prerequisite for using saved
			// credentials. Keep the cause out of logs because it may contain
			// private credential-path information.
			slog.WarnContext(ctx, "provider_auth_identity_unavailable", "reason", "credential_metadata_unavailable")
		}
		authErr = handoff.PublishConnectedAccount(ctx, account)
	}
	handoff.Progress(ctx, "cleanup_starting")
	return finishNativeAuth(ctx, req.Provider, authErr, handoff.Cleanup)
}

// finishAuthTask logs the task_finished lifecycle record. A failure is logged
// at ERROR with its classification, phase, MAR message and allowlisted AWS
// metadata, and returns the matching auth_failed outcome.
func finishAuthTask(ctx context.Context, req AuthRequest, started time.Time, out Outcome, err error) (Outcome, error) {
	attrs := []any{"provider", req.Provider, "attempt_id", req.AttemptID,
		"event", "task_finished", "time_unix_ms", time.Now().UnixMilli(), "elapsed_ms", time.Since(started).Milliseconds(),
		"success", err == nil, "deadline_exceeded", errors.Is(err, context.DeadlineExceeded)}
	if err == nil {
		slog.InfoContext(ctx, "provider_auth_progress", attrs...)
		return out, nil
	}
	err = authFailure(req.Provider, err)
	out = authFailedOutcome(req.Provider, err)
	attrs = append(attrs, "status", out.Status, "classification", out.Classification, "phase", out.Phase, "message", out.Message)
	// A crashed or killed login CLI stays distinguishable from a rejected or
	// expired approval by its exit code or signal.
	if out.ExitCode != nil {
		attrs = append(attrs, "exit_code", *out.ExitCode)
	}
	if out.Signal != "" {
		attrs = append(attrs, "signal", out.Signal)
	}
	slog.ErrorContext(ctx, "provider_auth_progress", append(attrs, authFailureAttrs(err)...)...)
	return out, err
}

// rejectAuthRequest reports a request that failed decoding or validation.
// No provider or attempt identity is trusted yet, so none is logged.
func rejectAuthRequest(ctx context.Context, err error) (Outcome, error) {
	message := failure.Message(err)
	if message == "" {
		message = "auth request is invalid"
	}
	err = authClass("", reviewer.InvalidRequest, "request", message, err)
	out := authFailedOutcome("", err)
	slog.ErrorContext(ctx, "provider_auth_failed", "reason", "invalid_request", "status", out.Status,
		"classification", out.Classification, "phase", out.Phase, "message", out.Message, "error_types", artifacts.CauseTypes(err))
	return out, err
}

func authFailedOutcome(provider string, err error) Outcome {
	out := withFailureDetail(Outcome{Status: "auth_failed", Stage: "auth", Provider: provider}, err)
	out.Classification = string(reviewer.Classify(err))
	return out
}

func authClass(provider string, class reviewer.Classification, phase, message string, cause error) error {
	return &reviewer.Error{Provider: provider, Classification: class, Phase: phase, Message: message, Cause: cause}
}

// authFailure gives every auth-task failure a stable classification, phase and
// MAR-authored message. Native and adapter failures are already classified;
// deadlines, cancellation and SSM handoff failures are classified here.
func authFailure(provider string, err error) error {
	var classified *reviewer.Error
	if errors.As(err, &classified) {
		return err
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return authClass(provider, reviewer.TimedOut, "auth", "sign-in was not completed in time; start the connection again", err)
	case errors.Is(err, context.Canceled):
		return authClass(provider, reviewer.Cancelled, "auth", "sign-in was cancelled", err)
	case errors.Is(err, authhandoff.ErrInvalid):
		return authClass(provider, reviewer.InvalidRequest, "auth-handoff", "the sign-in session is no longer valid; start the connection again", err)
	}
	message := failure.Message(err)
	if message == "" {
		message = "sign-in failed; start the connection again"
	}
	class, phase := reviewer.NativeFailed, "auth"
	if _, ok := artifacts.ServiceDetails(err); ok {
		class, phase = reviewer.ArtifactTransfer, "auth-handoff"
	}
	return authClass(provider, class, phase, message, err)
}

// authFailureAttrs are the allowlisted AWS metadata and Go error types of a
// failure. SDK error text and native output are never logged.
func authFailureAttrs(err error) []any {
	attrs := []any{"error_types", artifacts.CauseTypes(err)}
	if detail, ok := artifacts.ServiceDetails(err); ok {
		attrs = append(attrs, detail.LogAttr())
	}
	return attrs
}

func finishNativeAuth(ctx context.Context, provider string, authErr error, cleanup func(context.Context) error) (Outcome, error) {
	// Browser closure must not retain expired approval codes indefinitely.
	// Cleanup is bounded independently of a cancelled native-login context.
	cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	cleanupErr := cleanup(cleanupCtx)
	cleanupCancel()
	if authErr != nil {
		if cleanupErr != nil {
			return Outcome{Status: StatusStageFailed, Provider: provider}, errors.Join(authErr, cleanupErr)
		}
		return Outcome{Status: StatusStageFailed, Provider: provider}, authErr
	}
	if err := cleanupErr; err != nil {
		return Outcome{Status: StatusStageFailed, Provider: provider}, err
	}
	out := Outcome{Status: StatusRecorded, Provider: provider, Classification: "success"}
	return out, nil
}

var runAuthProcess = defaultRunAuthProcess

func runNativeAuth(ctx context.Context, provider, home, auth string, handoff *authhandoff.Handoff) error {
	return runAuthProcess(ctx, provider, home, auth, handoff)
}

func defaultRunAuthProcess(ctx context.Context, provider, home, auth string, handoff *authhandoff.Handoff) error {
	path, args, env, err := authCommand(provider, home, auth)
	if err != nil {
		return err
	}
	if provider == reviewer.Antigravity {
		return runAntigravityAuth(ctx, path, env, handoff, auth, home)
	}
	return runDeviceAuth(ctx, provider, path, args, env, home, NativeCredential(), handoff)
}

// runDeviceAuth runs a device-code login (Codex, Grok, Muse) and publishes the
// approval checkpoint parsed from its output. A nonzero exit keeps the native
// exit code or signal on the returned error.
func runDeviceAuth(ctx context.Context, provider, path string, args, env []string, home string, credential *syscall.Credential, handoff *authhandoff.Handoff) error {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = env
	cmd.Dir = home
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Credential: credential}
	cmd.WaitDelay = authWaitHangDelay
	attachAuthProcessGroupCancel(ctx, cmd)
	stdout := &authObserver{ctx: ctx, provider: provider, handoff: handoff}
	cmd.Stdout = stdout
	cmd.Stderr = stdout
	logctx.MarkPhase(ctx, "launch_sign_in")
	handoff.Progress(ctx, "native_starting")
	err := cmd.Run()
	handoff.Progress(ctx, "native_exited", nativeExitAttrs(err)...)
	if stdout.err != nil {
		return stdout.err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return nativeAuthExit(provider, "the provider's sign-in did not complete; start the connection again", err)
	}
	return nil
}

// nativeExit is the exit code of a login process that exited, or the signal
// that killed it. Neither is known for a process that could not be waited on.
func nativeExit(err error) (exitCode *int, signal string) {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ProcessState == nil {
		return nil, ""
	}
	if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return nil, status.Signal().String()
	}
	code := exitErr.ExitCode()
	return &code, ""
}

// nativeExitAttrs are the allowlisted exit_code or signal log attributes of a
// login process result; a nil result is a clean exit.
func nativeExitAttrs(err error) []any {
	if err == nil {
		return []any{"exit_code", 0}
	}
	code, signal := nativeExit(err)
	switch {
	case code != nil:
		return []any{"exit_code", *code}
	case signal != "":
		return []any{"signal", signal}
	}
	return nil
}

// nativeAuthExit classifies a login process that ended unsuccessfully as
// authentication_required, keeping its exit code or signal so a crash or kill
// can be told apart from a rejected or expired approval.
func nativeAuthExit(provider, message string, err error) error {
	code, signal := nativeExit(err)
	return &reviewer.Error{Provider: provider, Classification: reviewer.AuthenticationRequired, Phase: "auth", Message: message, Cause: err, ExitCode: code, Signal: signal}
}

func authCommand(provider, home, auth string) (string, []string, []string, error) {
	base := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"TZ=UTC",
	}
	switch provider {
	case reviewer.Codex:
		return "/opt/providers/codex/codex", []string{"login", "--device-auth", "-c", `cli_auth_credentials_store="file"`}, append(base, "CODEX_HOME="+auth, "CODEX_DISABLE_AUTO_UPDATE=1"), nil
	case reviewer.Grok:
		// Login writes a private candidate; Authenticate publishes it to the
		// pinned generation only after success. Reviews use the shared path.
		return "/opt/providers/grok/grok", []string{"login", "--device-auth"}, append(base, "GROK_HOME="+auth, "GROK_AUTH_PATH="+filepath.Join(auth, "auth.json"), "GROK_DISABLE_API_KEY_AUTH=true", "GROK_DISABLE_AUTOUPDATER=true"), nil
	case reviewer.Muse:
		for _, assignment := range reviewer.MuseEnvironment(home, auth) {
			base = append(base, assignment.Name+"="+assignment.Value)
		}
		return "/opt/providers/muse/muse", []string{"login"}, base, nil
	case reviewer.Antigravity:
		return "/opt/providers/antigravity/agy", nil, append(base,
			"JETSKI_APP_DATA_DIR="+auth,
			"TERM=xterm-256color",
			"SSH_CONNECTION=127.0.0.1 1 127.0.0.1 1",
			"SSH_CLIENT=127.0.0.1 1 1",
			"SSH_TTY=/dev/pts/0",
			"AGY_CLI_DISABLE_AUTO_UPDATE=true",
		), nil
	default:
		return "", nil, nil, reviewerClass(provider, reviewer.InvalidRequest, "auth", "provider is invalid")
	}
}

func attachAuthProcessGroupCancel(ctx context.Context, cmd *exec.Cmd) {
	var once sync.Once
	var cancelErr error
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		pid := cmd.Process.Pid
		once.Do(func() {
			logctx.StopRequested(ctx, "sign_in_ended", "native_process")
			cancelErr = syscall.Kill(-pid, syscall.SIGTERM)
			if errors.Is(cancelErr, syscall.ESRCH) {
				cancelErr = nil
				return
			}
			deadline := time.NewTimer(authTerminateGrace)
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
					if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) && cancelErr == nil {
						cancelErr = err
					}
					return
				}
			}
		})
		return cancelErr
	}
}

type ptyRead struct {
	body []byte
	err  error
}

type authResponse struct {
	value string
	err   error
}

type authPTY struct {
	terminal  *os.File
	cancel    context.CancelFunc
	reads     <-chan ptyRead
	waited    <-chan error
	responses <-chan authResponse
}

func startAuthPTY(ctx context.Context, h *authhandoff.Handoff, path string, env []string, dir string, credential *syscall.Credential, cols uint16, signal syscall.Signal, args ...string) (*authPTY, error) {
	runCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(runCtx, path, args...)
	cmd.Env, cmd.Dir = env, dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: credential}
	cmd.WaitDelay = authWaitHangDelay
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		logctx.StopRequested(ctx, "sign_in_ended", "native_process")
		err := syscall.Kill(-cmd.Process.Pid, signal)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	terminal, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: cols})
	if err != nil {
		cancel()
		return nil, err
	}
	h.Progress(ctx, "native_started")
	reads := make(chan ptyRead, 1)
	go readPTY(runCtx, terminal, reads)
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	responses := make(chan authResponse, 1)
	go func() {
		value, err := h.WaitResponse(runCtx)
		responses <- authResponse{value: value, err: err}
	}()
	return &authPTY{terminal: terminal, cancel: cancel, reads: reads, waited: waited, responses: responses}, nil
}

// stop waits for the native process before the caller persists credentials.
func (s *authPTY) stop() bool {
	s.cancel()
	if s.waited == nil {
		return true
	}
	waited := s.waited
	s.waited = nil
	select {
	case <-waited:
		return true
	case <-time.After(5 * time.Second):
		return false
	}
}

func (s *authPTY) close() {
	s.stop()
	s.terminal.Close()
}

func readPTY(ctx context.Context, terminal *os.File, out chan<- ptyRead) {
	buf := make([]byte, 4096)
	for {
		n, err := terminal.Read(buf)
		if n > 0 {
			select {
			case out <- ptyRead{body: append([]byte(nil), buf[:n]...)}:
			case <-ctx.Done():
				return
			}
		}
		if err != nil {
			select {
			case out <- ptyRead{err: err}:
			case <-ctx.Done():
			}
			return
		}
	}
}

type authObserver struct {
	ctx       context.Context
	provider  string
	handoff   *authhandoff.Handoff
	buf       []byte
	published bool
	err       error
}

func (o *authObserver) Write(p []byte) (int, error) {
	if o.err != nil {
		return 0, o.err
	}
	if o.published {
		return len(p), nil
	}
	o.buf = append(o.buf, p...)
	if len(o.buf) > 65536 {
		o.buf = o.buf[len(o.buf)-65536:]
	}
	plain := stripANSI(o.buf)
	url := firstProviderURL(o.provider, plain)
	code := firstDeviceCode(plain)
	if o.provider == reviewer.Codex {
		if !strings.Contains(plain, "auth.openai.com/codex/device") || code == "" {
			return len(p), nil
		}
		url = codexDeviceURL
	}
	if url == "" || (o.provider != reviewer.Antigravity && code == "") {
		return len(p), nil
	}
	shape := "browser-device-approval"
	kind := "device_code"
	if o.provider == reviewer.Antigravity {
		shape = "authorization-code"
		kind = "oauth_url"
		code = ""
	}
	if err := o.handoff.Publish(o.ctx, authhandoff.Checkpoint{Type: kind, URL: url, Code: code, ResponseShape: shape}); err != nil {
		o.err = err
		return 0, err
	}
	o.published = true
	return len(p), nil
}

func stripANSI(raw []byte) string {
	return string(ansiEscapePattern.ReplaceAll(raw, nil))
}

func firstProviderURL(provider, plain string) string {
	for _, bounds := range httpsURLPattern.FindAllStringIndex(plain, -1) {
		// PTY reads can split a URL at any byte; OAuth state must not
		// be published until the native terminal supplies its delimiter.
		if (provider == reviewer.Claude || provider == reviewer.Antigravity) && bounds[1] == len(plain) {
			continue
		}
		candidate := strings.TrimRight(plain[bounds[0]:bounds[1]], ".,)")
		if validProviderURL(provider, candidate) {
			return candidate
		}
	}
	return ""
}

func firstDeviceCode(plain string) string {
	m := deviceCodePattern.FindStringSubmatch(plain)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}
