package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestPublicationLockSerializesWorkers(t *testing.T) {
	first, second := openTestDB(t), openTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	run := fmt.Sprintf("publication-lock-%d", time.Now().UnixNano())
	release, err := first.LockPublication(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()

	// A separate worker may publish another run while this one is locked.
	otherRelease, err := second.LockPublication(ctx, run+"-other")
	if err != nil {
		t.Fatal(err)
	}
	otherRelease()

	wait, stop := context.WithTimeout(ctx, 150*time.Millisecond)
	blockedRelease, err := second.LockPublication(wait, run)
	stop()
	if blockedRelease != nil {
		blockedRelease()
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("another worker acquired a held publication lock: %v", err)
	}

	release()
	release = nil
	nextRelease, err := second.LockPublication(ctx, run)
	if err != nil {
		t.Fatalf("publication lock remained held after release: %v", err)
	}
	nextRelease()
}
