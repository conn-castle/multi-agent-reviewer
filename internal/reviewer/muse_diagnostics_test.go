package reviewer

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const fixtureMuseTrace = "cli-12345678-1234-1234-1234-123456789abc.log"

func museTracePath(home string) string {
	return filepath.Join(home, ".local", "share", "muse", "local-tracing", "bootstrap", fixtureMuseTrace)
}
func traceEvidence(t *testing.T, dir string) (EvidenceIndex, string) {
	t.Helper()
	index := readEvidenceIndex(t, dir)
	var text strings.Builder
	for _, chunk := range index.Chunks {
		if strings.HasPrefix(chunk.Stream, "muse-trace-") {
			b, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
			if err != nil {
				t.Fatal(err)
			}
			if !SafeDiagnostic(b) {
				t.Fatal("unsafe trace")
			}
			text.Write(b)
		}
	}
	return index, text.String()
}

// Exercise the real producer and offline consumer together: an independently
// constructed index fixture would not catch drift in the emitted stream names.
func TestMuseEvidenceInspectorCompatibility(t *testing.T) {
	home, run := t.TempDir(), t.TempDir()
	trace := museTracePath(home)
	if err := os.MkdirAll(filepath.Dir(trace), 0700); err != nil {
		t.Fatal(err)
	}
	const privateTrace = "private workflow lifecycle fixture\n"
	if err := os.WriteFile(trace, []byte(privateTrace), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(run, "providers", "muse", "review", "abcdefghijklmnop", "evidence", "native")
	result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{
		Path: "/bin/true", DiagnosticSources: []DiagnosticSource{museDiagnostic(home)},
		Evidence: &EvidenceConfig{Directory: dir, Prefix: "native", Provider: Muse},
	})
	result.Zero()
	if err != nil {
		t.Fatal(err)
	}
	index, retained := traceEvidence(t, dir)
	if !index.Complete || retained != privateTrace {
		t.Fatal("native producer did not retain the trace")
	}
	if err := os.WriteFile(filepath.Join(run, "run-manifest.json"), []byte(`{"run_id":"abcdefghijklmnop","head_commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`), 0600); err != nil {
		t.Fatal(err)
	}
	output, err := exec.Command("node", filepath.Join("..", "..", "scripts", "review-diagnostics.mjs"), run).CombinedOutput()
	if err != nil {
		t.Fatalf("offline inspector rejected native evidence: %v\n%s", err, output)
	}
	var report struct {
		Gaps     []json.RawMessage `json:"gaps"`
		Captures []struct {
			Integrity string `json:"integrity"`
		} `json:"captures"`
	}
	if err := json.Unmarshal(output, &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Gaps) != 0 || len(report.Captures) != 1 || report.Captures[0].Integrity != "verified" || strings.Contains(string(output), strings.TrimSpace(privateTrace)) {
		t.Fatalf("evidence was not privately verified: %s", output)
	}
}

