package cloudstage

import (
	"context"
	"errors"
	"syscall"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

// PrepareCapacity is emitted only at local workspace/snapshot boundaries, with
// trustworthy exhaustion proof and confirmed absence of an immutable run commit.
type PrepareCapacity struct{}

func (*PrepareCapacity) Error() string {
	return "the task ran out of disk space while preparing the code; increase the Prepare task's storage"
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
	key, keyErr := artifacts.RunKey(req.RunID, artifacts.PrepareResultPath)
	if keyErr != nil {
		return err
	}
	present, probed, probeErr := artifacts.ProbeExists(ctx, store, req.Bucket, key)
	if probeErr != nil || !probed || present {
		return err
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
