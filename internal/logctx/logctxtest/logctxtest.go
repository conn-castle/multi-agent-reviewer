// Package logctxtest checks the JSON log stream at a test boundary.
package logctxtest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

// Capture installs a DEBUG process logger until test cleanup. Use only in
// serial tests and read the buffer after logging has finished.
func Capture(t *testing.T, component string, attrs ...any) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	t.Setenv("MAR_LOG_LEVEL", "DEBUG")
	logctx.Start(&logs, component, attrs...)
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

// Records returns all records with the given message.
func Records(t *testing.T, raw []byte, msg string) []map[string]any {
	t.Helper()
	if len(raw) == 0 {
		return nil
	}
	return slices.DeleteFunc(Lines(t, raw), func(line map[string]any) bool { return line["msg"] != msg })
}

// OnlyRecord requires exactly one record with the given message.
func OnlyRecord(t *testing.T, raw []byte, msg string) map[string]any {
	t.Helper()
	records := Records(t, raw, msg)
	if len(records) != 1 {
		t.Fatalf("want one %q record, got %d. Captured logs:\n%s", msg, len(records), raw)
	}
	return records[0]
}

func Lines(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	if len(raw) == 0 {
		t.Fatal("expected log records, got an empty stream")
	}
	var records []map[string]any
	for _, line := range bytes.Split(bytes.TrimSuffix(raw, []byte("\n")), []byte("\n")) {
		d := json.NewDecoder(bytes.NewReader(line))
		value, err := readValue(d)
		if err != nil {
			t.Fatalf("invalid log line %q: %v", line, err)
		}
		record, ok := value.(map[string]any)
		if !ok {
			t.Fatalf("expected a JSON object, got %q", line)
		}
		if _, err := d.Token(); err != io.EOF {
			t.Fatalf("expected one JSON object, got %q", line)
		}
		records = append(records, record)
	}
	return records
}

func readValue(d *json.Decoder) (any, error) {
	token, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		record := make(map[string]any)
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return nil, err
			}
			name := key.(string)
			if _, ok := record[name]; ok {
				return nil, fmt.Errorf("duplicate key %q", name)
			}
			record[name], err = readValue(d)
			if err != nil {
				return nil, err
			}
		}
		_, err = d.Token()
		return record, err
	case json.Delim('['):
		var values []any
		for d.More() {
			value, err := readValue(d)
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
		_, err = d.Token()
		return values, err
	default:
		return token, nil
	}
}

func RequireCommon(t *testing.T, lines []map[string]any, component string) {
	t.Helper()
	if len(lines) == 0 {
		t.Fatal("expected at least one log record")
	}
	for _, line := range lines {
		stamp, _ := line["time"].(string)
		parsed, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil || parsed.Location() != time.UTC {
			t.Errorf("time is not RFC 3339 UTC: %v", line)
		}
		level, _ := line["level"].(string)
		message, _ := line["msg"].(string)
		if level == "" || message == "" || line["component"] != component {
			t.Errorf("expected level, msg and component %q: %v", component, line)
		}
	}
}

// Invoke marshals the event as the Lambda runtime does before calling handler.
func Invoke(t *testing.T, ctx context.Context, handler lambda.Handler, event any) ([]byte, error) {
	t.Helper()
	raw, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	return handler.Invoke(ctx, raw)
}

// Without removes the named records while retaining raw byte lengths for
// assertions about the records that remain.
func Without(t *testing.T, raw []byte, messages ...string) []byte {
	t.Helper()
	var filtered []byte
	for _, line := range bytes.SplitAfter(raw, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var envelope struct {
			Message string `json:"msg"`
		}
		if err := json.Unmarshal(line, &envelope); err != nil {
			t.Fatalf("invalid log line %q: %v", line, err)
		}
		if !slices.Contains(messages, envelope.Message) {
			filtered = append(filtered, line...)
		}
	}
	return filtered
}