// A silent native process must leave its already-emitted workflow lifecycle
// evidence in private chunks while running, and retain it after cancellation.
func TestDiagnosticRetainedBeforeDeadlineAndAfterCancellation(t *testing.T) {
	for _, mode := range []string{"fixed", "rotating"} {
		t.Run(mode, func(t *testing.T) {
			home, dir := t.TempDir(), t.TempDir()
			path := museTracePath(home)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			source := museDiagnostic(home)
			if mode == "fixed" {
				source = fixedDiagnostic(path)
				source.Stream = "muse-trace-1"
			}
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				result, err := (NativeRunner{}).Run(ctx, ProcessSpec{Path: "/bin/sh", Args: []string{"-c", `printf 'workflow.child.lifecycle state=started secret-fixture-value\n' > "$1"; sleep 30`, "sh", path}, DiagnosticSources: []DiagnosticSource{source}, Evidence: &EvidenceConfig{Directory: dir, Prefix: "native", Provider: Muse, Secrets: []string{"secret-fixture-value"}}})
				result.Zero()
				done <- err
			}()
			deadline := time.NewTimer(10 * time.Second)
			defer deadline.Stop()
			poll := time.NewTicker(50 * time.Millisecond)
			defer poll.Stop()
			found := false
			for !found {
				select {
				case err := <-done:
					t.Fatalf("process exited before retained evidence: %v", err)
				case <-deadline.C:
					t.Fatal("no trace retained while process was silent")
				case <-poll.C:
					entries, err := os.ReadDir(dir)
					if err != nil {
						t.Fatal(err)
					}
					for _, entry := range entries {
						if strings.Contains(entry.Name(), "muse-trace-") {
							b, err := os.ReadFile(filepath.Join(dir, entry.Name()))
							if err != nil {
								t.Fatal(err)
							}
							if strings.Contains(string(b), "workflow.child.lifecycle") {
								found = true
							}
						}
					}
				}
			}
			cancel()
			if err := <-done; Classify(err) != Cancelled {
				t.Fatalf("native cancellation changed: %v", err)
			}
			index, text := traceEvidence(t, dir)
			if !index.Complete || !strings.Contains(text, "state=started [REDACTED]") || strings.Contains(text, "secret-fixture-value") {
				t.Fatalf("lost/unsafe trace: %+v %q", index, text)
			}
		})
	}
}

func TestMuseTraceDeclaredSelectionAndBounds(t *testing.T) {
	for _, name := range []string{"missing", "file count", "byte limit", "unrelated files"} {
		t.Run(name, func(t *testing.T) {
			home, dir := t.TempDir(), t.TempDir()
			path := museTracePath(home)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(os.MkdirAll(filepath.Dir(path), 0700))
			switch name {
			case "file count":
				for i := 0; i <= diagnosticFileLimit; i++ {
					p := filepath.Join(filepath.Dir(path), "cli-12345678-1234-1234-1234-"+fmt.Sprintf("%012x", i)+".log")
					must(os.WriteFile(p, []byte("trace\n"), 0600))
				}
			case "byte limit":
				// Two sparse files exceed the shared byte bound without
				// making a limit regression spend minutes redacting content.
				// Oversized-record gaps are expected too; assert the byte gap
				// separately so that record limits cannot falsely cover it.
				for _, p := range []string{path, filepath.Join(filepath.Dir(path), "cli-12345678-1234-1234-1234-123456789abd.log")} {
					must(os.WriteFile(p, []byte("trace\n"), 0600))
					must(os.Truncate(p, diagnosticByteLimit/2+1))
				}
			case "unrelated files":
				must(os.WriteFile(filepath.Join(filepath.Dir(path), "auth.json"), []byte("OUTSIDE_CONTENT\n"), 0600))
				must(os.WriteFile(path, []byte("trace\n"), 0600))
			}
			result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{Path: "/bin/true", DiagnosticSources: []DiagnosticSource{museDiagnostic(home)}, Evidence: &EvidenceConfig{Directory: dir, Prefix: "native", Provider: Muse}})
			result.Zero()
			if err != nil {
				t.Fatalf("diagnostic failure changed native outcome: %v", err)
			}
			index, text := traceEvidence(t, dir)
			complete := name == "unrelated files"
			if index.Complete != complete || (!complete && index.Gap == "") || strings.Contains(text, "OUTSIDE_CONTENT") || len(text) > diagnosticByteLimit {
				t.Fatalf("capture policy: complete=%v gap=%q bytes=%d", index.Complete, index.Gap, len(text))
			}

			if name == "byte limit" {
				found := false
				for _, gap := range index.Gaps {
					if gap.Reason == "native diagnostic cumulative byte limit exceeded" {
						found = true
					}
				}
				if !found {
					t.Fatal("oversized records masked a missing cumulative byte bound")
				}
			}

		})
	}
}
