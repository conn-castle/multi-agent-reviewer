package reviewer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestMuseQuotaDiagnosticsAgreeAcrossPublicPaths(t *testing.T) {
	for _, tc := range []struct{ notice, message string }{
		{"API error 429: Subscription quota exhausted. (rate_limit_error)", "Muse subscription quota was exhausted"},
		{"API error 429: Subscription quota exhausted. Your usage window resets at 2026-10-14T00:00:00Z. (rate_limit_error)", "Muse subscription quota was exhausted; vendor reports usage window resets at 2026-10-14T00:00:00Z"},
	} {
		class, message, recognized := ClassifyTerminalDiagnostic(Muse, []byte(tc.notice+"\r\n"))
		if !recognized || class != UsageLimit || message != tc.message {
			t.Fatalf("dispatch quota diagnostic differs: %s %q", class, message)
		}
		assertFailure := func(err error) {
			t.Helper()
			var failed *Error
			if !errors.As(err, &failed) || failed.Provider != Muse || failed.Classification != UsageLimit || failed.Message != tc.message {
				t.Fatalf("native quota diagnostic differs: %v", err)
			}
		}
		assertFailure(ClassifyNativeFailure(Muse, "exec", ProcessResult{ExitCode: 1, Stderr: []byte("run ended with Failed: " + tc.notice + "\r\n")}, nil))
		terminal, err := json.Marshal(map[string]any{"schema_version": 1, "payload_type": "run.terminal.failed", "payload": map[string]any{
			"run_stream": map[string]string{"id": "main"}, "terminal": "failed", "reason": tc.notice,
		}})
		if err != nil {
			t.Fatal(err)
		}
		req, root := testRequest(t)
		runner := &captureRunner{stdout: []byte(museEvent("run.lifecycle.started", "main", "", "") + string(terminal) + "\n")}
		adapter := testAdapter(t, Muse, Config{Binary: "/bin/true", AuthSource: filepath.Join(root, "auth"), Runtime: filepath.Join(root, "runtime"), Runner: runner})
		assertFailure(adapter.Review(context.Background(), req))
		if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
			t.Fatal("quota-failed native review retained publishable output", err)
		}
	}
}

func TestMuseExpiredLoginReturnsReconnectGuidance(t *testing.T) {
	for _, diagnostic := range []string{
		"Your saved login is no longer valid.",
		"Your saved login is no longer valid. Please login again.",
	} {
		err := ClassifyNativeFailure(Muse, "exec", ProcessResult{ExitCode: 1, Stderr: []byte(diagnostic)}, nil)
		var failure *Error
		if !errors.As(err, &failure) || failure.Classification != AuthenticationRequired || failure.Message != "Muse browser sign-in has expired; reconnect Muse in Connections" || failure.Reason != "native_authentication_required" {
			t.Fatalf("diagnostic %q: got %v", diagnostic, err)
		}
	}
	// Review prose and another provider's generic login notice cannot establish
	// that the Muse browser account has expired.
	err := ClassifyNativeFailure(Muse, "exec", ProcessResult{ExitCode: 1, Stdout: []byte("Your saved login is no longer valid. Please login again.")}, nil)
	if Classify(err) != NativeFailed {
		t.Fatalf("review prose treated as authentication failure: %v", err)
	}
	err = ClassifyNativeFailure(Grok, "exec", ProcessResult{ExitCode: 1, Stderr: []byte("Your saved login is no longer valid. Please login again.")}, nil)
	var failure *Error
	if !errors.As(err, &failure) || failure.Message != "sign-in is required; connect or reconnect this provider in Connections" {
		t.Fatalf("other provider got Muse guidance: %v", err)
	}
}

