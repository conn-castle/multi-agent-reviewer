package logctx_test

import (
	"bytes"
	"context"
	"log"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"testing/slogtest"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
)

func productionLogger(buf *bytes.Buffer) *slog.Logger {
	return logctx.New(buf, "logctx")
}

func TestContextAttributesReachRecordsLoggedWithThatContext(t *testing.T) {
	var buf bytes.Buffer
	log := productionLogger(&buf)
	ctx := logctx.With(context.Background(), "run_id", "abcdefghijklmnop", "lambda_request_id", "req-1")
	ctx = logctx.With(ctx, "reviewer_id", "codex", "provider_attempt_id", "codexattempt0001")

	log.ErrorContext(ctx, "service_failure", "operation", "GetObject")
	log.Info("unrelated") // no context: no correlation to add

	records := logctxtest.Lines(t, buf.Bytes())
	got := records[0]
	if got["level"] != "ERROR" || got["msg"] != "service_failure" || got["operation"] != "GetObject" {
		t.Fatalf("record = %v", got)
	}
	for k, want := range map[string]string{"run_id": "abcdefghijklmnop", "lambda_request_id": "req-1", "reviewer_id": "codex", "provider_attempt_id": "codexattempt0001"} {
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
	log := productionLogger(&buf).With("scope", "finalize")
	ctx := logctx.With(context.Background(), "run_id", "context-run", "scope", "context-stage", "provider", "claude")

	log.WarnContext(ctx, "operation_failed", "run_id", "record-run")

	line := strings.TrimSpace(buf.String())
	for _, k := range []string{`"run_id"`, `"scope"`, `"provider"`} {
		if strings.Count(line, k) != 1 {
			t.Fatalf("%s appears %d times in %s", k, strings.Count(line, k), line)
		}
	}
	got := logctxtest.Lines(t, buf.Bytes())[0]
	if got["run_id"] != "record-run" || got["scope"] != "finalize" || got["provider"] != "claude" {
		t.Fatalf("record = %v", got)
	}
}

func TestWithReplacesKeysAndIgnoresUnknownIdentifiers(t *testing.T) {
	var buf bytes.Buffer
	log := productionLogger(&buf)
	ctx := logctx.With(context.Background(), "run_id", "", "scope", "report")
	ctx = logctx.With(ctx, "run_id", "abcdefghijklmnop", "scope", "status")

	log.InfoContext(ctx, "report_started")

	line := strings.TrimSpace(buf.String())
	if strings.Count(line, `"scope"`) != 1 {
		t.Fatalf("scope repeated: %s", line)
	}
	got := logctxtest.Lines(t, buf.Bytes())[0]
	if got["run_id"] != "abcdefghijklmnop" || got["scope"] != "status" {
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
	ctx := logctx.With(context.Background(), "run_id", "abcdefghijklmnop", "provider_attempt_id", "codexattempt0001")
	ctx = logctx.With(ctx, "run_id", "", "provider_attempt_id", "", "reviewer_id", "codex")

	log.InfoContext(ctx, "report_started")

	got := logctxtest.Lines(t, buf.Bytes())[0]
	if got["run_id"] != "abcdefghijklmnop" || got["provider_attempt_id"] != "codexattempt0001" || got["reviewer_id"] != "codex" {
		t.Fatalf("record = %v", got)
	}
}

func TestSharedWriterCommonFieldsAndProcessPrecedence(t *testing.T) {
	var buf bytes.Buffer
	previous := slog.Default()
	level := slog.SetLogLoggerLevel(slog.LevelInfo)
	t.Cleanup(func() {
		slog.SetDefault(previous)
		slog.SetLogLoggerLevel(level)
	})
	slog.SetDefault(logctx.New(&buf, "worker"))
	slog.SetDefault(slog.Default().With(logctx.TaskARN, "task-1"))
	ctx := logctx.With(context.Background(), logctx.TaskARN, "context-task", logctx.Component, "context-component")

	slog.Info("no context")
	slog.InfoContext(ctx, "with context")
	slog.Default().With(logctx.Component, "derived-component").WarnContext(ctx, "collision",
		logctx.TaskARN, "record-task", slog.Group("", logctx.Component, "record-component", slog.MessageKey, "bad message"))
	log.Print("bridge")

	lines := logctxtest.Lines(t, buf.Bytes())
	logctxtest.RequireCommon(t, lines, "worker")
	want := []string{"no context", "with context", "collision", "bridge"}
	if len(lines) != len(want) {
		t.Fatalf("got %d log lines, want %d", len(lines), len(want))
	}
	for i, line := range lines {
		if line["task_arn"] != "task-1" || line["msg"] != want[i] {
			t.Errorf("line %d: %v", i, line)
		}
	}
	if lines[2]["level"] != "WARN" || lines[3]["level"] != "INFO" {
		t.Fatalf("changed log levels: %v", lines)
	}
}

func TestSharedWriterRequiresComponent(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("New accepted an empty component")
		}
	}()
	logctx.New(&bytes.Buffer{}, "")
}

func TestGroupNestsRecordAndLaterBoundAttributes(t *testing.T) {
	var buf bytes.Buffer
	ctx := logctx.With(context.Background(), logctx.RunID, "abcdefghijklmnop", "detail", "from-context")
	productionLogger(&buf).With(logctx.Provider, "codex").WithGroup("usage").With(logctx.Provider, "claude").
		WithGroup("tokens").InfoContext(ctx, "grouped", "input", 3, logctx.Component, "inner")

	// Context correlation and process fields stay top-level under open groups.
	line := logctxtest.Lines(t, buf.Bytes())[0]
	usage, _ := line["usage"].(map[string]any)
	tokens, _ := usage["tokens"].(map[string]any)
	if line["provider"] != "codex" || line["component"] != "logctx" || line["run_id"] != "abcdefghijklmnop" || line["detail"] != "from-context" ||
		len(usage) != 2 || usage["provider"] != "claude" || len(tokens) != 2 || tokens["input"] != float64(3) || tokens["component"] != "inner" {
		t.Fatalf("record = %v", line)
	}
}

