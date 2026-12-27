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
	return reviewer.CheckoutIntegrity(ctx, dir, wantHead)
}

func ExtractAndVerifyCheckout(ctx context.Context, provider, archive, dest, wantHead string) error {
	if err := prepare.ExtractCheckout(archive, dest); err != nil {
		return Classified(provider, reviewer.InvalidRequest, "extract", err.Error())
	}
	head, err := GitRevParse(ctx, dest)
	if err != nil || head != wantHead {
		return Classified(provider, reviewer.InvalidRequest, "checkout", "the saved code is not at the commit under review")
	}
	if CheckoutIntegrity(ctx, dest, wantHead) != "clean" {
		return Classified(provider, reviewer.InvalidRequest, "checkout", "the saved code does not exactly match the commit under review")
	}
	return nil
}
