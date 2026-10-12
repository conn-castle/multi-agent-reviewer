package prepare

import (
	"context"
	"os"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

func writeDiff(ctx context.Context, deps Deps, checkout, mergeBase, head, dest string) error {
	out, err := deps.git(ctx, checkout, "diff", "--binary", "--find-renames", "--full-index", "--no-color", "--no-ext-diff", "--end-of-options", mergeBase, head)
	if err != nil {
		return gitStepFailure("mechanical diff could not be produced", err)
	}
	if !strings.HasSuffix(out, "\n") && out != "" {
		out += "\n"
	}
	if err := os.WriteFile(dest, []byte(out), 0o600); err != nil {
		return failure.Wrap("mechanical diff could not be written", err)
	}
	return nil
}
