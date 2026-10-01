package reviewer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func museEvent(typ, run, terminal, text string) string {
	data, _ := json.Marshal(map[string]any{"schema_version": 1, "payload_type": typ,
		"payload": map[string]any{"run_stream": map[string]string{"id": run}, "terminal": terminal, "text": text}})
	return string(data) + "\n"
}

func TestMuseReviewAcceptsOnlyItsCompletedNativeResult(t *testing.T) {
	const body = "## Native review\n\nKeep `value` and café intact.\n"
	started := museEvent("run.lifecycle.started", "main", "", "")
	completed := museEvent("run.terminal.completed", "main", "completed", body)
	for _, tc := range []struct {
		name, stream string
		want         Classification
	}{
		{"completed", started + museEvent("run.output.delta", "main", "", "earlier commentary") + completed, Success},
		{"child result ignored", started + museEvent("run.terminal.completed", "child", "completed", "child commentary") + completed, Success},
		{"missing terminal", started + museEvent("run.output.delta", "main", "", body), InvalidOutput},
		{"child cannot complete parent", started + museEvent("run.terminal.completed", "child", "completed", body), InvalidOutput},
		{"native failure", started + museEvent("run.terminal.failed", "main", "failed", body), NativeFailed},
		{"duplicate result", started + completed + completed, InvalidOutput},
		{"malformed stream", started + "broken\n" + completed, InvalidOutput},
		{"empty result", started + museEvent("run.terminal.completed", "main", "completed", ""), InvalidOutput},
		{"credential result", started + museEvent("run.terminal.completed", "main", "completed", "sk-ant-api03-"+strings.Repeat("A", 24)), CredentialDetected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, root := testRequest(t)
			runner := &captureRunner{stdout: []byte(tc.stream)}
			adapter := testAdapter(t, Muse, Config{Binary: "/bin/true", AuthSource: filepath.Join(root, "auth"), Runtime: filepath.Join(root, "runtime"), Runner: runner})
			err := adapter.Review(context.Background(), req)
			if Classify(err) != tc.want {
				t.Fatalf("classification=%s err=%v", Classify(err), err)
			}
			output, readErr := os.ReadFile(req.OutputPath)
			if tc.want == Success {
				if readErr != nil || string(output) != body {
					t.Fatalf("native prose changed: %q, %v", output, readErr)
				}
			} else if !os.IsNotExist(readErr) {
				t.Fatalf("failed review published output: %v", readErr)
			}
		})
	}
}

func TestMuseRequiresBrowserCredentialsBeforeLaunching(t *testing.T) {
	req, root := testRequest(t)
	runner := &captureRunner{}
	adapter := testAdapter(t, Muse, Config{Binary: "/bin/true", AuthSource: filepath.Join(root, "auth"), Runtime: filepath.Join(root, "runtime"), Runner: runner})
	if err := os.WriteFile(filepath.Join(root, "auth", "auth.json"), []byte(`{"schema_version":1,"providers":{"meta":{"api_key":"synthetic-key"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := adapter.Review(context.Background(), req); Classify(err) != AuthenticationRequired || runner.spec.Path != "" {
		t.Fatalf("API-key billing was allowed: %v", err)
	}
}
