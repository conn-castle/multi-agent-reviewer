package reviewer

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestCredentialDigestBoundsAndIsolation(t *testing.T) {
	for _, kind := range []string{"missing", "empty", "valid", "nested", "symlink", "fifo", "oversized"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, antigravityOAuthTokenName)
			var err error
			switch kind {
			case "empty":
				err = os.WriteFile(path, nil, 0600)
			case "valid":
				err = os.WriteFile(path, []byte("synthetic-token"), 0600)
			case "nested":
				dir := filepath.Join(root, "antigravity-cli")
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
				err = os.WriteFile(filepath.Join(dir, antigravityOAuthTokenName), []byte("synthetic-token"), 0600)
			case "symlink":
				err = os.Symlink(filepath.Join(t.TempDir(), "outside"), path)
			case "fifo":
				err = syscall.Mkfifo(path, 0600)
			case "oversized":
				err = os.WriteFile(path, []byte(strings.Repeat("x", maxCredentialBytes+1)), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			digest, err := CredentialDigest(Antigravity, root)
			switch kind {
			case "missing", "empty":
				if err != nil || digest != "" {
					t.Fatalf("digest=%q err=%v", digest, err)
				}
			case "valid", "nested":
				if err != nil || digest != fmt.Sprintf("%x", sha256.Sum256([]byte("synthetic-token"))) {
					t.Fatalf("digest=%q err=%v", digest, err)
				}
			default:
				if err == nil || digest != "" {
					t.Fatalf("unsafe credential accepted: %q %v", digest, err)
				}
			}
		})
	}
}

