package reviewer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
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
test "$JETSKI_APP_DATA_DIR" -ef "$HOME/.gemini/%s"
test "$(cat "$JETSKI_APP_DATA_DIR/antigravity-oauth-token")" = 'synthetic-token'
printf 'refreshed-synthetic-token' > "$JETSKI_APP_DATA_DIR/antigravity-oauth-token"
printf '%%s' '%s'
`, uid, gid, profileRel, recoveryStream(recoveryConversation, "SUCCESS", "Native child read and refreshed the selected profile.\n", ""))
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
	if !errors.As(err, &failure) || failure.Provider != Antigravity || failure.Phase != "auth-source" || failure.Message != "credential path contains an unsafe symlink" {
		t.Fatalf("unsafe nested profile storage error=%v", err)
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
}
