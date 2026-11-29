package main

import (
	"bytes"
	"errors"
	"os/exec"
	"strings"
	"testing"
)

// runBinary runs the built reviewer with env and returns stdout, the parsed
// stderr records (every stderr line must be JSON) and the exit code.
func runBinary(t *testing.T, bin string, env []string, args ...string) (string, []map[string]any, int) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = t.TempDir()
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	code := 0
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code = exitErr.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return stdout.String(), jsonRecords(t, stderr.Bytes()), code
}

// Command-line and in-container failures are single JSON records, never plain
// stderr text next to the records.
func TestReviewerExecutableReportsCommandErrorsAsJSON(t *testing.T) {
	bin := buildReviewer(t)
	env := []string{"PATH=" + t.TempDir(), "HOME=" + t.TempDir()}
	for name, tc := range map[string]struct {
		args   []string
		code   int
		msg    string
		reason string
	}{
		"missing command":   {code: 2, msg: "command_invalid", reason: "missing_command"},
		"unknown command":   {args: []string{"private-command-text"}, code: 2, msg: "command_invalid", reason: "unknown_command"},
		"unknown flag":      {args: []string{"review", "--private-flag-text"}, code: 2, msg: "command_invalid", reason: "flag_parse_failed"},
		"review invalid":    {args: []string{"review", "--provider", "not-a-provider"}, code: 1, msg: "review_failed"},
		"normalize invalid": {args: []string{"normalize", "--operation", "private-operation-text"}, code: 1, msg: "normalize_failed"},
	} {
		t.Run(name, func(t *testing.T) {
			stdout, records, code := runBinary(t, bin, env, tc.args...)
			if code != tc.code || stdout != "" {
				t.Fatalf("exit=%d stdout=%q", code, stdout)
			}
			if len(records) != 1 {
				t.Fatalf("records=%v", records)
			}
			record := findRecord(t, records, tc.msg)
			if record["level"] != "ERROR" || record["detail"] == "" || (tc.reason != "" && record["reason"] != tc.reason) {
				t.Fatalf("record=%v", record)
			}
			for _, r := range records {
				for _, value := range r {
					if s, ok := value.(string); ok && strings.Contains(s, "private-") {
						t.Fatalf("operator text was echoed: %v", r)
					}
				}
			}
		})
	}
	// Help is not a failure: it prints to stdout and exits 0.
	stdout, records, code := runBinary(t, bin, env, "help")
	if code != 0 || !strings.Contains(stdout, "reviewer cloud-stage") || len(records) != 0 {
		t.Fatalf("help exit=%d stdout=%q records=%v", code, stdout, records)
	}
}
