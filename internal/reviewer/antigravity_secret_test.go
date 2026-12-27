package reviewer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestAntigravitySecretOwnershipForNativeChild(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("ownership handoff requires root")
	}
	testAntigravitySecretNativeChild(t, &syscall.Credential{Uid: 65532, Gid: 65532})
}

func TestAntigravitySecretSelectedProfileForNativeChild(t *testing.T) {
	testAntigravitySecretNativeChild(t, nil)
}

func testAntigravitySecretNativeChild(t *testing.T, cred *syscall.Credential) {
	t.Helper()
	for _, profile := range []string{"flat", "nested"} {
		t.Run(profile, func(t *testing.T) {
			req, root := testRequest(t)
			uid, gid := uint32(os.Geteuid()), uint32(os.Getegid())
			if cred != nil {
				uid, gid = cred.Uid, cred.Gid
				for _, dir := range []string{filepath.Dir(root), root} {
					if err := os.Chmod(dir, 0o711); err != nil {
						t.Fatal(err)
					}
				}
			}
			src := filepath.Join(root, "secret")
			if err := os.WriteFile(src, []byte("synthetic-token"), 0o600); err != nil {
				t.Fatal(err)
			}
			srcBefore, err := os.Stat(src)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("ANTIGRAVITY_SECRET_FILE", src)
			dest := filepath.Join(root, "auth")
			if err := os.MkdirAll(dest, 0o700); err != nil {
				t.Fatal(err)
			}
			// The shared store is provisioned for the native identity by its
			// caller; injection must hand off the new nested directory and file.
			if err := applyCredential(dest, cred); err != nil {
				t.Fatal(err)
			}
			rel := antigravityOAuthTokenName
			profileRel := ""
			if profile == "nested" {
				profileRel = "antigravity-cli"
				rel = filepath.Join(profileRel, rel)
				if err := os.MkdirAll(filepath.Join(dest, profileRel), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			script := fmt.Sprintf(`#!/bin/sh
set -eu
test "$(id -u)" = '%d'
test "$(id -g)" = '%d'
test "$JETSKI_APP_DATA_DIR" -ef "$HOME/.gemini/antigravity-cli"
test "$(cat "$JETSKI_APP_DATA_DIR/antigravity-oauth-token")" = 'synthetic-token'
printf 'refreshed-synthetic-token' > "$JETSKI_APP_DATA_DIR/antigravity-oauth-token"
printf '%%s' '%s'
`, uid, gid, recoveryStream(recoveryConversation, "SUCCESS", "Native child read and refreshed the selected profile.\n", ""))
			binary := filepath.Join(root, "agy-fixture")
			if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			runtime := filepath.Join(root, "runtime")
			adapter := AntigravityReviewer{Config: Config{Binary: binary, AuthSource: dest, Runtime: runtime, Credential: cred}}
			if err := adapter.Review(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			token := filepath.Join(dest, rel)
			info, err := os.Stat(token)
			if err != nil {
				t.Fatal(err)
			}
			stat := info.Sys().(*syscall.Stat_t)
			if stat.Uid != uid || stat.Gid != gid || info.Mode().Perm() != 0o600 {
				t.Fatalf("selected token uid=%d gid=%d mode=%o", stat.Uid, stat.Gid, info.Mode().Perm())
			}
			body, err := os.ReadFile(token)
			if err != nil || string(body) != "refreshed-synthetic-token" {
				t.Fatalf("native refresh did not persist in selected profile: %v", err)
			}
			link := filepath.Join(runtime, "auth", rel)
			if target, err := os.Readlink(link); err != nil || target != token {
				t.Fatalf("selected token is not shared: target=%q err=%v", target, err)
			}
			other := filepath.Join(dest, "antigravity-cli")
			if profile == "nested" {
				other = filepath.Join(dest, antigravityOAuthTokenName)
			}
			if _, err := os.Lstat(other); !os.IsNotExist(err) {
				t.Fatalf("unselected profile was created: %v", err)
			}
			info, err = os.Stat(src)
			if err != nil || !os.SameFile(srcBefore, info) || info.Sys().(*syscall.Stat_t).Uid != srcBefore.Sys().(*syscall.Stat_t).Uid || info.Sys().(*syscall.Stat_t).Gid != srcBefore.Sys().(*syscall.Stat_t).Gid || info.Mode().Perm() != 0o600 {
				t.Fatal("original token ownership, mode or identity was modified")
			}
			body, err = os.ReadFile(src)
			if err != nil || string(body) != "synthetic-token" {
				t.Fatal("original token contents were modified")
			}
			body, err = os.ReadFile(req.OutputPath)
			if err != nil || string(body) != "Native child read and refreshed the selected profile.\n" {
				t.Fatalf("review output=%q err=%v", body, err)
			}
			t.Logf("selected=%s token uid=%d gid=%d mode=%o; native child read/refresh and unchanged source verified", profile, stat.Uid, stat.Gid, 0o600)
		})
	}
}

func TestAntigravitySecretPreservesFlatTokenWithEmptyNestedProfile(t *testing.T) {
	req, root := testRequest(t)
	dest := filepath.Join(root, "auth")
	seedAntigravityAuth(t, dest, []string{antigravityOAuthTokenName})
	if err := os.MkdirAll(filepath.Join(dest, "antigravity-cli"), 0o700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(root, "secret")
	if err := os.WriteFile(src, []byte("stale-synthetic-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTIGRAVITY_SECRET_FILE", src)
	binary := filepath.Join(root, "agy-fixture")
	// Preserve directory-based selection and the existing-token guard. A
	// native read of the empty selected profile must fail visibly, not be
	// masked by overwriting or duplicating the unrelated flat credential.
	if err := os.WriteFile(binary, []byte(`#!/bin/sh
set -eu
test "$JETSKI_APP_DATA_DIR" -ef "$HOME/.gemini/antigravity-cli"
printf reached > "$HOME/selected-profile-reached"
cat "$JETSKI_APP_DATA_DIR/antigravity-oauth-token" >/dev/null
`), 0o755); err != nil {
		t.Fatal(err)
	}
	adapter := AntigravityReviewer{Config: Config{Binary: binary, AuthSource: dest, Runtime: filepath.Join(root, "runtime")}}
	if err := adapter.Review(context.Background(), req); Classify(err) != NativeFailed {
		t.Fatalf("missing selected token failure=%v", err)
	}
	if body, err := os.ReadFile(filepath.Join(root, "runtime", "home", "selected-profile-reached")); err != nil || string(body) != "reached" {
		t.Fatalf("native child did not reach the selected empty profile: %v", err)
	}
	body, err := os.ReadFile(filepath.Join(dest, antigravityOAuthTokenName))
	if err != nil || string(body) != `{"token":"seed-synthetic"}` {
		t.Fatal("existing flat credential was modified")
	}
	if _, err := os.Stat(filepath.Join(dest, "antigravity-cli", antigravityOAuthTokenName)); !os.IsNotExist(err) {
		t.Fatalf("empty selected profile was silently populated: %v", err)
	}
	body, err = os.ReadFile(src)
	if err != nil || string(body) != "stale-synthetic-token" {
		t.Fatal("original secret was modified")
	}
	if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
		t.Fatalf("failed native read published output: %v", err)
	}
}

func TestAntigravitySecretRejectsSymlinkedNestedProfile(t *testing.T) {
	req, root := testRequest(t)
	dest, outside := filepath.Join(root, "auth"), filepath.Join(root, "outside")
	for _, dir := range []string{dest, outside} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(dest, "antigravity-cli")); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(root, "secret")
	if err := os.WriteFile(src, []byte("synthetic-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTIGRAVITY_SECRET_FILE", src)
	runner := &captureRunner{}
	adapter := AntigravityReviewer{Config: Config{Binary: "/bin/true", AuthSource: dest, Runtime: filepath.Join(root, "runtime"), Runner: runner}}
	err := adapter.Review(context.Background(), req)
	if Classify(err) != LaunchFailed {
		t.Fatalf("unsafe nested profile failure=%v", err)
	}
	var failure *Error
	const want = "this provider's saved sign-in contains an unexpected file link, so MAR did not use it; check the provider sign-in storage in AWS"
	if !errors.As(err, &failure) || failure.Provider != Antigravity || failure.Phase != "auth-source" || failure.Message != want {
		t.Fatalf("unsafe nested profile storage error=%v", err)
	}
	if !errors.Is(err, errCredentialSymlink) {
		t.Fatal("unsafe nested profile lost the credential safety cause")
	}
	wantMessage := "antigravity auth-source: launch_failed: " + want
	if err.Error() != wantMessage || FailureMessage(err) != wantMessage {
		t.Fatalf("unsafe nested profile exposed unsafe diagnostic detail: %v", err)
	}
	if runner.spec.Path != "" {
		t.Fatal("unsafe nested profile launched the native CLI")
	}
	t.Logf("prelaunch storage failure: %v", err)
	for _, path := range []string{filepath.Join(outside, antigravityOAuthTokenName), filepath.Join(dest, antigravityOAuthTokenName), req.OutputPath} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("unsafe profile caused a write to %s: %v", path, err)
		}
	}
	if body, err := os.ReadFile(src); err != nil || string(body) != "synthetic-token" {
		t.Fatal("unsafe nested profile modified the source secret")
	}
}

func TestAntigravitySecretInstallFailureCauses(t *testing.T) {
	var binary, childTemp string
	if os.Geteuid() == 0 {
		// Root bypasses file modes. Copy this test binary into a test-owned
		// traversable directory and rerun each case as an ordinary identity.
		// Keep the binary outside any inherited root-only Go temp ancestry.
		t.Setenv("GOTMPDIR", os.TempDir())
		root := t.TempDir()
		for _, dir := range []string{filepath.Dir(root), root} {
			if err := os.Chmod(dir, 0o711); err != nil {
				t.Fatal(err)
			}
		}
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(executable)
		if err != nil {
			t.Fatal(err)
		}
		binary = filepath.Join(root, "reviewer.test")
		if err := os.WriteFile(binary, body, 0o755); err != nil {
			t.Fatal(err)
		}
		childTemp = filepath.Join(root, "tmp")
		if err := os.Mkdir(childTemp, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(childTemp, 65532, 65532); err != nil {
			t.Fatal(err)
		}
	}
	for _, origin := range []string{"source", "store"} {
		t.Run(origin, func(t *testing.T) {
			if binary != "" {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, binary, "-test.run=^TestAntigravitySecretInstallFailureCauses$/^"+origin+"$", "-test.v", "-test.count=1", "-test.timeout=20s")
				cmd.Dir = childTemp
				cmd.Env = append(os.Environ(), "TMPDIR="+childTemp, "GOTMPDIR="+childTemp)
				cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65532, Gid: 65532}}
				cmd.WaitDelay = 5 * time.Second
				output, err := cmd.CombinedOutput()
				t.Logf("unprivileged %s case:\n%s", origin, output)
				if err != nil {
					t.Fatalf("unprivileged %s case failed: %v", origin, err)
				}
				return
			}
			req, root := testRequest(t)
			dest := filepath.Join(root, "auth")
			if err := os.Mkdir(dest, 0o700); err != nil {
				t.Fatal(err)
			}
			src := filepath.Join(root, "secret")
			if err := os.WriteFile(src, []byte("synthetic-token"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("ANTIGRAVITY_SECRET_FILE", src)
			blocked, mode := src, os.FileMode(0)
			if origin == "store" {
				blocked, mode = dest, 0o500
			}
			restore := func() {
				t.Helper()
				mode := os.FileMode(0o600)
				if blocked == dest {
					mode = 0o700
				}
				if err := os.Chmod(blocked, mode); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(restore)
			if err := os.Chmod(blocked, mode); err != nil {
				t.Fatal(err)
			}
			runner := &captureRunner{}
			adapter := AntigravityReviewer{Config: Config{Binary: "/bin/true", AuthSource: dest, Runtime: filepath.Join(root, "runtime"), Runner: runner}}
			err := adapter.Review(context.Background(), req)
			if Classify(err) != LaunchFailed {
				t.Fatalf("%s failure classification=%s: %v", origin, Classify(err), err)
			}
			if !errors.Is(err, syscall.EACCES) {
				t.Errorf("%s failure lost EACCES: %v", origin, err)
			}
			var pathErr *os.PathError
			if !errors.As(err, &pathErr) {
				t.Errorf("%s failure lost filesystem origin: %v", origin, err)
			} else if pathErr.Op != "open" || (origin == "source" && pathErr.Path != src) || (origin == "store" && filepath.Dir(pathErr.Path) != dest) {
				t.Errorf("%s failure has wrong filesystem origin: %v", origin, pathErr)
			}
			wantMessage := "antigravity auth-source: launch_failed: MAR could not prepare Antigravity's saved sign-in; check the provider sign-in storage in AWS"
			if err.Error() != wantMessage || FailureMessage(err) != wantMessage {
				t.Errorf("%s failure changed the safe diagnostic: %v", origin, err)
			}
			var failure *Error
			if !errors.As(err, &failure) || failure.Provider != Antigravity || failure.Phase != "auth-source" {
				t.Errorf("%s failure lost auth-source classification: %v", origin, err)
			}
			if runner.spec.Path != "" {
				t.Fatal("installer failure launched the native CLI")
			}
			restore()
			if body, err := os.ReadFile(src); err != nil || string(body) != "synthetic-token" {
				t.Fatal("installer failure modified the source secret")
			}
			if entries, err := os.ReadDir(dest); err != nil || len(entries) != 0 {
				t.Fatalf("installer failure wrote to the durable store: %v", err)
			}
			if _, err := os.Lstat(req.OutputPath); !os.IsNotExist(err) {
				t.Fatalf("installer failure published output: %v", err)
			}
			t.Logf("public %s failure uid=%d gid=%d; errno, filesystem origin, safe messages and no writes verified", origin, os.Geteuid(), os.Getegid())
		})
	}
}
