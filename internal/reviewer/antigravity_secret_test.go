package reviewer

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestAntigravitySecretOwnershipForNativeChild(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("ownership handoff requires root")
	}
	root := t.TempDir()
	src := filepath.Join(root, "secret")
	if err := os.WriteFile(src, []byte("synthetic-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTIGRAVITY_SECRET_FILE", src)
	dest := filepath.Join(root, "auth")
	if err := os.MkdirAll(filepath.Join(dest, "antigravity-cli"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := installAntigravitySecret(dest, &syscall.Credential{Uid: 65532, Gid: 65532}); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{dest, filepath.Join(dest, "antigravity-cli")} {
		info, err := os.Stat(filepath.Join(dir, antigravityOAuthTokenName))
		if err != nil {
			t.Fatal(err)
		}
		stat := info.Sys().(*syscall.Stat_t)
		if stat.Uid != 65532 || stat.Gid != 65532 || info.Mode().Perm() != 0o600 {
			t.Fatal("native child cannot privately read projected token")
		}
	}
	info, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	if info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm() != 0o600 {
		t.Fatal("original token was modified")
	}
}
