package reviewer

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCopyDirOmitsSymlinksOutsideSource(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "auth")
	dst := filepath.Join(root, "runtime")
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(src, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(src, "inside")
	if err := os.WriteFile(inside, []byte("auth state"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("inside", filepath.Join(src, "inside-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "outside"), filepath.Join(src, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(src, "absolute-escape")); err != nil {
		t.Fatal(err)
	}

	if err := copyDir(src, dst); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dst, "escape")); !os.IsNotExist(err) {
		t.Fatalf("escaping symlink was copied: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dst, "absolute-escape")); !os.IsNotExist(err) {
		t.Fatalf("absolute escaping symlink was copied: %v", err)
	}
	linked, err := os.ReadFile(filepath.Join(dst, "inside-link"))
	if err != nil || string(linked) != "auth state" {
		t.Fatalf("internal auth symlink was not preserved: body=%q err=%v", linked, err)
	}
}

func TestCopyDirKeepsEntriesWhenSourceParentsAreSymlinks(t *testing.T) {
	root := t.TempDir()
	realRoot := filepath.Join(root, "real")
	alias := filepath.Join(root, "alias")
	if err := os.MkdirAll(filepath.Join(realRoot, "auth"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realRoot, alias); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(alias, "auth")
	if err := os.WriteFile(filepath.Join(src, "inside"), []byte("auth state"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("inside", filepath.Join(src, "inside-link")); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(root, "runtime")
	if err := copyDir(src, dst); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(dst, "inside"))
	if err != nil || string(body) != "auth state" {
		t.Fatalf("projected file missing: body=%q err=%v", body, err)
	}
	linked, err := os.ReadFile(filepath.Join(dst, "inside-link"))
	if err != nil || string(linked) != "auth state" {
		t.Fatalf("internal symlink dropped through aliased source: body=%q err=%v", linked, err)
	}
}

func TestDurableAuthUsesAuthSourceDirectly(t *testing.T) {
	root := t.TempDir()
	auth := filepath.Join(root, "consumed-auth")
	runtime := filepath.Join(root, "runtime")
	if err := os.MkdirAll(auth, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(auth, "auth.json")
	if err := os.WriteFile(marker, []byte("durable"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{AuthSource: auth, Runtime: runtime, DurableAuth: true}
	home, authHome, work, err := cfg.InvocationRuntime(Codex)
	if err != nil {
		t.Fatal(err)
	}
	if authHome != auth {
		t.Fatalf("durable auth home=%s want=%s", authHome, auth)
	}
	if _, err := os.Stat(filepath.Join(runtime, "auth")); !os.IsNotExist(err) {
		t.Fatal("durable auth copied into an ephemeral runtime tree")
	}
	if err := os.WriteFile(filepath.Join(authHome, "refreshed"), []byte("token"), 0o600); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(auth, "refreshed"))
	if err != nil || string(body) != "token" {
		t.Fatalf("refresh did not persist: %q %v", body, err)
	}
	if home == "" || work == "" {
		t.Fatal("task-local home/work were not created")
	}
}

func TestDurableAuthDoesNotFallBackToProjection(t *testing.T) {
	root := t.TempDir()
	cfg := Config{Runtime: filepath.Join(root, "runtime"), DurableAuth: true}
	_, _, _, err := cfg.InvocationRuntime(Codex)
	if Classify(err) != AuthenticationRequired {
		t.Fatalf("missing durable auth source class=%s err=%v", Classify(err), err)
	}
	if entries, _ := os.ReadDir(filepath.Join(root, "runtime")); len(entries) != 0 {
		t.Fatalf("ephemeral projection was created: %v", entries)
	}
}
