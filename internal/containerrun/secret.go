package containerrun

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// SecretProjection is one Antigravity secret projection. Path is empty when no
// secret was projected; Unavailable then names why with a stable reason:
// script_missing, python_missing, projection_failed or empty_secret.
type SecretProjection struct {
	Path        string
	Cleanup     func()
	Unavailable string
	// exitCode is the projection script's exit code for projection_failed,
	// or -1 when it has none.
	exitCode int
}

// LogUnavailable records optional absence at Debug and failed projection at
// Warning, with the caller's correlation attributes
// (run_id, attempt_id or container) so the reason can be tied to its run. It
// does nothing when a secret was projected.
func (p SecretProjection) LogUnavailable(correlation ...any) {
	if p.Unavailable == "" {
		return
	}
	attrs := append(append([]any{}, correlation...), "provider", reviewer.Antigravity, "reason", p.Unavailable)
	if p.Unavailable == "projection_failed" && p.exitCode >= 0 {
		attrs = append(attrs, "exit_code", p.exitCode)
	}
	level := slog.LevelWarn
	if p.Unavailable == "empty_secret" {
		level = slog.LevelDebug
	}
	slog.Log(context.Background(), level, "antigravity_secret_not_projected", attrs...)
}

// ExplainAuthFailure adds the projection reason as a secondary diagnostic when
// a review without a projected secret ends authentication_required, so the
// missing secret stays attributable.
func (p SecretProjection) ExplainAuthFailure(provider string, err error) error {
	if p.Unavailable == "" || reviewer.Classify(err) != reviewer.AuthenticationRequired {
		return err
	}
	return reviewer.WithSecondary(err, reviewerClass(reviewer.AuthenticationRequired, provider, "auth-source", "antigravity secret was not projected ("+p.Unavailable+")"))
}

// ProjectAntigravitySecret copies the already-authorized Linux Secret Service
// item (service=gemini, username=antigravity) into a temporary file. The file
// is never placed under a retained run directory. When the item cannot be
// projected the review still runs without it; the reason is returned in
// Unavailable, and the caller logs it with LogUnavailable where the run's
// correlation IDs are known.
func ProjectAntigravitySecret(ctx context.Context, repoRoot string) (SecretProjection, error) {
	script := filepath.Join(repoRoot, "docker", "antigravity-project-secret.py")
	if _, err := os.Stat(script); err != nil {
		return secretUnavailable("script_missing", -1), nil
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		return secretUnavailable("python_missing", -1), nil
	}
	scratch, err := agentLayerTmp()
	if err != nil {
		return SecretProjection{}, err
	}
	dir, err := os.MkdirTemp(scratch, "mar-agy-secret-")
	if err != nil {
		return SecretProjection{}, err
	}
	cleanup := func() {
		_ = os.RemoveAll(dir)
	}
	dest := filepath.Join(dir, "secret")
	projectCtx, cancelProject := context.WithTimeout(ctx, 30*time.Second)
	defer cancelProject()
	cmd := exec.CommandContext(projectCtx, python, script, dest)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"DBUS_SESSION_BUS_ADDRESS=" + dbusSessionAddress(),
		"XDG_RUNTIME_DIR=" + os.Getenv("XDG_RUNTIME_DIR"),
		"LANG=" + os.Getenv("LANG"),
	}
	if err := cmd.Run(); err != nil {
		cleanup()
		if projectErr := projectCtx.Err(); projectErr != nil {
			return SecretProjection{}, projectErr
		}
		code := -1
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		}
		return secretUnavailable("projection_failed", code), nil
	}
	info, err := os.Stat(dest)
	if err != nil || info.Size() == 0 {
		cleanup()
		return secretUnavailable("empty_secret", -1), nil
	}
	return SecretProjection{Path: dest, Cleanup: cleanup}, nil
}

func secretUnavailable(reason string, exitCode int) SecretProjection {
	return SecretProjection{Unavailable: reason, exitCode: exitCode}
}

func dbusSessionAddress() string {
	if value := os.Getenv("DBUS_SESSION_BUS_ADDRESS"); value != "" {
		return value
	}
	path := "/run/user/" + strconv.Itoa(os.Getuid()) + "/bus"
	if _, err := os.Stat(path); err == nil {
		return "unix:path=" + path
	}
	return ""
}
