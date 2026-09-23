package retry_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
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

// Retry records are logged with the caller's context, so the production
// logger adds the caller's correlation (for example run_id) to them.
func TestRetryRecordsCarryCallerCorrelation(t *testing.T) {
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.NewJSONLogger(&buf))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx := logctx.With(context.Background(), "run_id", "abcdefghijklmnop", "stage", "prepare")
	calls := 0
	err := retry.Do(ctx, "s3_upload", func() error {
		calls++
		if calls == 1 {
			return errors.New("transient failure")
		}
		return nil
	}, func(error) bool { return true })
	if err != nil || calls != 2 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	want := map[string]string{"operation_failed": "WARN", "operation_recovered": "INFO"}
	seen := map[string]bool{}
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		msg, _ := record["msg"].(string)
		level, ok := want[msg]
		if !ok {
			continue
		}
		seen[msg] = true
		if record["level"] != level || record["operation"] != "s3_upload" || record["run_id"] != "abcdefghijklmnop" || record["stage"] != "prepare" {
			t.Fatalf("uncorrelated %s record: %v", msg, record)
		}
	}
	if len(seen) != 2 {
		t.Fatalf("missing retry records: %s", buf.String())
	}
}

// Only the attempt Do will not repeat is reported as final, so an operation
// can log its non-final failures as expected.
func TestOnlyTheLastAttemptIsFinal(t *testing.T) {
	var finals []bool
	err := retry.DoAttempts(context.Background(), "test", func(final bool) error {
		finals = append(finals, final)
		return errors.New("transient")
	}, func(error) bool { return true })
	if err == nil || len(finals) != retry.Attempts || finals[0] || finals[1] || !finals[2] {
		t.Fatalf("finals=%v err=%v", finals, err)
	}
}