func TestProjectCredentialsExcludesContamination(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "durable")
	dst := filepath.Join(root, "runtime")
	for _, path := range []string{
		filepath.Join(src, "sessions", "history.jsonl"),
		filepath.Join(src, "memories_1.sqlite"),
		filepath.Join(src, "skills", "learned.md"),
		filepath.Join(src, "config.toml"),
		filepath.Join(src, "auth.json.tmp"),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("contamination"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(src, "auth.json"), []byte(`{"auth_mode":"chatgpt"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := projectCredentials(Codex, src, dst, true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dst, "auth.json")); err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{"sessions", "memories_1.sqlite", "skills", "config.toml", "auth.json.tmp"} {
		if _, err := os.Lstat(filepath.Join(dst, leaked)); !os.IsNotExist(err) {
			t.Fatalf("contaminated %s was projected: %v", leaked, err)
		}
	}
}

func TestCredentialImportUsesOnlyCompletedCredentialFiles(t *testing.T) {
	root := t.TempDir()
	durable := filepath.Join(root, "durable")
	runtimeAuth := filepath.Join(root, "runtime-auth")
	if err := os.MkdirAll(durable, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(runtimeAuth, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(durable, "auth.json"), []byte(`{"tokens":{"access_token":"old"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	final := []byte(`{"tokens":{"access_token":"refreshed"},"last_refresh":"2026-09-05T00:00:00Z"}`)
	if err := atomicReplaceFile(filepath.Join(runtimeAuth, "auth.json"), final, 0o600, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runtimeAuth, "auth.json.tmp"), []byte(`{"tokens":{"access_token":"torn"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runtimeAuth, "sessions.json"), []byte("session-history"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := projectCredentials(Codex, runtimeAuth, durable, true, nil); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(durable, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != string(final) {
		t.Fatalf("durable auth.json=%s", body)
	}
	if _, err := os.Stat(filepath.Join(durable, "sessions.json")); !os.IsNotExist(err) {
		t.Fatal("session contamination was persisted")
	}
	if _, err := os.Stat(filepath.Join(durable, "auth.json.tmp")); !os.IsNotExist(err) {
		t.Fatal("atomic replacement leftover was persisted")
	}
}

func TestCredentialImportRejectsSymlinkAndEmpty(t *testing.T) {
	root := t.TempDir()
	durable := filepath.Join(root, "durable")
	runtimeAuth := filepath.Join(root, "runtime-auth")
	if err := os.MkdirAll(durable, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(runtimeAuth, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside")
	if err := os.WriteFile(outside, []byte(`{"stolen":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(runtimeAuth, "auth.json")); err != nil {
		t.Fatal(err)
	}
	err := projectCredentials(Codex, runtimeAuth, durable, true, nil)
	if err == nil || !strings.Contains(err.Error(), "unexpected file link") {
		t.Fatalf("symlink credential err=%v", err)
	}

	if err := os.Remove(filepath.Join(runtimeAuth, "auth.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runtimeAuth, "auth.json"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err = projectCredentials(Codex, runtimeAuth, durable, true, nil)
	if err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("empty credential err=%v", err)
	}
}

func TestReviewPersistsRefreshedCredentialsOnNativeFailureAndCancel(t *testing.T) {
	req, root := testRequest(t)
	durable := filepath.Join(root, "auth")
	if err := os.MkdirAll(durable, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(durable, "auth.json"), []byte(`{"tokens":{"access_token":"seed"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(durable, "history.jsonl"), []byte("prior-session"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &refreshThenFailRunner{body: []byte(`{"tokens":{"access_token":"rotated"}}`)}
	adapter := testAdapter(t, Grok, Config{
		Binary:     "/bin/true",
		AuthSource: durable,
		Runtime:    filepath.Join(root, "runtime"),
		Runner:     runner,
	})
	err := adapter.Review(context.Background(), req)
	if Classify(err) != NativeFailed {
		t.Fatalf("class=%s err=%v", Classify(err), err)
	}
	body, err := os.ReadFile(filepath.Join(durable, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != `{"tokens":{"access_token":"rotated"}}` {
		t.Fatalf("refresh did not survive native failure: %s", body)
	}
	if _, err := os.Stat(filepath.Join(durable, "history.jsonl")); err != nil {
		t.Fatal("durable incidental files were deleted")
	}
	if runner.authHome == durable {
		t.Fatal("native home was the durable store")
	}
	if _, err := os.Stat(filepath.Join(runner.authHome, "history.jsonl")); !os.IsNotExist(err) {
		t.Fatal("history leaked into the native home")
	}

	cancelRoot := t.TempDir()
	cancelReq, _ := testRequest(t)
	cancelDurable := filepath.Join(cancelRoot, "auth")
	if err := os.MkdirAll(cancelDurable, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cancelDurable, "auth.json"), []byte(`{"tokens":{"access_token":"seed"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cancelRunner := &refreshThenFailRunner{body: []byte(`{"tokens":{"access_token":"canceled-refresh"}}`), cancel: true}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cancelAdapter := testAdapter(t, Codex, Config{
		Binary:     "/bin/true",
		AuthSource: cancelDurable,
		Runtime:    filepath.Join(cancelRoot, "runtime"),
		Runner:     cancelRunner,
	})
	err = cancelAdapter.Review(ctx, cancelReq)
	if Classify(err) != Cancelled && Classify(err) != TimedOut {
		t.Fatalf("cancel class=%s err=%v", Classify(err), err)
	}
	body, err = os.ReadFile(filepath.Join(cancelDurable, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != `{"tokens":{"access_token":"canceled-refresh"}}` {
		t.Fatalf("refresh did not survive cancellation: %s", body)
	}
}

func TestReviewJoinsNativeAndPersistFailures(t *testing.T) {
	req, root := testRequest(t)
	durable := filepath.Join(root, "auth")
	if err := os.MkdirAll(durable, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(durable, "auth.json"), []byte(`{"tokens":{"access_token":"seed"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &refreshThenFailRunner{body: []byte(`{"tokens":{"access_token":"rotated"}}`), corrupt: true}
	adapter := testAdapter(t, Codex, Config{
		Binary:     "/bin/true",
		AuthSource: durable,
		Runtime:    filepath.Join(root, "runtime"),
		Runner:     runner,
	})
	err := adapter.Review(context.Background(), req)
	if err == nil {
		t.Fatal("joined failure was ignored")
	}
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		t.Fatalf("expected joined errors, got %T %v", err, err)
	}
	foundNative := false
	foundPersist := false
	for _, item := range joined.Unwrap() {
		if Classify(item) == NativeFailed {
			foundNative = true
		}
		if strings.Contains(item.Error(), "could not confirm that this provider's updated sign-in was saved") {
			foundPersist = true
		}
	}
	if !foundNative || !foundPersist {
		t.Fatalf("missing native or persist failure: %v", err)
	}
}

func TestSequentialInvocationsStartFresh(t *testing.T) {
	req, root := testRequest(t)
	durable := filepath.Join(root, "auth")
	runtime := filepath.Join(root, "runtime")
	if err := os.MkdirAll(durable, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(durable, "auth.json"), []byte(`{"tokens":{"access_token":"seed"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Binary:     "/bin/true",
		AuthSource: durable,
		Runtime:    runtime,
		Runner:     &historyRunner{body: []byte(`{"stopReason":"end_turn","text":"native review"}`)},
	}
	adapter := testAdapter(t, Grok, cfg)
	if err := adapter.Review(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(runtime, "auth", "history.jsonl")); err != nil {
		t.Fatal("first invocation did not write history into the live runtime")
	}
	cfg.Runner = &historyRunner{body: []byte(`{"stopReason":"end_turn","text":"native review two"}`), inspect: true}
	adapter = testAdapter(t, Grok, cfg)
	req.OutputPath = filepath.Join(root, "native-output-2")
	if err := adapter.Review(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	inspect := cfg.Runner.(*historyRunner)
	if inspect.sawHistory {
		t.Fatal("second invocation inherited prior history")
	}
}

func TestAtomicReplaceDoesNotLeavePartialDurableFile(t *testing.T) {
	root := t.TempDir()
	dest := filepath.Join(root, "auth.json")
	if err := os.WriteFile(dest, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := atomicReplaceFile(dest, []byte("new-credentials"), 0o600, nil); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(dest)
	if err != nil || string(body) != "new-credentials" {
		t.Fatalf("body=%q err=%v", body, err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp") || strings.HasPrefix(entry.Name(), ".auth-") {
			t.Fatalf("temporary file remained: %s", entry.Name())
		}
	}
}

func TestWriteConfinedFile(t *testing.T) {
	cred := &syscall.Credential{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid())}
	if os.Geteuid() == 0 {
		cred = &syscall.Credential{Uid: 65532, Gid: 65532}
	}
	for _, tc := range []struct {
		name, rel, link string
		want            error
	}{
		{name: "flat", rel: "auth.json"},
		{name: "nested", rel: "profile/auth.json"},
		{name: "symlinked root", rel: "auth.json", link: ".", want: errCredentialSymlink},
		{name: "symlinked directory", rel: "profile/auth.json", link: "profile", want: errCredentialSymlink},
		{name: "symlinked target", rel: "profile/auth.json", link: "profile/auth.json", want: errCredentialSymlink},
		{name: "parent traversal", rel: "../auth.json", want: errCredentialPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, outside := t.TempDir(), t.TempDir()
			root := filepath.Join(base, "root")
			if tc.link != "" {
				link := filepath.Join(root, tc.link)
				requireAuthSuccess(t, os.MkdirAll(filepath.Dir(link), 0o700))
				requireAuthSuccess(t, os.Symlink(outside, link))
			} else {
				requireAuthSuccess(t, os.Mkdir(root, 0o700))
			}
			for _, body := range []string{"first", "second"} {
				if err := writeConfinedFile(root, tc.rel, []byte(body), cred); !errors.Is(err, tc.want) {
					t.Fatalf("got %v, want %v", err, tc.want)
				}
				if tc.want != nil {
					continue
				}
				path := filepath.Join(root, tc.rel)
				assertLoginTestFile(t, path, body)
				info, err := os.Stat(path)
				requireAuthSuccess(t, err)
				if stat := info.Sys().(*syscall.Stat_t); info.Mode() != 0o600 || stat.Uid != cred.Uid || stat.Gid != cred.Gid {
					t.Fatalf("mode=%v uid=%d gid=%d", info.Mode(), stat.Uid, stat.Gid)
				}
				if entries, err := os.ReadDir(filepath.Dir(path)); err != nil || len(entries) != 1 {
					t.Fatalf("entries=%v err=%v", entries, err)
				}
			}
			if tc.link != "" {
				if err := atomicReplaceFile(filepath.Join(root, tc.rel), []byte("third"), credentialFileMode, cred); !errors.Is(err, tc.want) {
					t.Fatalf("atomicReplaceFile: got %v, want %v", err, tc.want)
				}
			}
			if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
				t.Fatalf("write escaped: %v %v", entries, err)
			}
		})
	}
}

// The native CLI owns the profile directory, so it can swap it mid-write.
func TestWriteConfinedFileDuringDirectorySwap(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	profile, done := filepath.Join(root, "profile"), make(chan struct{})
	go func() {
		defer close(done)
		for range 20000 {
			_ = os.RemoveAll(profile)
			_ = os.Symlink(outside, profile)
		}
	}()
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
			_ = writeConfinedFile(root, "profile/auth.json", []byte("token"), nil)
		}
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("write escaped: %v %v", entries, err)
	}
}

func TestUnprivilegedChildCanReadAndReplaceProjectedCredentials(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("dropping to uid 65532 requires root")
	}
	root := t.TempDir()
	durable := filepath.Join(root, "durable")
	runtime := filepath.Join(root, "runtime")
	if err := os.MkdirAll(durable, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(durable, "auth.json"), []byte(`{"tokens":{"access_token":"seed"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cred := &syscall.Credential{Uid: 65532, Gid: 65532}
	for _, path := range []string{filepath.Dir(root), root} {
		if err := os.Chmod(path, 0711); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{durable, filepath.Join(durable, "auth.json")} {
		if err := os.Chown(path, 65532, 65532); err != nil {
			t.Fatal(err)
		}
	}
	inv, err := openInvocation(Codex, Config{AuthSource: durable, Runtime: runtime, Credential: cred})
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "child.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntest -r \"$CODEX_HOME/auth.json\" || exit 11\nprintf '{\"tokens\":{\"access_token\":\"child\"}}' > \"$CODEX_HOME/auth.json\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", script)
	cmd.Env = []string{"CODEX_HOME=" + inv.Auth, "PATH=" + os.Getenv("PATH")}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: cred}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("unprivileged child: %v\n%s", err, out)
	}
	if err := inv.checkAuth(); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(durable, "auth.json"))
	if err != nil || string(body) != `{"tokens":{"access_token":"child"}}` {
		t.Fatalf("persisted=%q err=%v", body, err)
	}
	info, err := os.Stat(filepath.Join(durable, "auth.json"))
	if err != nil || info.Mode().Perm() != 0o600 || info.Sys().(*syscall.Stat_t).Uid != cred.Uid {
		t.Fatalf("shared credential handoff: %v %v", info, err)
	}
}

func TestAntigravitySecretDoesNotReplaceDurableToken(t *testing.T) {
	root := t.TempDir()
	auth := filepath.Join(root, "auth")
	if err := os.MkdirAll(auth, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(auth, antigravityOAuthTokenName), []byte(`{"token":{"access_token":"durable"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(root, "seed")
	if err := os.WriteFile(secret, []byte(`{"token":{"access_token":"stale-seed"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTIGRAVITY_SECRET_FILE", secret)
	if err := installAntigravitySecret(auth, nil); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(auth, antigravityOAuthTokenName))
	if err != nil || string(body) != `{"token":{"access_token":"durable"}}` {
		t.Fatalf("durable token was replaced: %q err=%v", body, err)
	}
}

func TestCheckAuthMissingCredentialsDirectsOperatorToConnections(t *testing.T) {
	root := t.TempDir()
	durable := filepath.Join(root, "durable")
	auth := filepath.Join(root, "auth")
	if err := os.MkdirAll(durable, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(auth, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(durable, "auth.json"), filepath.Join(auth, "auth.json")); err != nil {
		t.Fatal(err)
	}
	inv := invocationRuntime{
		projectedRuntime: projectedRuntime{Auth: auth},
		provider:         Codex,
		durable:          durable,
	}
	err := inv.checkAuth()
	if Classify(err) != AuthenticationRequired {
		t.Fatalf("classification=%s err=%v", Classify(err), err)
	}
	if !strings.Contains(err.Error(), "reconnect it in Connections") || strings.Contains(err.Error(), "hosted-auth") {
		t.Fatalf("unexpected auth error message: %q", err.Error())
	}
}

type refreshThenFailRunner struct {
	body     []byte
	authHome string
	cancel   bool
	corrupt  bool
}

func (r *refreshThenFailRunner) Run(ctx context.Context, spec ProcessSpec) (ProcessResult, error) {
	r.authHome = envValue(spec, "CODEX_HOME")
	if r.authHome == "" {
		r.authHome = envValue(spec, "GROK_HOME")
	}
	if r.authHome != "" {
		if r.corrupt {
			_ = os.Remove(filepath.Join(r.authHome, "auth.json"))
			if err := os.Symlink("/etc/passwd", filepath.Join(r.authHome, "auth.json")); err != nil {
				return ProcessResult{}, err
			}
		} else {
			// Grok uses an explicit auth path and atomic replacement. Codex's
			// pinned native writer writes through the credential symlink.
			if authPath := envValue(spec, "GROK_AUTH_PATH"); authPath != "" {
				if err := atomicReplaceFile(authPath, r.body, 0o600, nil); err != nil {
					return ProcessResult{}, err
				}
			} else if err := os.WriteFile(filepath.Join(r.authHome, "auth.json"), r.body, 0o600); err != nil {
				return ProcessResult{}, err
			}
		}
	}
	if r.cancel {
		return ProcessResult{}, ctx.Err()
	}
	return ProcessResult{ExitCode: 1, Stderr: []byte("native process exited nonzero")}, classified("", "process", NativeFailed, "native process exited nonzero")
}

type historyRunner struct {
	body       []byte
	inspect    bool
	sawHistory bool
}

func (r *historyRunner) Run(_ context.Context, spec ProcessSpec) (ProcessResult, error) {
	auth := envValue(spec, "GROK_HOME")
	if r.inspect {
		if _, err := os.Stat(filepath.Join(auth, "history.jsonl")); err == nil {
			r.sawHistory = true
		}
	}
	if auth != "" {
		if err := os.WriteFile(filepath.Join(auth, "history.jsonl"), []byte("learned-history"), 0o600); err != nil {
			return ProcessResult{}, err
		}
	}
	return ProcessResult{Stdout: r.body}, nil
}
