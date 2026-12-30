package cloudstage

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	tempDir := t.TempDir()
	if err := os.Chmod(tempDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := prepareNativeRuntime(root, tempDir, os.Getuid(), os.Getgid()); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(tempDir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o777 || info.Mode()&os.ModeSticky == 0 {
		t.Fatalf("temporary directory is not sticky and child-writable: %v", info.Mode())
	}
	for _, path := range []string{root, filepath.Join(root, "home"), filepath.Join(root, "auth"), filepath.Join(root, "work")} {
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

func TestStageReviewerConfigRejectsInaccessibleSharedAuth(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "open")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	mount := filepath.Join(parent, "auth")
	if err := os.MkdirAll(mount, 0o700); err != nil {
		t.Fatal(err)
	}
	prev := durableAuthMount
	durableAuthMount = mount
	t.Cleanup(func() { durableAuthMount = prev })
	_, err := StageReviewerConfig(reviewer.Codex)
	if err == nil {
		t.Fatal("inaccessible shared auth was accepted")
	}
}

func TestStageReviewerConfigRejectsNonRootOwner(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can own the required parent")
	}
	root := t.TempDir()
	parent := filepath.Join(root, "mar")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	mount := filepath.Join(parent, "auth")
	if err := os.MkdirAll(mount, 0o700); err != nil {
		t.Fatal(err)
	}
	prev := durableAuthMount
	durableAuthMount = mount
	t.Cleanup(func() { durableAuthMount = prev })
	_, err := StageReviewerConfig(reviewer.Codex)
	if err == nil {
		t.Fatal("non-root durable parent was accepted")
	}
}

func TestStageReviewerConfigUsesIsolatedDurableAuthWithoutConsumingIt(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("root-owned parent requires uid 0")
	}
	root := t.TempDir()
	parent := filepath.Join(root, "mar")
	if err := os.MkdirAll(parent, 0o711); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(parent, 0, 0); err != nil {
		t.Fatal(err)
	}
	mount := filepath.Join(parent, "auth")
	if err := os.MkdirAll(mount, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(mount, "auth.json")
	if err := os.WriteFile(file, []byte("subscription"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mount, "history.jsonl"), []byte("prior-session"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	prev := durableAuthMount
	durableAuthMount = mount
	t.Cleanup(func() { durableAuthMount = prev })
	cfg, err := StageReviewerConfig(reviewer.Codex)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AuthSource != mount {
		t.Fatalf("AuthSource=%s", cfg.AuthSource)
	}
	if cfg.Runtime != RuntimeRoot {
		t.Fatalf("Runtime=%s", cfg.Runtime)
	}
	after, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if after.Mode() != before.Mode() {
		t.Fatalf("original auth mode changed from %s to %s", before.Mode(), after.Mode())
	}
	_, projected, _, _, err := (reviewer.Config{AuthSource: cfg.AuthSource, Runtime: filepath.Join(root, "runtime")}).IsolatedInvocationRuntime(reviewer.Codex)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(projected, "history.jsonl")); !os.IsNotExist(err) {
		t.Fatal("durable history was projected into the native home")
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

func TestHandOffSearchPathLetsNativeUIDReadCallSchema(t *testing.T) {
	root := t.TempDir()
	restoreWritable(t, root)
	work := filepath.Join(root, "work")
	norm := filepath.Join(work, "normalization")
	schemaDir := filepath.Join(norm, "call-01", "schema")
	hostOnly := filepath.Join(norm, "host-only")
	if err := os.MkdirAll(schemaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(work, 0o700); err != nil || os.Chmod(norm, 0o700) != nil {
		t.Fatal("could not lock ancestor directories")
	}
	schema := filepath.Join(schemaDir, "normalized-review-draft.v1.schema.json")
	if err := os.WriteFile(schema, []byte(`{"title":"draft"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hostOnly, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := HandOffReadableTree(schemaDir); err != nil {
		t.Fatal(err)
	}
	if err := HandOffSearchPath(schemaDir, work); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{work, norm, filepath.Join(norm, "call-01"), schemaDir} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o111 != 0o111 {
			t.Fatalf("%s missing search bits: %s", dir, info.Mode())
		}
	}
	workInfo, err := os.Stat(work)
	if err != nil {
		t.Fatal(err)
	}
	if workInfo.Mode().Perm()&0o044 != 0 {
		t.Fatalf("work dir became listable: %s", workInfo.Mode())
	}
	hostInfo, err := os.Stat(hostOnly)
	if err != nil {
		t.Fatal(err)
	}
	if hostInfo.Mode().Perm() != 0o600 {
		t.Fatalf("host-only file mode changed: %s", hostInfo.Mode())
	}
	proveUnprivilegedRead(t, work, schema, hostOnly)
}

func proveUnprivilegedRead(t *testing.T, work, schema, hostOnly string) {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		if os.Geteuid() != 0 {
			t.Fatal("docker is required to prove uid 65532 traversal when not root")
		}
		proveWithSetuid(t, schema, hostOnly)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--user", "65532:65532",
		"-v", work+":/work:ro", "debian:trixie-slim",
		"sh", "-c", "cat /work/normalization/call-01/schema/normalized-review-draft.v1.schema.json && ! cat /work/normalization/host-only && ! ls /work >/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		if os.Geteuid() == 0 {
			proveWithSetuid(t, schema, hostOnly)
			return
		}
		t.Fatalf("uid 65532 could not read the schema without listing host-only files: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), `{"title":"draft"}`) {
		t.Fatalf("schema body missing: %s", out)
	}
}

func proveWithSetuid(t *testing.T, schema, hostOnly string) {
	t.Helper()
	if err := syscall.Seteuid(NativeUID); err != nil {
		t.Fatalf("seteuid: %v", err)
	}
	defer func() { _ = syscall.Seteuid(0) }()
	body, err := os.ReadFile(schema)
	if err != nil {
		t.Fatalf("native uid could not read schema: %v", err)
	}
	if string(body) != `{"title":"draft"}` {
		t.Fatalf("schema=%s", body)
	}
	if _, err := os.ReadFile(hostOnly); err == nil {
		t.Fatal("native uid read host-only output")
	}
}

func TestStageReleaseRemovesOnlyRetiredPinnedCredentials(t *testing.T) {
	mount := t.TempDir()
	prev := durableAuthMount
	durableAuthMount = mount
	t.Cleanup(func() { durableAuthMount = prev })
	ctx := context.Background()
	if err := reviewer.DisconnectCredentials(ctx, reviewer.Codex, mount); err != nil {
		t.Fatal(err)
	}
	pinned, err := reviewer.ResolveCredentials(mount)
	if err != nil {
		t.Fatal(err)
	}
	credential := filepath.Join(pinned, "auth.json")
	if err := os.WriteFile(credential, []byte(`{"tokens":"connected"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := reviewer.Config{AuthSource: pinned}
	releaseStageCredentials(ctx, reviewer.Codex, cfg)
	if _, err := os.Stat(credential); err != nil {
		t.Fatal("stage release removed the current connected account")
	}
	// A dashboard disconnect retires the generation while this stage runs;
	// its native refresh writes there again before the stage completes.
	if err := reviewer.DisconnectCredentials(ctx, reviewer.Codex, mount); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credential, []byte(`{"tokens":"late-refresh"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	releaseStageCredentials(ctx, reviewer.Codex, cfg)
	if _, err := os.Stat(credential); !os.IsNotExist(err) {
		t.Fatalf("retired late refresh survived stage completion: %v", err)
	}
}
