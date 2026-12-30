package cloudstage

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/authhandoff"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// nativeExitCases are login processes that end unsuccessfully: a nonzero
// exit and a crash. Each must keep its exit code or signal so the operator
// can tell it apart from a rejected or expired approval.
var nativeExitCases = []struct {
	name     string
	script   string
	exitCode int
	signal   string
}{
	{name: "nonzero exit", script: "exit 7", exitCode: 7},
	{name: "crash", script: "kill -SEGV $$", signal: "segmentation fault"},
}

func writeLoginScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "login")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func exitHandoff(t *testing.T, provider string) *authhandoff.Handoff {
	t.Helper()
	h, err := authhandoff.New(&authSSM{values: map[string]string{}}, authhandoff.Binding{
		Provider: provider, AttemptID: "exitattempt00001", HandoffID: "0123456789abcdef0123456789abcdef",
		CheckpointParameter: "/auth/checkpoint", ResponseParameter: "/auth/response",
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// assertNativeExit checks the returned classified error, the native_exited
// progress record, and the ERROR task_finished record built from it.
func assertNativeExit(t *testing.T, records *bytes.Buffer, provider string, err error, exitCode int, signal, message string) {
	t.Helper()
	var classified *reviewer.Error
	if !errors.As(err, &classified) || classified.Classification != reviewer.AuthenticationRequired || classified.Phase != "auth" || classified.Message != message {
		t.Fatalf("err=%#v", err)
	}
	if signal != "" {
		if classified.Signal != signal || classified.ExitCode != nil {
			t.Fatalf("exit_code=%v signal=%q", classified.ExitCode, classified.Signal)
		}
	} else if classified.ExitCode == nil || *classified.ExitCode != exitCode || classified.Signal != "" {
		t.Fatalf("exit_code=%v signal=%q", classified.ExitCode, classified.Signal)
	}
	exited := authEvent(logctxtest.Lines(t, records.Bytes()), "native_exited")
	if exited == nil || exited["level"] != "DEBUG" || exited["provider"] != provider {
		t.Fatalf("native_exited=%v", exited)
	}
	if signal != "" && exited["signal"] != signal {
		t.Fatalf("native_exited=%v", exited)
	}
	if signal == "" && exited["exit_code"] != float64(exitCode) {
		t.Fatalf("native_exited=%v", exited)
	}
	out, _ := finishAuthTask(context.Background(), AuthRequest{Provider: provider, AttemptID: "exitattempt00001"}, time.Now(), Outcome{}, err)
	finished := authEvent(logctxtest.Lines(t, records.Bytes()), "task_finished")
	if finished == nil || finished["level"] != "ERROR" || finished["classification"] != "authentication_required" || finished["message"] != message {
		t.Fatalf("task_finished=%v", finished)
	}
	if signal != "" && (finished["signal"] != signal || out.Signal != signal) {
		t.Fatalf("task_finished=%v outcome=%+v", finished, out)
	}
	if signal == "" && (finished["exit_code"] != float64(exitCode) || out.ExitCode == nil || *out.ExitCode != exitCode) {
		t.Fatalf("task_finished=%v outcome=%+v", finished, out)
	}
}

func TestDeviceLoginExitKeepsExitCodeOrSignal(t *testing.T) {
	t.Setenv("MAR_LOG_LEVEL", "DEBUG")
	for _, provider := range []string{reviewer.Codex, reviewer.Grok} {
		for _, tc := range nativeExitCases {
			t.Run(provider+" "+tc.name, func(t *testing.T) {
				records := logctxtest.Capture(t, "cloudstage")
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				err := runDeviceAuth(ctx, provider, writeLoginScript(t, tc.script), nil, []string{"PATH=/usr/bin:/bin"}, t.TempDir(), nil, exitHandoff(t, provider))
				assertNativeExit(t, records, provider, err, tc.exitCode, tc.signal, "the provider's sign-in did not complete; start the connection again")
			})
		}
	}
}

func TestAntigravityLoginExitKeepsExitCodeOrSignal(t *testing.T) {
	t.Setenv("MAR_LOG_LEVEL", "DEBUG")
	for _, tc := range nativeExitCases {
		t.Run(tc.name, func(t *testing.T) {
			records := logctxtest.Capture(t, "cloudstage")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			root := t.TempDir()
			err := runAntigravityAuthProcess(ctx, writeLoginScript(t, tc.script), []string{"PATH=/usr/bin:/bin", "TERM=xterm-256color"}, exitHandoff(t, reviewer.Antigravity), nil, root, root)
			assertNativeExit(t, records, reviewer.Antigravity, err, tc.exitCode, tc.signal, "Antigravity sign-in did not complete; start the connection again")
		})
	}
}

func TestClaudeLoginExitKeepsExitCodeOrSignal(t *testing.T) {
	t.Setenv("MAR_LOG_LEVEL", "DEBUG")
	for _, tc := range nativeExitCases {
		t.Run(tc.name, func(t *testing.T) {
			records := logctxtest.Capture(t, "cloudstage")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			root := t.TempDir()
			err := runClaudeAuth(ctx, writeLoginScript(t, tc.script), []string{"PATH=/usr/bin:/bin"}, root, nil, exitHandoff(t, reviewer.Claude), func(context.Context, string) error {
				t.Fatal("a failed sign-in saved a token")
				return nil
			})
			assertNativeExit(t, records, reviewer.Claude, err, tc.exitCode, tc.signal, "Claude sign-in did not complete; reconnect to retry")
		})
	}
}

// A sign-in that exits cleanly before any code was submitted is its own
// failure, distinct from a crash or a rejected code.
func TestClaudeLoginCleanExitBeforeSubmissionIsNamed(t *testing.T) {
	t.Setenv("MAR_LOG_LEVEL", "DEBUG")
	records := logctxtest.Capture(t, "cloudstage")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	root := t.TempDir()
	err := runClaudeAuth(ctx, writeLoginScript(t, "exit 0"), []string{"PATH=/usr/bin:/bin"}, root, nil, exitHandoff(t, reviewer.Claude), func(context.Context, string) error {
		t.Fatal("an unsubmitted sign-in saved a token")
		return nil
	})
	var classified *reviewer.Error
	if !errors.As(err, &classified) || classified.Classification != reviewer.AuthenticationRequired || classified.Message != "Claude sign-in ended before a code was submitted; reconnect to retry" || classified.ExitCode != nil {
		t.Fatalf("err=%#v", err)
	}
	if exited := authEvent(logctxtest.Lines(t, records.Bytes()), "native_exited"); exited == nil || exited["exit_code"] != float64(0) {
		t.Fatalf("native_exited=%v", exited)
	}
}
