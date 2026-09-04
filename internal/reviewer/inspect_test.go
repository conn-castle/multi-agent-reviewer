package reviewer

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtraReadDirsIncludesPreparedInputRoot(t *testing.T) {
	got := extraReadDirs("/input/context/README.md")
	joined := strings.Join(got, ",")
	if !strings.Contains(joined, "/input") || !strings.Contains(joined, "/input/context") {
		t.Fatalf("dirs=%v", got)
	}
	got = extraReadDirs("/context/pr.md")
	if strings.Join(got, ",") != "/context" {
		t.Fatalf("demo dirs=%v", got)
	}
}

func TestInspectNativeFileRejectsSymlinkAndCredentials(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "native-output")
	if err := os.WriteFile(real, []byte("ok review\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectNativeFile(Codex, link); err == nil {
		t.Fatal("symlink was followed")
	}
	secret := filepath.Join(dir, "secret")
	if err := os.WriteFile(secret, []byte("token sk-ant-api03-"+strings.Repeat("A", 24)), 0o600); err != nil {
		t.Fatal(err)
	}
	inspected, err := InspectNativeFile(Codex, secret)
	if err == nil || !inspected.CredentialDetected || inspected.Body != nil || inspected.Meta.SHA256 == "" || inspected.Meta.Size != 0 {
		t.Fatalf("inspected=%+v err=%v", inspected, err)
	}
	if _, statErr := os.Stat(secret); !os.IsNotExist(statErr) {
		t.Fatal("credential body remained in the run directory")
	}
	if _, statErr := os.Lstat(link); statErr != nil {
		t.Fatal("non-regular symlink was removed")
	}
	if _, statErr := os.Stat(real); statErr != nil {
		t.Fatal("symlink target was removed")
	}
}

func TestInspectNativeFileRemovesOversizedRegularOutput(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "native-output")
	if err := os.WriteFile(path, bytes.Repeat([]byte("a"), OutputLimitBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectNativeFile(Codex, path); Classify(err) != InvalidOutput {
		t.Fatalf("err=%v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("oversized body remained in the run directory")
	}
}
