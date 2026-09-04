package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestParseDemoOptionsDistinguishesUnsetAndEmptyProviders(t *testing.T) {
	unset, err := parseDemoOptions(nil)
	if err != nil {
		t.Fatal(err)
	}
	if unset.Providers != nil {
		t.Fatalf("unset providers=%v", unset.Providers)
	}

	empty, err := parseDemoOptions([]string{"--providers", ""})
	if err != nil {
		t.Fatal(err)
	}
	if len(empty.Providers) != 1 || empty.Providers[0] != "" {
		t.Fatalf("explicit empty providers=%v", empty.Providers)
	}
}

func TestParseDemoOptionsRejectsConflictingModes(t *testing.T) {
	_, err := parseDemoOptions([]string{
		"--providers", "",
		"--short-timeout-provider", "grok",
		"--timeout", "8s",
	})
	if err == nil {
		t.Fatal("explicit provider selection was combined with short-timeout mode")
	}
}

func TestWriteStatusKeepsSafeNativeProcessMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	exitCode := 2
	writeStatus(path, &reviewer.Error{
		Provider:       reviewer.Codex,
		Classification: reviewer.NativeFailed,
		Phase:          "exec-review",
		Message:        "native process exited nonzero",
		ExitCode:       &exitCode,
		Signal:         "killed",
	})
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var status reviewStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatal(err)
	}
	if status.ExitCode == nil || *status.ExitCode != 2 || status.Signal != "killed" {
		t.Fatalf("status metadata=%+v", status)
	}
}
