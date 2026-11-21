package trustedworkflow

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
)

// stopReasons writes the stop line a stop site would write now and returns
// the reasons written so far.
func stopReasons(t *testing.T, ctx context.Context, logs *bytes.Buffer) []any {
	t.Helper()
	logctx.StopRequested(ctx, logctx.StopReason(ctx), "native_process")
	var reasons []any
	for _, line := range logctxtest.Lines(t, logs.Bytes()) {
		reasons = append(reasons, line["reason"])
	}
	return reasons
}

func TestLivenessReasonFollowsWhicheverCancelledFirst(t *testing.T) {
	for _, guardFirst := range []bool{true, false} {
		t.Run(map[bool]string{true: "guard_first", false: "parent_first"}[guardFirst], func(t *testing.T) {
			var logs bytes.Buffer
			old := slog.Default()
			slog.SetDefault(logctx.New(&logs, "fixture-prepare"))
			defer slog.SetDefault(old)
			bounded, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			if !guardFirst {
				cancel()
				bounded, cancel = context.WithTimeout(context.Background(), 50*time.Millisecond)
				defer cancel()
			}
			parent := logctx.WithDeadlineStopReason(bounded, context.Background(), "stage_deadline")
			var calls atomic.Int32
			guard, err := Start(parent, func(ctx context.Context) error {
				if calls.Add(1) == 1 {
					return nil
				}
				if guardFirst {
					// The guard's own check fails with a deadline of its own.
					return fmt.Errorf("status read: %w", context.DeadlineExceeded)
				}
				<-ctx.Done()
				return ctx.Err()
			}, 10*time.Millisecond)
			if err != nil {
				t.Fatal(err)
			}
			defer guard.Stop()
			<-guard.Context.Done()
			want := "liveness_lost"
			if !guardFirst {
				want = "stage_deadline"
			} else if parent.Err() != nil {
				t.Fatal("parent ended before the guard")
			}
			before := stopReasons(t, guard.Context, &logs)
			<-parent.Done()
			after := stopReasons(t, guard.Context, &logs)
			if len(before) != 1 || before[0] != want || len(after) != 2 || after[1] != want {
				t.Fatalf("stop reasons before and after the parent deadline: %v, %v; want %s", before, after, want)
			}
		})
	}
}
