package reviewpr

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

// captureLogs installs the production JSON handler into a buffer.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&buf, "reviewpr"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}

func logRecord(t *testing.T, buf *bytes.Buffer, msg string) map[string]any {
	t.Helper()
	for _, line := range bytes.Split(buf.Bytes(), []byte("\n")) {
		var record map[string]any
		if json.Unmarshal(line, &record) == nil && record["msg"] == msg {
			return record
		}
	}
	t.Fatalf("no %s record in %s", msg, buf.String())
	return nil
}
