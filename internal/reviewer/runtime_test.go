package reviewer

import (
	"os"
	"path/filepath"
	"testing"
)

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
	home, authHome, work, _, err := cfg.InvocationRuntimePersist(Codex)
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
	_, _, _, _, err := cfg.InvocationRuntimePersist(Codex)
	if Classify(err) != AuthenticationRequired {
		t.Fatalf("missing durable auth source class=%s err=%v", Classify(err), err)
	}
	if entries, _ := os.ReadDir(filepath.Join(root, "runtime")); len(entries) != 0 {
		t.Fatalf("ephemeral projection was created: %v", entries)
	}
}
