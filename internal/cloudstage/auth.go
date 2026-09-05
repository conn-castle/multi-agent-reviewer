package cloudstage

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ssm"

	"github.com/conn-castle/multi-agent-reviewer/internal/authhandoff"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

const codexDeviceURL = "https://auth.openai.com/codex/device"

var (
	ansiEscapePattern = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
	httpsURLPattern   = regexp.MustCompile(`https://[A-Za-z0-9._~:/?#\[\]@!$&'()*+,;=%-]+`)
	deviceCodePattern = regexp.MustCompile(`(?i)(?:one-time code(?:\s+is)?|enter this code|device code)[:\s]*([A-Z0-9]{4,16}(?:-[A-Z0-9]{2,12}){0,5})`)
)

func Authenticate(ctx context.Context, raw []byte, host Host) (Outcome, error) {
	host = host.defaults()
	req, err := DecodeAuth(raw)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	if req.Provider == reviewer.Claude {
		if strings.TrimSpace(os.Getenv("CLAUDE_CODE_OAUTH_TOKEN")) == "" {
			return Outcome{Status: StatusFinalizerFailed, Provider: req.Provider}, fmt.Errorf("Claude setup token is absent")
		}
		out := Outcome{Status: StatusRecorded, Provider: req.Provider, Classification: "success"}
		return out, nil
	}
	if err := HandOffWritableDir(filepath.Join(WorkRoot, "home")); err != nil {
		return Outcome{Status: StatusFinalizerFailed, Provider: req.Provider}, err
	}
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed, Provider: req.Provider}, fmt.Errorf("AWS credentials or configuration are not available")
	}
	handoff, err := authhandoff.New(ssm.NewFromConfig(cfg), authhandoff.Binding{
		Provider:            req.Provider,
		AttemptID:           req.AttemptID,
		HandoffID:           req.HandoffID,
		CheckpointParameter: req.CheckpointParameter,
		ResponseParameter:   req.ResponseParameter,
	})
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed, Provider: req.Provider}, err
	}
	if err := runNativeAuth(ctx, req.Provider, handoff); err != nil {
		return Outcome{Status: StatusFinalizerFailed, Provider: req.Provider}, err
	}
	out := Outcome{Status: StatusRecorded, Provider: req.Provider, Classification: "success"}
	return out, nil
}

var runAuthProcess = defaultRunAuthProcess

func runNativeAuth(ctx context.Context, provider string, handoff *authhandoff.Handoff) error {
	return runAuthProcess(ctx, provider, handoff)
}

func defaultRunAuthProcess(ctx context.Context, provider string, handoff *authhandoff.Handoff) error {
	path, args, env, err := authCommand(provider)
	if err != nil {
		return err
	}
	return withProviderAuthLock(ctx, provider, func() error {
		if provider == reviewer.Antigravity {
			return runAntigravityAuth(ctx, path, env, handoff)
		}
		cmd := exec.CommandContext(ctx, path, args...)
		cmd.Env = env
		cmd.Dir = filepath.Join(WorkRoot, "home")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Credential: NativeCredential()}
		stdout := &authObserver{ctx: ctx, provider: provider, handoff: handoff}
		cmd.Stdout = stdout
		cmd.Stderr = stdout
		err = cmd.Run()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return reviewerClass(provider, reviewer.AuthenticationRequired, "auth", "native authentication failed")
		}
		return nil
	})
}

func authCommand(provider string) (string, []string, []string, error) {
	home := filepath.Join(WorkRoot, "home")
	base := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"TZ=UTC",
	}
	switch provider {
	case reviewer.Codex:
		return "/opt/providers/codex/codex", []string{"login", "--device-auth"}, append(base, "CODEX_HOME="+AuthMount, "CODEX_DISABLE_AUTO_UPDATE=1"), nil
	case reviewer.Grok:
		return "/opt/providers/grok/grok", []string{"login", "--device-auth"}, append(base, "GROK_HOME="+AuthMount, "GROK_DISABLE_API_KEY_AUTH=true", "GROK_DISABLE_AUTOUPDATER=true"), nil
	case reviewer.Antigravity:
		return "/opt/providers/antigravity/agy", nil, append(base,
			"JETSKI_APP_DATA_DIR="+AuthMount,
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

type authObserver struct {
	ctx       context.Context
	provider  string
	handoff   *authhandoff.Handoff
	buf       []byte
	published bool
}

func (o *authObserver) Write(p []byte) (int, error) {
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
		return 0, err
	}
	o.published = true
	return len(p), nil
}

func stripANSI(raw []byte) string {
	return string(ansiEscapePattern.ReplaceAll(raw, nil))
}

func firstProviderURL(provider, plain string) string {
	for _, match := range httpsURLPattern.FindAllString(plain, -1) {
		candidate := strings.TrimRight(match, ".,)")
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
