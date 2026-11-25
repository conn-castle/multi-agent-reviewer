package cloudstage

import (
	"context"
	"errors"
	"slices"
	"syscall"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

// Keep the commit markers and the legacy partial uploads distinct. A new
// snapshot is pinned by its digest and can safely survive an interrupted PUT.
func preparationKeys(runID string) (commits, partials []string, err error) {
	result, err := artifacts.RunKey(runID, artifacts.PrepareResultPath)
	if err != nil {
		return nil, nil, err
	}
	prefix := artifacts.RunPrefix(runID) + "/"
	return []string{result, prefix + "run-manifest.json"},
		[]string{prefix + "checkout.tar.gz", prefix + "diff.patch"}, nil
}

// PrepareCapacity is emitted only at local workspace/snapshot boundaries, with
// trustworthy exhaustion proof and confirmed absence of an immutable run commit.
type PrepareCapacity struct{}

func (*PrepareCapacity) Error() string {
	return "preparation scratch capacity exhausted before immutable upload"
}
func (*PrepareCapacity) AuthoredFailure() {}

func preparationCapacity(ctx context.Context, h Host, store artifacts.Store, req PrepareRequest, path string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if h.CapacityCheck == nil || !h.CapacityCheck(path, err) {
		return err
	}
	if alive := h.checkAlive(ctx); alive != nil {
		return errors.Join(alive, ctx.Err(), err)
	}
	commits, partials, keyErr := preparationKeys(req.RunID)
	if keyErr != nil {
		return err
	}
	for _, key := range slices.Concat(commits, partials) {
		present, probed, e := artifacts.ProbeExists(ctx, store, req.Bucket, key)
		if e != nil || !probed || present {
			return err
		} // partial upload also forbids fallback
	}
	// A digest-addressed snapshot does not commit a run. ECS can verify and
	// reuse it or write another digest key before committing the result.
	// Object probes can outlive the first liveness check. Preserve cancellation
	// and the original kernel/operation cause, and never emit fallback after stop.
	if alive := h.checkAlive(ctx); alive != nil {
		return errors.Join(alive, ctx.Err(), err)
	}
	return &PrepareCapacity{}
}
func IsStorageExhausted(_ string, err error) bool {
	// Classification follows real kernel errors, including the Git runner's
	// live allocation probe. Full scratch alone cannot reclassify permission,
	// application or timeout failures as capacity.
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}
