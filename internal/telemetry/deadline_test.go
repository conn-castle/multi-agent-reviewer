package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestFinishRetainsFiveSecondTailAfterStageCancellation(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	stage, cancel := context.WithCancel(context.Background())
	store := &canceledTimingStore{}
	_, trace, err := With(stage, store, "mar-test", "runs/abcdefghijklmnop/timing")
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	// The store blocks through the PUT deadline. A fresh reconciliation budget
	// after it would accept the fake Store's read and falsely return success.
	started := time.Now()
	err = trace.Finish()
	if !errors.Is(err, context.DeadlineExceeded) || store.calls != 1 || time.Since(started) > 7*time.Second {
		t.Fatalf("Finish lost its cancelled-stage budget: calls=%d err=%v", store.calls, err)
	}
}

type runtimeTailStore struct {
	testStore
	completed int
	deadline  time.Time
}

func (s *runtimeTailStore) PutImmutable(ctx context.Context, _, _ string, body io.Reader, _ int64, _, _ string) error {
	var event Event
	if err := json.NewDecoder(body).Decode(&event); err != nil {
		return err
	}
	if event.Phase != "completed" {
		return nil
	}
	s.completed++
	s.deadline, _ = ctx.Deadline()
	<-ctx.Done()
	return ctx.Err()
}

func TestCompletionReturnsBeforeRuntimeDeadline(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	for _, mode := range []string{"finish_live", "finish_cancelled", "operation_completed"} {
		t.Run(mode, func(t *testing.T) {
			runtime, cancelRuntime := context.WithTimeout(context.Background(), 1100*time.Millisecond)
			defer cancelRuntime()
			runtimeDeadline, _ := runtime.Deadline()
			runtime = WithDiagnosticDeadline(runtime, runtimeDeadline.Add(-time.Second))
			work, cancelWork := context.WithTimeout(runtime, 50*time.Millisecond)
			defer cancelWork()
			// A later nested diagnostic bound cannot extend the host's original
			// reserve, even when the work deadline itself differs.
			work = WithDiagnosticDeadline(work, runtimeDeadline)
			store := &runtimeTailStore{}
			ctx, trace, err := With(work, store, "mar-test", "runs/abcdefghijklmnop/timing")
			if err != nil {
				t.Fatal(err)
			}
			if mode == "finish_cancelled" {
				cancelWork()
			}
			if mode == "operation_completed" {
				Start(ctx, "read_artifact")(nil)
			}
			err = trace.Finish()
			if !errors.Is(err, context.DeadlineExceeded) || store.completed != 1 || !time.Now().Before(runtimeDeadline) || store.deadline.After(runtimeDeadline.Add(-time.Second)) {
				t.Fatalf("completion overran runtime or lost its diagnostic budget: completed=%d upload_deadline=%s runtime_deadline=%s err=%v", store.completed, store.deadline, runtimeDeadline, err)
			}
		})
	}
}

func TestExpiredDiagnosticBudgetSkipsCompletionUpload(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	runtime, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	store := &runtimeTailStore{}
	_, trace, err := With(WithDiagnosticDeadline(runtime, time.Now().Add(-time.Second)), store, "mar-test", "runs/abcdefghijklmnop/timing")
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	if err = trace.Finish(); !errors.Is(err, context.DeadlineExceeded) || store.completed != 0 {
		t.Fatalf("expired runtime still attempted storage: writes=%d err=%v", store.completed, err)
	}
	if !strings.Contains(logs.String(), `"msg":"stage_timing_storage_failed"`) || !strings.Contains(logs.String(), `"reason":"diagnostic_budget_exhausted"`) {
		t.Fatalf("exhausted host budget was not named: %s", logs.String())
	}
}

// stalledCompletionStore stalls only the operation's completion upload.
type stalledCompletionStore struct {
	testStore
	attempts int
}

func (s *stalledCompletionStore) PutImmutable(ctx context.Context, _, _ string, body io.Reader, _ int64, _, _ string) error {
	var event Event
	if err := json.NewDecoder(body).Decode(&event); err != nil {
		return err
	}
	if event.Phase != "completed" || event.Name != "read_artifact" {
		return nil
	}
	s.attempts++
	<-ctx.Done()
	return ctx.Err()
}

// The stalled write never landed, so every attempt deadline is retryable.
func (*stalledCompletionStore) ExactObjectExists(context.Context, string, string) (bool, error) {
	return false, nil
}

// A host without a diagnostic deadline (for example an ECS stage without a
// completion callback) keeps the five-second post-deadline margin instead of
// spending the full 20-second completion budget past its stage deadline.
func TestLiveCompletionTailEndsWithinCancelledTailOfStageDeadline(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	stage, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	stageDeadline, _ := stage.Deadline()
	store := &stalledCompletionStore{}
	ctx, _, err := With(stage, store, "mar-test", "runs/abcdefghijklmnop/timing")
	if err != nil {
		t.Fatal(err)
	}
	Start(ctx, "read_artifact")(nil)
	if returned := time.Now(); store.attempts == 0 || returned.After(stageDeadline.Add(5*time.Second+500*time.Millisecond)) {
		t.Fatalf("completion upload ran %s past the stage deadline after %d attempts", returned.Sub(stageDeadline), store.attempts)
	}
}
