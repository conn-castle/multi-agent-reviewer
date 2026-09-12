package cloudstage

import (
	"context"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/finalize"
)

// Coverage is committed only after publication and history have both succeeded.
func completeCoverage(ctx context.Context, host Host, store artifacts.Store, req finalize.Request) error {
	progress, err := host.loadProgress(ctx)
	if err != nil {
		return err
	}
	return finalize.CompleteCoverage(ctx, progress, store, req)
}
