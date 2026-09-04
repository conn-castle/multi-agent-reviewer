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
