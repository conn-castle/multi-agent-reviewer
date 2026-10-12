package cloudstage

import (
	"context"
	"errors"
	"syscall"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

var preparedRunObjects = [...]string{"run-manifest.json", "checkout.tar.gz", "diff.patch"}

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
	for _, relative := range preparedRunObjects {
		key, e := artifacts.RunKey(req.RunID, relative)
		if e != nil {
			return err
		}
		present, probed, e := artifacts.ProbeExists(ctx, store, req.Bucket, key)
		if e != nil || !probed || present {
			return err
		} // partial upload also forbids fallback
	}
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
