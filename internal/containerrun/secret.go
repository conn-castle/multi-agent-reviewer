package containerrun

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

// ProjectAntigravitySecret copies the already-authorized Linux Secret Service
// item (service=gemini, username=antigravity) into a temporary file. The file
// is never placed under a retained run directory. Returns an empty path when
// the item cannot be projected.
func ProjectAntigravitySecret(ctx context.Context, repoRoot string) (string, func(), error) {
	script := filepath.Join(repoRoot, "docker", "antigravity-project-secret.py")
	if _, err := os.Stat(script); err != nil {
		return "", nil, nil
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		return "", nil, nil
	}
	scratch, err := agentLayerTmp()
	if err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp(scratch, "mar-agy-secret-")
	if err != nil {
		return "", nil, err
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
			return "", nil, projectErr
		}
		return "", nil, nil
	}
	info, err := os.Stat(dest)
	if err != nil || info.Size() == 0 {
		cleanup()
		return "", nil, nil
	}
	return dest, cleanup, nil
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
