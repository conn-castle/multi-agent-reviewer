package cloudstage

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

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

func runAntigravityAuth(ctx context.Context, path string, env []string, handoff *authhandoff.Handoff) error {
	return runAntigravityAuthProcess(ctx, path, env, handoff, NativeCredential(), AuthMount, filepath.Join(WorkRoot, "home"))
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
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}

	terminal, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 120})
	if err != nil {
		return fmt.Errorf("%w: %v", reviewerClass(reviewer.Antigravity, reviewer.LaunchFailed, "auth", "native authentication could not start"), err)
	}
	defer terminal.Close()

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
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if result != nil {
				return reviewerClass(reviewer.Antigravity, reviewer.AuthenticationRequired, "auth", "native authentication failed")
			}
			return reviewerClass(reviewer.Antigravity, reviewer.AuthenticationRequired, "auth", "native authentication ended before credentials were stored")
		case item := <-reads:
			if item.err != nil {
				if !errors.Is(item.err, io.EOF) && !errors.Is(item.err, syscall.EIO) {
					return reviewerClass(reviewer.Antigravity, reviewer.NativeFailed, "auth", "native authentication output failed")
				}
				continue
			}
			total += len(item.body)
			if total > antigravityPTYLimit {
				return reviewerClass(reviewer.Antigravity, reviewer.InvalidOutput, "auth", "native authentication output exceeded the limit")
			}
			visible = append(visible, item.body...)
			if len(visible) > 65536 {
				visible = visible[len(visible)-65536:]
			}
			plain := stripANSI(visible)
			if !menuSelected && strings.Contains(plain, "Select login method:") && strings.Contains(plain, "Google OAuth") {
				if _, err := terminal.Write([]byte{'\r'}); err != nil {
					return reviewerClass(reviewer.Antigravity, reviewer.NativeFailed, "auth", "native authentication input failed")
				}
				menuSelected = true
			}
			if !observer.published {
				if _, err := observer.Write(item.body); err != nil {
					return err
				}
			}
			if submitted && antigravityDenied(plain) {
				return reviewerClass(reviewer.Antigravity, reviewer.AuthenticationRequired, "auth", "authorization was rejected")
			}
		case response := <-responses:
			if response.err != nil {
				return response.err
			}
			if !observer.published || !validAntigravityResponse(response.value) {
				return reviewerClass(reviewer.Antigravity, reviewer.InvalidRequest, "auth", "authorization response is invalid")
			}
			baseline, err = antigravityTokenDigest(authRoot)
			if err != nil {
				return err
			}
			if _, err := io.WriteString(terminal, response.value+"\r"); err != nil {
				return reviewerClass(reviewer.Antigravity, reviewer.NativeFailed, "auth", "native authentication input failed")
			}
			submitted = true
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
				cancel()
				select {
				case <-waited:
					return nil
				case <-time.After(5 * time.Second):
					return reviewerClass(reviewer.Antigravity, reviewer.NativeFailed, "auth", "native authentication did not stop")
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
	for _, path := range []string{
		filepath.Join(authRoot, "antigravity-oauth-token"),
		filepath.Join(authRoot, "antigravity-cli", "antigravity-oauth-token"),
	} {
		body, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", reviewerClass(reviewer.Antigravity, reviewer.LaunchFailed, "auth", "durable authentication state could not be verified")
		}
		if len(body) == 0 {
			return "", nil
		}
		sum := sha256.Sum256(body)
		for i := range body {
			body[i] = 0
		}
		return fmt.Sprintf("%x", sum[:]), nil
	}
	return "", nil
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
		return parsed.Hostname() == "accounts.x.ai" && strings.HasPrefix(parsed.Path, "/oauth2/device")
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

func antigravityDenied(plain string) bool {
	lower := strings.ToLower(plain)
	for _, marker := range []string{"invalid authorization code", "authentication failed", "sign-in failed", "authorization denied", "authorization rejected", "invalid_grant"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}
