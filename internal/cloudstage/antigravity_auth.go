package cloudstage

import (
	"context"
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/creack/pty"

	"github.com/conn-castle/multi-agent-reviewer/internal/authhandoff"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

const (
	antigravityPTYLimit = 1 << 20
	antigravityPoll     = 500 * time.Millisecond
)

type ptyRead struct {
	body []byte
	err  error
}

type authResponse struct {
	value string
	err   error
}

func runAntigravityAuth(ctx context.Context, path string, env []string, handoff *authhandoff.Handoff, authRoot, workDir string) error {
	geminiHome := filepath.Join(workDir, ".gemini")
	if err := os.Symlink(authRoot, geminiHome); err != nil {
		return reviewerClass(reviewer.Antigravity, reviewer.LaunchFailed, "auth", "MAR could not prepare Antigravity's sign-in folder; check the task's disk space and permissions")
	}
	return runAntigravityAuthProcess(ctx, path, env, handoff, NativeCredential(), authRoot, workDir)
}

func runAntigravityAuthProcess(ctx context.Context, path string, env []string, handoff *authhandoff.Handoff, credential *syscall.Credential, authRoot, workDir string) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(runCtx, path)
	cmd.Env = env
	cmd.Dir = workDir
	if credential != nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: credential}
	}
	cmd.WaitDelay = 4 * time.Second
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		logctx.StopRequested(ctx, "sign_in_ended", "native_process")
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}

	terminal, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 120})
	if err != nil {
		return authClass(reviewer.Antigravity, reviewer.LaunchFailed, "auth", "Antigravity sign-in could not start; check the MAR worker image", err)
	}
	defer terminal.Close()
	handoff.Progress(ctx, "native_started")

	reads := make(chan ptyRead, 1)
	go readPTY(runCtx, terminal, reads)
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	responses := make(chan authResponse, 1)
	go func() {
		value, err := handoff.WaitResponse(runCtx)
		responses <- authResponse{value: value, err: err}
	}()

	observer := &authObserver{ctx: ctx, provider: reviewer.Antigravity, handoff: handoff}
	var visible []byte
	var total int
	menuSelected := false
	submitted := false
	baseline := ""
	stable := 0
	ticker := time.NewTicker(antigravityPoll)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case result := <-waited:
			handoff.Progress(ctx, "native_exited", nativeExitAttrs(result)...)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if result != nil {
				return nativeAuthExit(reviewer.Antigravity, "Antigravity sign-in did not complete; start the connection again", result)
			}
			current, digestErr := antigravityTokenDigest(authRoot)
			if digestErr != nil {
				return digestErr
			}
			if submitted && current != "" && current != baseline {
				return nil
			}
			return reviewerClass(reviewer.Antigravity, reviewer.AuthenticationRequired, "auth", "Antigravity sign-in ended before the account was saved; start the connection again")
		case item := <-reads:
			if item.err != nil {
				if !errors.Is(item.err, io.EOF) && !errors.Is(item.err, syscall.EIO) {
					return reviewerClass(reviewer.Antigravity, reviewer.NativeFailed, "auth", "MAR could not read the Antigravity sign-in screen; start the connection again")
				}
				continue
			}
			total += len(item.body)
			if total > antigravityPTYLimit {
				return reviewerClass(reviewer.Antigravity, reviewer.InvalidOutput, "auth", "the Antigravity sign-in screen returned too much output; start the connection again")
			}
			visible = append(visible, item.body...)
			if len(visible) > 65536 {
				visible = visible[len(visible)-65536:]
			}
			plain := stripANSI(visible)
			if !menuSelected && strings.Contains(plain, "Select login method:") && strings.Contains(plain, "Google OAuth") {
				if _, err := terminal.Write([]byte{'\r'}); err != nil {
					return reviewerClass(reviewer.Antigravity, reviewer.NativeFailed, "auth", "MAR could not send input to Antigravity sign-in; start the connection again")
				}
				menuSelected = true
			}
			if !observer.published {
				if _, err := observer.Write(item.body); err != nil {
					return err
				}
			}
			if submitted && antigravityDenied(plain) {
				return reviewerClass(reviewer.Antigravity, reviewer.AuthenticationRequired, "auth", "Antigravity rejected the sign-in code; start the connection again and paste the full code")
			}
		case response := <-responses:
			if response.err != nil {
				return response.err
			}
			if !observer.published || !validAntigravityResponse(response.value) {
				return reviewerClass(reviewer.Antigravity, reviewer.InvalidRequest, "auth", "the Antigravity sign-in code is not valid; start the connection again and paste the full code")
			}
			baseline, err = antigravityTokenDigest(authRoot)
			if err != nil {
				return err
			}
			if _, err := io.WriteString(terminal, response.value+"\r"); err != nil {
				return reviewerClass(reviewer.Antigravity, reviewer.NativeFailed, "auth", "MAR could not send input to Antigravity sign-in; start the connection again")
			}
			submitted = true
			handoff.Progress(ctx, "response_written_to_native")
		case <-ticker.C:
			if !submitted {
				continue
			}
			current, err := antigravityTokenDigest(authRoot)
			if err != nil {
				return err
			}
			if current != "" && current != baseline {
				stable++
			} else {
				stable = 0
			}
			if stable >= 2 {
				handoff.Progress(ctx, "native_credentials_observed")
				cancel()
				select {
				case <-waited:
					return nil
				case <-time.After(5 * time.Second):
					return reviewerClass(reviewer.Antigravity, reviewer.NativeFailed, "auth", "the Antigravity sign-in process did not stop; start the connection again")
				}
			}
		}
	}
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

