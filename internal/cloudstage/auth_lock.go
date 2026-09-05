package cloudstage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

const authLockPollInterval = 100 * time.Millisecond

// withProviderAuthLock serializes every native process that can refresh one
// provider's durable subscription credentials. Amazon EFS exposes NFSv4 file
// locking across tasks; all callers use this host-owned advisory lock.
func withProviderAuthLock(ctx context.Context, provider string, fn func() error) error {
	if provider == reviewer.Claude {
		return fn()
	}
	err := withFileLock(ctx, filepath.Join(AuthMount, ".mar-auth.lock"), fn)
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w: %v", reviewerClass(provider, reviewer.LaunchFailed, "auth-lock", "provider auth lock failed"), err)
}

func withFileLock(ctx context.Context, path string, fn func() error) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("provider auth lock could not be opened: %w", err)
	}
	defer file.Close()

	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return fmt.Errorf("provider auth lock could not be acquired: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(authLockPollInterval):
		}
	}
	defer syscall.Flock(int(file.Fd()), syscall.LOCK_UN) //nolint:errcheck -- closing the descriptor also releases the lock
	return fn()
}
