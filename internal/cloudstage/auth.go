package cloudstage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ssm"

	"github.com/conn-castle/multi-agent-reviewer/internal/authhandoff"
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
	deviceCodePattern = regexp.MustCompile(`(?i:one-time code(?:[ \t]+is)?|enter this code|device code|confirm this code in your browser)[ \t]*(?:\([^\r\n]*\))?[: \t\r\n]*([A-Z0-9]{4,16}(?:-[A-Z0-9]{2,12}){0,5})[ \t]*\r?\n`)
)

func Authenticate(ctx context.Context, raw []byte, host Host) (out Outcome, resultErr error) {
	req, err := DecodeAuth(raw)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	started := time.Now()
	slog.InfoContext(ctx, "provider_auth_progress", "provider", req.Provider, "attempt_id", req.AttemptID, "event", "task_entered", "time_unix_ms", started.UnixMilli())
	defer func() {
		slog.InfoContext(ctx, "provider_auth_progress", "provider", req.Provider, "attempt_id", req.AttemptID,
			"event", "task_finished", "time_unix_ms", time.Now().UnixMilli(), "elapsed_ms", time.Since(started).Milliseconds(),
			"success", resultErr == nil, "deadline_exceeded", errors.Is(resultErr, context.DeadlineExceeded))
	}()
	ctx, cancel := withStageTimeout(ctx, hostedAuthDeadline)
	defer cancel()
	if req.Provider == reviewer.Claude {
		return authenticateClaude(ctx, req)
	}
	if err := requireDurableAuthIsolated(durableAuthMount); err != nil {
		return Outcome{Status: StatusFinalizerFailed, Provider: req.Provider}, err
	}
	if err := PrepareNativeRuntime(); err != nil {
		return Outcome{Status: StatusFinalizerFailed, Provider: req.Provider}, err
	}
	home, auth, completeLogin, err := (reviewer.Config{
		AuthSource: durableAuthMount, Runtime: RuntimeRoot, Credential: NativeCredential(),
	}).LoginRuntime(req.Provider)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed, Provider: req.Provider}, err
	}
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed, Provider: req.Provider}, fmt.Errorf("AWS credentials or configuration are not available: %w", err)
	}
	handoff, err := authhandoff.New(ssm.NewFromConfig(cfg), authhandoff.Binding{
		Provider:            req.Provider,
		AttemptID:           req.AttemptID,
		HandoffID:           req.HandoffID,
		CheckpointParameter: req.CheckpointParameter,
		ResponseParameter:   req.ResponseParameter,
		ResultParameter:     req.ResultParameter,
	})
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed, Provider: req.Provider}, err
	}
	runErr := runNativeAuth(ctx, req.Provider, home, auth, handoff)
	authErr := completeLogin(runErr)
	if authErr == nil {
		handoff.Progress(ctx, "credentials_saved")
		authErr = handoff.PublishConnected(ctx)
	}
	handoff.Progress(ctx, "cleanup_starting")
	return finishNativeAuth(ctx, req.Provider, authErr, handoff.Cleanup)
}

func finishNativeAuth(ctx context.Context, provider string, authErr error, cleanup func(context.Context) error) (Outcome, error) {
	// Browser closure must not retain expired approval codes indefinitely.
	// Cleanup is bounded independently of a cancelled native-login context.
	cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	cleanupErr := cleanup(cleanupCtx)
	cleanupCancel()
	if authErr != nil {
		if cleanupErr != nil {
			return Outcome{Status: StatusFinalizerFailed, Provider: provider}, errors.Join(authErr, cleanupErr)
		}
		return Outcome{Status: StatusFinalizerFailed, Provider: provider}, authErr
	}
	if err := cleanupErr; err != nil {
		return Outcome{Status: StatusFinalizerFailed, Provider: provider}, err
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
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = env
	cmd.Dir = home
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Credential: NativeCredential()}
	cmd.WaitDelay = authWaitHangDelay
	attachAuthProcessGroupCancel(cmd)
	stdout := &authObserver{ctx: ctx, provider: provider, handoff: handoff}
	cmd.Stdout = stdout
	cmd.Stderr = stdout
	handoff.Progress(ctx, "native_starting")
	err = cmd.Run()
	handoff.Progress(ctx, "native_exited")
	if stdout.err != nil {
		return stdout.err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return reviewerClass(provider, reviewer.AuthenticationRequired, "auth", "native authentication failed")
	}
	return nil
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
		return "/opt/providers/grok/grok", []string{"login", "--device-auth"}, append(base, "GROK_HOME="+auth, "GROK_AUTH_PATH="+filepath.Join(durableAuthMount, "auth.json"), "GROK_DISABLE_API_KEY_AUTH=true", "GROK_DISABLE_AUTOUPDATER=true"), nil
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
		return "", nil, nil, fmt.Errorf("provider is invalid")
	}
}

func attachAuthProcessGroupCancel(cmd *exec.Cmd) {
	var once sync.Once
	var cancelErr error
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		pid := cmd.Process.Pid
		once.Do(func() {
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