func TestNativeAntigravityQuotaRequiresStructuredIndividualLimit(t *testing.T) {
	const notice = "Model request failed: Individual quota reached. Resets in 75h0m2s; private@example.test"
	valid := antigravityQuotaDiagnostic("RESOURCE_EXHAUSTED", 429, "http", notice)
	for _, tc := range []struct {
		name, provider, stderr, stdout, want string
	}{
		{"structured quota", Antigravity, valid, "", "subscription usage limit was reached; vendor reports reset in 75h0m2s"},
		{"without reset", Antigravity, antigravityQuotaDiagnostic("RESOURCE_EXHAUSTED", 429, "http", "Individual quota reached. private@example.test"), "", "subscription usage limit was reached"},
		{"invalid reset", Antigravity, antigravityQuotaDiagnostic("RESOURCE_EXHAUSTED", 429, "http", "Individual quota reached. Resets in private@example.test"), "", "subscription usage limit was reached"},
		{"service capacity", Antigravity, antigravityQuotaDiagnostic("RESOURCE_EXHAUSTED", 429, "http", "model capacity exhausted"), "", ""},
		{"project quota", Antigravity, antigravityQuotaDiagnostic("RESOURCE_EXHAUSTED", 429, "http", "quota for project private-project exceeded"), "", ""},
		{"wrong status", Antigravity, antigravityQuotaDiagnostic("UNAVAILABLE", 429, "http", notice), "", ""},
		{"wrong code", Antigravity, antigravityQuotaDiagnostic("RESOURCE_EXHAUSTED", 503, "http", notice), "", ""},
		{"wrong code kind", Antigravity, antigravityQuotaDiagnostic("RESOURCE_EXHAUSTED", 429, "grpc", notice), "", ""},
		{"unframed notice", Antigravity, notice, "", ""},
		{"malformed diagnostic", Antigravity, `AGY_ERROR: {"status":"RESOURCE_EXHAUSTED","short_error":"Individual quota reached."`, "", ""},
		{"review prose", Antigravity, "", valid, ""},
		{"different provider", Codex, valid, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ClassifyNativeFailure(tc.provider, "print", ProcessResult{ExitCode: 3, Stderr: []byte(tc.stderr), Stdout: []byte(tc.stdout)}, nil)
			var failed *Error
			if !errors.As(err, &failed) {
				t.Fatalf("expected terminal native error: %v", err)
			}
			if tc.want != "" {
				if failed.Classification != UsageLimit || failed.Reason != "native_usage_limit" || failed.Message != tc.want {
					t.Fatalf("individual quota not classified: %v", err)
				}
			} else if failed.Classification != NativeFailed {
				t.Fatalf("unproven quota promoted to usage limit: %v", err)
			}
			if failed.ExitCode == nil || *failed.ExitCode != 3 {
				t.Fatal("native exit code lost")
			}
		})
	}
}

func TestInvocationRuntimeProjectsCredentialsNotAuthSource(t *testing.T) {
	root := t.TempDir()
	auth := filepath.Join(root, "durable-auth")
	runtime := filepath.Join(root, "runtime")
	if err := os.MkdirAll(auth, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(auth, "auth.json"), []byte("durable"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{AuthSource: auth, Runtime: runtime}
	home, authHome, work, _, err := cfg.InvocationRuntime(Codex)
	if err != nil {
		t.Fatal(err)
	}
	if authHome == auth {
		t.Fatal("native auth home pointed at the durable store")
	}
	body, err := os.ReadFile(filepath.Join(authHome, "auth.json"))
	if err != nil || string(body) != "durable" {
		t.Fatalf("projected auth.json=%q err=%v", body, err)
	}
	if home == "" || work == "" {
		t.Fatal("task-local home/work were not created")
	}
}

func TestMissingAuthSourceDoesNotCreateProjection(t *testing.T) {
	root := t.TempDir()
	cfg := Config{Runtime: filepath.Join(root, "runtime")}
	_, _, _, _, err := cfg.InvocationRuntime(Codex)
	if Classify(err) != AuthenticationRequired {
		t.Fatalf("missing durable auth source class=%s err=%v", Classify(err), err)
	}
	if entries, _ := os.ReadDir(filepath.Join(root, "runtime")); len(entries) != 0 {
		t.Fatalf("ephemeral projection was created: %v", entries)
	}
}
