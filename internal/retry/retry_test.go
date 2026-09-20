package retry_test

import (
	"context"
	"errors"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/retry"
)

func TestPermanentAndCancelledOperationsAreNotRepeated(t *testing.T) {
	want := errors.New("permanent")
	calls := 0
	err := retry.Do(context.Background(), "test", func() error { calls++; return want }, func(error) bool { return false })
	if !errors.Is(err, want) || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = retry.Do(ctx, "test", func() error { calls++; return nil }, func(error) bool { return true })
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("cancelled operation ran: calls=%d err=%v", calls, err)
	}
}

func TestCancellationDuringBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	err := retry.Do(ctx, "test", func() error { calls++; return errors.New("transient") }, func(error) bool { cancel(); return true })
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}