// The writer's first-wins rule applies to a group like any attribute: a group
// named like a bound or built-in field is not written, so keys stay unique.
func TestGroupNamedLikeTopLevelFieldKeepsKeysUnique(t *testing.T) {
	for _, name := range []string{logctx.Provider, logctx.Component, slog.MessageKey, slog.TimeKey} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			productionLogger(&buf).With(logctx.Provider, "codex").WithGroup(name).Info("grouped", "model", "m")

			line := logctxtest.Lines(t, buf.Bytes())[0] // fails on a repeated key
			if line["provider"] != "codex" || line["component"] != "logctx" || line["msg"] != "grouped" || line["model"] != nil {
				t.Fatalf("record = %v", line)
			}
		})
	}
}

// First-wins applies inside a group attribute passed to a logging call, as it
// does under WithGroup.
func TestGroupAttributeKeepsFirstOfRepeatedKeys(t *testing.T) {
	var buf bytes.Buffer
	productionLogger(&buf).Info("grouped", slog.Group("usage", "input", 1, "input", 2, "output", 3))

	usage, _ := logctxtest.Lines(t, buf.Bytes())[0]["usage"].(map[string]any) // fails on a repeated key
	if len(usage) != 2 || usage["input"] != float64(1) || usage["output"] != float64(3) {
		t.Fatalf("usage = %v", usage)
	}
}

// A context correlation field is never displaced by a group of the same name,
// in either group form; a scalar record attribute still wins over the context.
func TestGroupDoesNotHideContextCorrelation(t *testing.T) {
	ctx := logctx.With(context.Background(), logctx.RunID, "abcdefghijklmnop", logctx.Provider, "codex")
	var buf bytes.Buffer
	log := productionLogger(&buf)
	log.WithGroup(logctx.RunID).InfoContext(ctx, "opened", "model", "m")
	log.InfoContext(ctx, "passed", slog.Group(logctx.RunID, "model", "m"))
	log.InfoContext(ctx, "scalar", logctx.Provider, "claude")

	lines := logctxtest.Lines(t, buf.Bytes()) // fails on a repeated key
	for _, line := range lines[:2] {
		if line["run_id"] != "abcdefghijklmnop" || line["model"] != nil {
			t.Fatalf("group displaced run_id: %v", line)
		}
	}
	if lines[2]["provider"] != "claude" || lines[2]["run_id"] != "abcdefghijklmnop" {
		t.Fatalf("scalar record attribute lost its precedence: %v", lines[2])
	}
}

// WithGroup and a group passed to a logging call filter alike: empty identity
// values are dropped, then first wins.
func TestBothGroupFormsWriteTheSameLine(t *testing.T) {
	var opened, passed bytes.Buffer
	productionLogger(&opened).WithGroup("usage").Info("grouped", logctx.Provider, "", logctx.Provider, "codex", "input", 1, "input", 2)
	productionLogger(&passed).Info("grouped", slog.Group("usage", logctx.Provider, "", logctx.Provider, "codex", "input", 1, "input", 2))

	a, b := logctxtest.Lines(t, opened.Bytes())[0], logctxtest.Lines(t, passed.Bytes())[0]
	delete(a, slog.TimeKey)
	delete(b, slog.TimeKey)
	usage, _ := a["usage"].(map[string]any)
	if !reflect.DeepEqual(a, b) || len(usage) != 2 || usage["provider"] != "codex" || usage["input"] != float64(1) {
		t.Fatalf("WithGroup wrote %v, group attribute wrote %v", a, b)
	}
}

func TestEmptyGroupIsOmitted(t *testing.T) {
	var buf bytes.Buffer
	productionLogger(&buf).WithGroup("usage").WithGroup("tokens").Info("plain")
	if line := logctxtest.Lines(t, buf.Bytes())[0]; line["usage"] != nil {
		t.Fatalf("empty group written: %v", line)
	}
}

// The standard handler conformance checks, read from the JSON output.
func TestHandlerConformsToSlog(t *testing.T) {
	var buf bytes.Buffer
	results := func(t *testing.T) map[string]any {
		lines := logctxtest.Lines(t, buf.Bytes())
		buf.Reset()
		if len(lines) != 1 {
			t.Fatalf("got %d lines", len(lines))
		}
		line := lines[0]
		delete(line, logctx.Component)
		return line
	}
	slogtest.Run(t, func(*testing.T) slog.Handler { return logctx.New(&buf, "logctx").Handler() }, results)
}

func TestEmptyRecordIdentityKeepsContextValue(t *testing.T) {
	var buf bytes.Buffer
	known := map[string]string{"execution_arn": "arn:aws:states:us-east-1:123456789012:execution:review:run",
		"github_request_id": "GH-1", "service_request_id": "svc-1", logctx.RunID: "abcdefghijklmnop"}
	var ctxArgs, recordArgs []any
	for k, v := range known {
		ctxArgs = append(ctxArgs, k, v)
		recordArgs = append(recordArgs, k, "")
	}
	productionLogger(&buf).InfoContext(logctx.With(context.Background(), ctxArgs...), "update_failed", recordArgs...)

	line := logctxtest.Lines(t, buf.Bytes())[0]
	for k, v := range known {
		if line[k] != v {
			t.Errorf("%s = %v, want %s", k, line[k], v)
		}
	}
}
