package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
)

func TestFinishRetainsFiveSecondTailAfterStageCancellation(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	stage, cancel := context.WithCancel(context.Background())
	store := &canceledTimingStore{}
	ctx, trace, err := With(stage, store, "mar-test", "runs/abcdefghijklmnop/timing")
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	// The store blocks through the PUT deadline. A fresh reconciliation budget
	// after it would accept the fake Store's read and falsely return success.
	started := time.Now()
	err = trace.Finish(ctx)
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
			err = trace.Finish(ctx)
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
	ctx, trace, err := With(WithDiagnosticDeadline(runtime, time.Now().Add(-time.Second)), store, "mar-test", "runs/abcdefghijklmnop/timing")
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "report"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	// The reserve is not the stage's deadline: callers must not relabel it as one.
	if err = trace.Finish(ctx); !errors.Is(err, errDiagnosticBudgetExhausted) || errors.Is(err, context.DeadlineExceeded) || store.completed != 0 {
		t.Fatalf("expired runtime still attempted storage: writes=%d err=%v", store.completed, err)
	}
	lines := logctxtest.Lines(t, logs.Bytes())
	if len(lines) != 2 || lines[0]["msg"] != "stage_timing_storage_failed" || lines[0]["reason"] != "diagnostic_budget_exhausted" || lines[0]["error_type"] != "telemetry.diagnosticBudgetExhausted" {
		t.Fatalf("exhausted host budget was not named: %s", logs.String())
	}
	event, _ := lines[1]["event"].(map[string]any)
	if lines[1]["msg"] != "stage_timing" || lines[1]["level"] != "INFO" || lines[1]["prefix"] != lines[0]["prefix"] || event["name"] != "stage" || event["phase"] != "completed" {
		t.Fatalf("missing completion fallback: %s", logs.String())
	}
}

// retriedCompletionStore fails the operation's first completion write as an
// unconfirmed transient failure, then records the retry's upload deadline.
type retriedCompletionStore struct {
	testStore
	attempts int
	retry    time.Time
}

func (s *retriedCompletionStore) PutImmutable(ctx context.Context, _, _ string, body io.Reader, _ int64, _, _ string) error {
	var event Event
	if err := json.NewDecoder(body).Decode(&event); err != nil {
		return err
	}
	if event.Phase != "completed" || event.Name != "read_artifact" {
		return nil
	}
	s.attempts++
	if s.attempts == 1 {
		return io.ErrUnexpectedEOF
	}
	s.retry, _ = ctx.Deadline()
	return nil
}

// The first write never landed, so recovery retries it.
func (*retriedCompletionStore) ExactObjectExists(context.Context, string, string) (bool, error) {
	return false, nil
}

// A host without a diagnostic deadline (for example an ECS stage without a
// completion callback) keeps the five-second post-deadline margin instead of
// spending the full 20-second completion budget past its stage deadline. The
// retry starts after the stage deadline, so its upload bound is exactly that
// shared cap rather than its own five-second attempt timeout.
func TestLiveCompletionTailEndsWithinCancelledTailOfStageDeadline(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	stage, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	stageDeadline, _ := stage.Deadline()
	store := &retriedCompletionStore{}
	ctx, trace, err := With(stage, store, "mar-test", "runs/abcdefghijklmnop/timing")
	if err != nil {
		t.Fatal(err)
	}
	Start(ctx, "read_artifact")(nil)
	if want := stageDeadline.Add(5 * time.Second); store.attempts != 2 || !store.retry.Equal(want) {
		t.Fatalf("retry upload deadline=%s after %d attempts, want shared cap %s", store.retry, store.attempts, want)
	}
	if err := trace.Finish(ctx); err != nil {
		t.Fatalf("recovered completion was reported as lost: %v", err)
	}
}