func antigravityTokenDigest(authRoot string) (string, error) {
	return reviewer.CredentialDigest(reviewer.Antigravity, authRoot)
}

func validProviderURL(provider, raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil || parsed.Hostname() == "" || parsed.Port() != "" || parsed.Fragment != "" {
		return false
	}
	switch provider {
	case reviewer.Codex:
		return raw == codexDeviceURL
	case reviewer.Grok:
		return parsed.Hostname() == "accounts.x.ai" && parsed.Path == "/oauth2/device"
	case reviewer.Muse:
		return parsed.Hostname() == "auth.meta.com" && parsed.Path == "/oauth/device/"
	case reviewer.Claude:
		return parsed.Hostname() == "claude.com" && parsed.Path == "/cai/oauth/authorize" && parsed.Query().Get("code") == "true" && parsed.Query().Get("response_type") == "code" && parsed.Query().Get("state") != "" && parsed.Query().Get("code_challenge") != ""
	case reviewer.Antigravity:
		return (parsed.Hostname() == "accounts.google.com" || parsed.Hostname() == "antigravity.google") && parsed.RawQuery != ""
	default:
		return false
	}
}

func validAntigravityResponse(value string) bool {
	if len(value) < 4 || len(value) > 4096 || strings.ContainsAny(value, " \t\r\n") {
		return false
	}
	lower := strings.ToLower(value)
	return !strings.Contains(lower, "api_key") && !strings.HasPrefix(value, "AIza")
}

var approvalCodePattern = regexp.MustCompile(`^[A-Z0-9]{4,16}(-[A-Z0-9]{2,12}){0,5}$`)

// ValidApprovalCheckpoint is shared by native login and the authenticated UI.
func ValidApprovalCheckpoint(provider string, c authhandoff.Checkpoint) bool {
	if !validProviderURL(provider, c.URL) {
		return false
	}
	if provider == reviewer.Claude || provider == reviewer.Antigravity {
		return c.ResponseShape == "authorization-code" && c.Code == ""
	}
	return c.ResponseShape == "browser-device-approval" && approvalCodePattern.MatchString(c.Code)
}

func ValidAuthorizationResponse(value string) bool {
	if !validAntigravityResponse(value) || len(value) > 2048 || strings.HasPrefix(value, "sk-") {
		return false
	}
	for _, r := range value {
		if r < 33 || r > 126 {
			return false
		}
	}
	return true
}

func antigravityDenied(plain string) bool {
	lower := strings.ToLower(plain)
	for _, marker := range []string{"invalid authorization code", "authentication failed", "sign-in failed", "authorization denied", "authorization rejected", "invalid_grant"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}
