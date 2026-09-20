package prepare

import (
	"context"
	"fmt"
	"os"
	"strings"
)

func writeDiff(ctx context.Context, deps Deps, checkout, mergeBase, head, dest string) error {
	out, err := deps.git(ctx, checkout, "diff", "--binary", "--find-renames", "--full-index", "--no-color", "--no-ext-diff", "--end-of-options", mergeBase, head)
	if err != nil {
		return fmt.Errorf("mechanical diff could not be produced")
	}
	if !strings.HasSuffix(out, "\n") && out != "" {
		out += "\n"
	}
	if err := os.WriteFile(dest, []byte(out), 0o600); err != nil {
		return fmt.Errorf("mechanical diff could not be written")
	}
	return nil
}
