package reviewer

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestMuseExpiredLoginReturnsReconnectGuidance(t *testing.T) {
	for _, diagnostic := range []string{
		"Your saved login is no longer valid.",
		"Your saved login is no longer valid. Please login again.",
	} {
		err := ClassifyNativeFailure(Muse, "exec", ProcessResult{ExitCode: 1, Stderr: []byte(diagnostic)}, nil)
		var failure *Error
		if !errors.As(err, &failure) || failure.Classification != AuthenticationRequired || failure.Message != "Muse browser sign-in has expired; reconnect Muse" || failure.Reason != "native_authentication_required" {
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
	if !errors.As(err, &failure) || failure.Message != "subscription authentication is required" {
		t.Fatalf("other provider got Muse guidance: %v", err)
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
