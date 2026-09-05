package cloudstage

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func restoreWritable(t *testing.T, root string) {
	t.Helper()
	t.Cleanup(func() {
		_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			_ = os.Chmod(path, 0o700)
			return nil
		})
	})
}

func TestHandOffReadableTreeRejectsEscapingSymlink(t *testing.T) {
	root := t.TempDir()
	tree := filepath.Join(root, "checkout")
	restoreWritable(t, root)
	if err := os.MkdirAll(tree, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "secret")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(tree, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := HandOffReadableTree(tree); err == nil {
		t.Fatal("escaping symlink was accepted")
	}
}

func TestHandOffReadableTreeMakesNestedInputsReadOnly(t *testing.T) {
	root := t.TempDir()
	tree := filepath.Join(root, "input")
	restoreWritable(t, root)
	nested := filepath.Join(tree, "context")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(nested, "README.md")
	if err := os.WriteFile(file, []byte("pr context"), 0o600); err != nil {
		t.Fatal(err)
	}
	internal := filepath.Join(nested, "inside")
	if err := os.WriteFile(internal, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("inside", filepath.Join(nested, "link")); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := HandOffReadableTree(tree); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o222 != 0 {
		t.Fatalf("input remained writable: %s", info.Mode())
	}
	if info.Mode().Perm()&0o444 == 0 {
		t.Fatalf("input is not readable: %s", info.Mode())
	}
	beforeStat, ok1 := before.Sys().(*syscall.Stat_t)
	afterStat, ok2 := info.Sys().(*syscall.Stat_t)
	if !ok1 || !ok2 {
		t.Fatal("stat uid is unavailable")
	}
	if afterStat.Uid != beforeStat.Uid {
		t.Fatalf("readable input ownership changed from %d to %d", beforeStat.Uid, afterStat.Uid)
	}
	dirInfo, err := os.Stat(nested)
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm()&0o222 != 0 {
		t.Fatalf("input dir remained writable: %s", dirInfo.Mode())
	}
	if os.Geteuid() == 0 {
		return
	}
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_APPEND, 0)
	if err == nil {
		_ = f.Close()
		t.Fatal("child-readable input remained writable")
	}
}

func TestHandOffReadableTreePreservesExecutableFiles(t *testing.T) {
	root := t.TempDir()
	restoreWritable(t, root)
	script := filepath.Join(root, "test.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := HandOffReadableTree(root); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(script)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o555 {
		t.Fatalf("executable checkout file changed to %s", info.Mode())
	}
}

func TestHandOffWritableDirIsChildWritable(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "output")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "native-output"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := handOffTree(dir, os.Getuid(), os.Getgid(), true); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o200 == 0 {
		t.Fatalf("output dir is not writable: %s", info.Mode())
	}
	file, err := os.OpenFile(filepath.Join(dir, "native-output"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
}

func TestPrepareNativeRuntimeHandsOffNestedAdapterDirectories(t *testing.T) {
	root := filepath.Join(t.TempDir(), "runtime")
	if err := prepareNativeRuntime(root, os.Getuid(), os.Getgid()); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{root, filepath.Join(root, "home"), filepath.Join(root, "work")} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !info.IsDir() || info.Mode().Perm()&0o700 != 0o700 {
			t.Fatalf("%s is not child-accessible: %s", path, info.Mode())
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(stat.Uid) != os.Getuid() || int(stat.Gid) != os.Getgid() {
			t.Fatalf("%s was not handed to the child identity", path)
		}
	}
}

func TestConsumeAuthDoesNotMutateOriginal(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "original-auth")
	dest := filepath.Join(root, "consumed-auth")
	if err := os.MkdirAll(src, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(src, "auth.json")
	if err := os.WriteFile(file, []byte("subscription"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	beforeDir, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := consumeAuth(src, dest, os.Getuid(), os.Getgid()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	afterDir, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	if after.Mode() != before.Mode() {
		t.Fatalf("original auth mode changed from %s to %s", before.Mode(), after.Mode())
	}
	if afterDir.Mode() != beforeDir.Mode() {
		t.Fatalf("original auth dir mode changed from %s to %s", beforeDir.Mode(), afterDir.Mode())
	}
	beforeStat := before.Sys().(*syscall.Stat_t)
	afterStat := after.Sys().(*syscall.Stat_t)
	if afterStat.Uid != beforeStat.Uid || afterStat.Gid != beforeStat.Gid {
		t.Fatalf("original auth ownership changed from %d:%d to %d:%d", beforeStat.Uid, beforeStat.Gid, afterStat.Uid, afterStat.Gid)
	}
	copied, err := os.ReadFile(filepath.Join(dest, "auth.json"))
	if err != nil || string(copied) != "subscription" {
		t.Fatalf("consumed auth=%q err=%v", copied, err)
	}
}

func TestStageReviewerConfigRequiresClaudeToken(t *testing.T) {
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	_, err := StageReviewerConfig(reviewer.Claude)
	if reviewer.Classify(err) != reviewer.AuthenticationRequired {
		t.Fatalf("class=%s err=%v", reviewer.Classify(err), err)
	}
}

func TestNativeCredentialIsUnprivilegedAndDistinctFromRoot(t *testing.T) {
	cred := NativeCredential()
	if cred.Uid == 0 || cred.Gid == 0 {
		t.Fatal("native child credential is root")
	}
	if cred.Uid != NativeUID || cred.Gid != NativeGID {
		t.Fatalf("credential=%+v", cred)
	}
	if cred.NoSetGroups {
		t.Fatal("native child would inherit the host's supplementary groups")
	}
	if len(cred.Groups) != 0 {
		t.Fatalf("supplementary groups=%v", cred.Groups)
	}
}

func TestWithStageTimeoutAppliesProductDeadline(t *testing.T) {
	ctx, cancel := withStageTimeout(context.Background(), reviewer.DefaultTimeout)
	defer cancel()
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("product deadline was not applied")
	}
	remaining := time.Until(deadline)
	if remaining < reviewer.DefaultTimeout-time.Second || remaining > reviewer.DefaultTimeout {
		t.Fatalf("deadline remaining=%s", remaining)
	}
}

func TestWithStageTimeoutCapsLongerParentDeadline(t *testing.T) {
	parent, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	ctx, stop := withStageTimeout(parent, reviewer.DefaultTimeout)
	defer stop()
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("product deadline was not applied")
	}
	parentDeadline, _ := parent.Deadline()
	if !deadline.Before(parentDeadline) {
		t.Fatalf("stage deadline %s did not cap parent %s", deadline, parentDeadline)
	}
	remaining := time.Until(deadline)
	if remaining < reviewer.DefaultTimeout-time.Second || remaining > reviewer.DefaultTimeout {
		t.Fatalf("deadline remaining=%s", remaining)
	}
}
