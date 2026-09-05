package stage

import (
	"context"
	"os"
	"os/exec"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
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

func ExtractAndVerifyCheckout(ctx context.Context, provider, archive, dest, wantHead string) error {
	if err := prepare.ExtractCheckout(archive, dest); err != nil {
		return Classified(provider, reviewer.InvalidRequest, "extract", err.Error())
	}
	head, err := GitRevParse(ctx, dest)
	if err != nil || head != wantHead {
		return Classified(provider, reviewer.InvalidRequest, "checkout", "extracted checkout is not the reviewed head")
	}
	if CheckoutIntegrity(ctx, dest, wantHead) != "clean" {
		return Classified(provider, reviewer.InvalidRequest, "checkout", "extracted checkout is not clean")
	}
	return nil
}
