package containerrun

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestReadStatusValidatesClassifications(t *testing.T) {
	dir := t.TempDir()

	if err := ReadStatusFile(dir, reviewer.Codex, false); err != nil {
		t.Fatalf("missing status returned err: %v", err)
	}

	tests := []struct {
		name      string
		content   string
		wantClass reviewer.Classification
	}{
		{
			name:      "malformed json",
			content:   "{",
			wantClass: reviewer.InvalidOutput,
		},
		{
			name:      "unknown classification",
			content:   `{"classification": "attacker_selected", "phase": "review"}`,
			wantClass: reviewer.InvalidOutput,
		},
		{
			name:      "credential_detected rejected from status file",
			content:   `{"classification": "credential_detected", "phase": "output"}`,
			wantClass: reviewer.InvalidOutput,
		},
		{
			name:      "success rejected for container failure",
			content:   `{"classification": "success", "phase": "review"}`,
			wantClass: reviewer.InvalidOutput,
		},
		{
			name:      "empty classification",
			content:   `{"classification": "", "phase": "review"}`,
			wantClass: reviewer.InvalidOutput,
		},
		{
			name:      "negative exit code",
			content:   `{"classification": "native_failed", "exit_code": -1}`,
			wantClass: reviewer.InvalidOutput,
		},
		{
			name:      "overflow exit code",
			content:   `{"classification": "native_failed", "exit_code": 256}`,
			wantClass: reviewer.InvalidOutput,
		},
		{
			name:      "valid authentication_required",
			content:   `{"classification": "authentication_required", "phase": "auth", "message": "need login"}`,
			wantClass: reviewer.AuthenticationRequired,
		},
		{
			name:      "valid native_failed with code",
			content:   `{"classification": "native_failed", "phase": "process", "exit_code": 1}`,
			wantClass: reviewer.NativeFailed,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			statusFile := filepath.Join(dir, "status.json")
			if err := os.WriteFile(statusFile, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			err := ReadStatusFile(dir, reviewer.Codex, false)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if reviewer.Classify(err) != tc.wantClass {
				t.Fatalf("got classification %s, want %s (err: %v)", reviewer.Classify(err), tc.wantClass, err)
			}
		})
	}

	t.Run("symlink status file", func(t *testing.T) {
		target := filepath.Join(dir, "target-status.json")
		if err := os.WriteFile(target, []byte(`{"classification": "native_failed"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		statusFile := filepath.Join(dir, "status.json")
		_ = os.Remove(statusFile)
		if err := os.Symlink(target, statusFile); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(statusFile)
		err := ReadStatusFile(dir, reviewer.Codex, false)
		if err == nil || reviewer.Classify(err) != reviewer.InvalidOutput {
			t.Fatalf("expected InvalidOutput for symlink status, got: %v", err)
		}
	})

	t.Run("oversized status file", func(t *testing.T) {
		statusFile := filepath.Join(dir, "status.json")
		_ = os.Remove(statusFile)
		bigData := append([]byte(`{"classification":"native_failed","message":"`), bytes.Repeat([]byte("a"), MaxStatusBytes+10)...)
		bigData = append(bigData, []byte(`"}`)...)
		if err := os.WriteFile(statusFile, bigData, 0o600); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(statusFile)
		err := ReadStatusFile(dir, reviewer.Codex, false)
		if err == nil || reviewer.Classify(err) != reviewer.InvalidOutput {
			t.Fatalf("expected InvalidOutput for oversized status, got: %v", err)
		}
	})
}

func TestReadStatusFileAcceptsSuccessOnlyForZeroExit(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "status.json"), []byte(`{"classification":"success","phase":"review"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ReadStatusFile(dir, reviewer.Codex, true); err != nil {
		t.Fatalf("success status after a zero exit: %v", err)
	}
	if err := ReadStatusFile(dir, reviewer.Codex, false); reviewer.Classify(err) != reviewer.InvalidOutput {
		t.Fatalf("success status after a failed container: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "status.json"), []byte(`{"classification":"bogus"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ReadStatusFile(dir, reviewer.Codex, true); reviewer.Classify(err) != reviewer.InvalidOutput {
		t.Fatalf("unrecognized classification after a zero exit: %v", err)
	}
}
