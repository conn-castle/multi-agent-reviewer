package logctx_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

func productionLogger(buf *bytes.Buffer) *slog.Logger {
	return logctx.NewJSONLogger(buf)
}

func decode(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("record %q is not JSON: %v", line, err)
		}
		records = append(records, record)
	}
	return records
}

func TestContextAttributesReachRecordsLoggedWithThatContext(t *testing.T) {
	var buf bytes.Buffer
	log := productionLogger(&buf)
	ctx := logctx.With(context.Background(), "run_id", "abcdefghijklmnop", "lambda_request_id", "req-1")
	ctx = logctx.With(ctx, "reviewer_id", "codex", "attempt_id", "codexattempt0001")

	log.ErrorContext(ctx, "service_failure", "operation", "GetObject")
	log.Info("unrelated") // no context: no correlation to add

	records := decode(t, &buf)
	got := records[0]
	if got["level"] != "ERROR" || got["msg"] != "service_failure" || got["operation"] != "GetObject" {
		t.Fatalf("record = %v", got)
	}
	for k, want := range map[string]string{"run_id": "abcdefghijklmnop", "lambda_request_id": "req-1", "reviewer_id": "codex", "attempt_id": "codexattempt0001"} {
		if got[k] != want {
			t.Fatalf("%s = %v, want %s in %v", k, got[k], want, got)
		}
	}
	if _, ok := records[1]["run_id"]; ok {
		t.Fatalf("record without context gained correlation: %v", records[1])
	}
}

func TestExplicitAttributesWinWithoutDuplicateKeys(t *testing.T) {
	var buf bytes.Buffer
	log := productionLogger(&buf).With("stage", "finalize")
	ctx := logctx.With(context.Background(), "run_id", "context-run", "stage", "context-stage", "provider", "claude")

	log.WarnContext(ctx, "operation_failed", "run_id", "record-run")

	line := strings.TrimSpace(buf.String())
	for _, k := range []string{`"run_id"`, `"stage"`, `"provider"`} {
		if strings.Count(line, k) != 1 {
			t.Fatalf("%s appears %d times in %s", k, strings.Count(line, k), line)
		}
	}
	got := decode(t, &buf)[0]
	if got["run_id"] != "record-run" || got["stage"] != "finalize" || got["provider"] != "claude" {
		t.Fatalf("record = %v", got)
	}
}

func TestWithReplacesKeysAndIgnoresUnknownIdentifiers(t *testing.T) {
	var buf bytes.Buffer
	log := productionLogger(&buf)
	ctx := logctx.With(context.Background(), "run_id", "", "stage", "report")
	ctx = logctx.With(ctx, "run_id", "abcdefghijklmnop", "stage", "status")

	log.InfoContext(ctx, "report_started")

	line := strings.TrimSpace(buf.String())
	if strings.Count(line, `"stage"`) != 1 {
		t.Fatalf("stage repeated: %s", line)
	}
	got := decode(t, &buf)[0]
	if got["run_id"] != "abcdefghijklmnop" || got["stage"] != "status" {
		t.Fatalf("record = %v", got)
	}
	empty := logctx.With(context.Background(), "run_id", "")
	if len(logctx.Attrs(empty)) != 0 {
		t.Fatalf("empty identifier was attached: %v", logctx.Attrs(empty))
	}
}

func TestDerivedContextDoesNotChangeParent(t *testing.T) {
	parent := logctx.With(context.Background(), "run_id", "abcdefghijklmnop")
	_ = logctx.With(parent, "reviewer_id", "codex")
	if attrs := logctx.Attrs(parent); len(attrs) != 1 || attrs[0].Key != "run_id" {
		t.Fatalf("parent attributes changed: %v", attrs)
	}
}

// Re-binding an identifier that is not known yet (an empty value) must keep
// the value the context already carries, not silently drop the correlation.
func TestEmptyValueKeepsExistingIdentifier(t *testing.T) {
	var buf bytes.Buffer
	log := productionLogger(&buf)
	ctx := logctx.With(context.Background(), "run_id", "abcdefghijklmnop", "attempt_id", "codexattempt0001")
	ctx = logctx.With(ctx, "run_id", "", "attempt_id", "", "reviewer_id", "codex")

	log.InfoContext(ctx, "report_started")

	got := decode(t, &buf)[0]
	if got["run_id"] != "abcdefghijklmnop" || got["attempt_id"] != "codexattempt0001" || got["reviewer_id"] != "codex" {
		t.Fatalf("record = %v", got)
	}
}
