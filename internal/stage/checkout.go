package stage

import (
	"context"
	"os"
	"os/exec"
	"strings"
)

func GitRevParse(ctx context.Context, dir string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "HEAD")
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
	}
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func CheckoutIntegrity(ctx context.Context, dir, wantHead string) string {
	head, err := GitRevParse(ctx, dir)
	if err != nil || head != wantHead {
		return "mutated"
	}
	cmd := exec.CommandContext(ctx, "git", "status", "--porcelain", "--untracked-files=all", "--ignored")
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
	}
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) != "" {
		return "mutated"
	}
	return "clean"
}
