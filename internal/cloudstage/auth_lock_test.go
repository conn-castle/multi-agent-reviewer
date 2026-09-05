package cloudstage

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestFileLockSerializesCallersAndHonorsCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.lock")
	locked := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- withFileLock(context.Background(), path, func() error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	called := false
	err := withFileLock(ctx, path, func() error {
		called = true
		return nil
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lock wait error=%v", err)
	}
	if called {
		t.Fatal("contending callback ran without the lock")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
