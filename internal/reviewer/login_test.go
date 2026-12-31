package reviewer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCodexLoginPublishesOnlyNewCredentials(t *testing.T) {
	for _, reconnect := range []bool{false, true} {
		t.Run(map[bool]string{false: "first-login", true: "reconnect"}[reconnect], func(t *testing.T) {
			shared := t.TempDir()
			if reconnect {
				writeLoginTestFile(t, filepath.Join(shared, "auth.json"), "old-synthetic")
			}
			cfg := Config{AuthSource: shared, Runtime: filepath.Join(t.TempDir(), "login")}
			_, auth, complete, err := cfg.LoginRuntime(Codex)
			if err != nil {
				t.Fatal(err)
			}
			// Native device login clears auth.json before requesting approval.
			// No previous credential may be visible for it to revoke or unlink.
			if _, err := os.Lstat(filepath.Join(auth, "auth.json")); !os.IsNotExist(err) {
				t.Fatal("interactive login inherited shared credentials")
			}
			if err := os.Remove(filepath.Join(auth, "auth.json")); !os.IsNotExist(err) {
				t.Fatal(err)
			}
			writeLoginTestFile(t, filepath.Join(auth, "auth.json"), "new-synthetic")
			writeLoginTestFile(t, filepath.Join(auth, "history.jsonl"), "private-login-history")
			if err := complete(nil); err != nil {
				t.Fatal(err)
			}
			assertLoginTestFile(t, filepath.Join(shared, "auth.json"), "new-synthetic")
			if entries, err := os.ReadDir(shared); err != nil || len(entries) != 1 || entries[0].Name() != "auth.json" {
				t.Fatalf("login published non-credential state: %v %v", entries, err)
			}
			_, next, _, check, err := (Config{AuthSource: shared, Runtime: filepath.Join(t.TempDir(), "review")}).IsolatedInvocationRuntime(Codex)
			if err != nil {
				t.Fatal(err)
			}
			assertLoginTestFile(t, filepath.Join(next, "auth.json"), "new-synthetic")
			if _, err := os.Stat(filepath.Join(next, "history.jsonl")); !os.IsNotExist(err) {
				t.Fatal("login history leaked into review")
			}
			// Native review refresh still writes directly into the canonical store.
			writeLoginTestFile(t, filepath.Join(next, "auth.json"), "refreshed-synthetic")
			if err := check(t.Context(), true); err != nil {
				t.Fatal(err)
			}
			assertLoginTestFile(t, filepath.Join(shared, "auth.json"), "refreshed-synthetic")
		})
	}
}

func TestCodexFailedLoginNeverPublishes(t *testing.T) {
	for _, nativeErr := range []error{errors.New("native login failed"), context.Canceled, context.DeadlineExceeded} {
		t.Run(nativeErr.Error(), func(t *testing.T) {
			shared := t.TempDir()
			writeLoginTestFile(t, filepath.Join(shared, "auth.json"), "existing-synthetic")
			_, auth, complete, err := (Config{AuthSource: shared, Runtime: filepath.Join(t.TempDir(), "login")}).LoginRuntime(Codex)
			if err != nil {
				t.Fatal(err)
			}
			writeLoginTestFile(t, filepath.Join(auth, "auth.json"), "incomplete-synthetic")
			if err := complete(nativeErr); !errors.Is(err, nativeErr) {
				t.Fatalf("native error lost: %v", err)
			}
			assertLoginTestFile(t, filepath.Join(shared, "auth.json"), "existing-synthetic")
		})
	}
}

func TestCodexLoginRejectsUnsafeOrAbsentCredentials(t *testing.T) {
	for _, kind := range []string{"missing", "empty", "symlink", "directory", "oversized", "destination-directory"} {
		t.Run(kind, func(t *testing.T) {
			shared := t.TempDir()
			writeLoginTestFile(t, filepath.Join(shared, "auth.json"), "existing-synthetic")
			_, auth, complete, err := (Config{AuthSource: shared, Runtime: filepath.Join(t.TempDir(), "login")}).LoginRuntime(Codex)
			if err != nil {
				t.Fatal(err)
			}
			candidate := filepath.Join(auth, "auth.json")
			outside := filepath.Join(t.TempDir(), "outside")
			writeLoginTestFile(t, outside, "outside-synthetic")
			switch kind {
			case "empty":
				writeLoginTestFile(t, candidate, "")
			case "symlink":
				err = os.Symlink(outside, candidate)
			case "directory":
				err = os.Mkdir(candidate, 0700)
			case "oversized":
				err = os.WriteFile(candidate, make([]byte, maxCredentialBytes+1), 0600)
			case "destination-directory":
				writeLoginTestFile(t, candidate, "new-synthetic")
				if err := os.Remove(filepath.Join(shared, "auth.json")); err != nil {
					t.Fatal(err)
				}
				err = os.Mkdir(filepath.Join(shared, "auth.json"), 0700)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := complete(nil); err == nil {
				t.Fatal("unsafe login reported success")
			}
			assertLoginTestFile(t, outside, "outside-synthetic")
			if kind != "destination-directory" {
				assertLoginTestFile(t, filepath.Join(shared, "auth.json"), "existing-synthetic")
			}
		})
	}
}

func TestExistingCodexReaderDoesNotUndoNewLogin(t *testing.T) {
	shared := t.TempDir()
	writeLoginTestFile(t, filepath.Join(shared, "auth.json"), "existing-synthetic")
	_, auth, _, check, err := (Config{AuthSource: shared, Runtime: filepath.Join(t.TempDir(), "review")}).IsolatedInvocationRuntime(Codex)
	if err != nil {
		t.Fatal(err)
	}
	_, login, complete, err := (Config{AuthSource: shared, Runtime: filepath.Join(t.TempDir(), "login")}).LoginRuntime(Codex)
	if err != nil {
		t.Fatal(err)
	}
	writeLoginTestFile(t, filepath.Join(login, "auth.json"), "new-synthetic")
	if err := complete(nil); err != nil {
		t.Fatal(err)
	}
	assertLoginTestFile(t, filepath.Join(auth, "auth.json"), "new-synthetic")
	if err := check(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	assertLoginTestFile(t, filepath.Join(shared, "auth.json"), "new-synthetic")
}

func TestAntigravityAtomicLoginPublication(t *testing.T) {
	for _, rel := range CredentialRelPaths(Antigravity) {
		for _, failed := range []bool{false, true} {
			t.Run(rel+map[bool]string{false: "/success", true: "/failure"}[failed], func(t *testing.T) {
				shared := t.TempDir()
				if err := os.MkdirAll(filepath.Dir(filepath.Join(shared, rel)), 0700); err != nil {
					t.Fatal(err)
				}
				writeLoginTestFile(t, filepath.Join(shared, rel), "old-synthetic")
				_, auth, complete, err := (Config{AuthSource: shared, Runtime: filepath.Join(t.TempDir(), "login")}).LoginRuntime(Antigravity)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := os.Lstat(filepath.Join(auth, rel)); !os.IsNotExist(err) {
					t.Fatal("login inherited shared credential")
				}
				if err := os.MkdirAll(filepath.Dir(filepath.Join(auth, rel)), 0700); err != nil {
					t.Fatal(err)
				}
				candidate := filepath.Join(auth, "native.tmp")
				writeLoginTestFile(t, candidate, "new-synthetic")
				if err := os.Rename(candidate, filepath.Join(auth, rel)); err != nil {
					t.Fatal(err)
				}
				writeLoginTestFile(t, filepath.Join(auth, "history.json"), "private")
				assertLoginTestFile(t, filepath.Join(shared, rel), "old-synthetic")
				if failed {
					failure := errors.New("login failed")
					if !errors.Is(complete(failure), failure) {
						t.Fatal("lost failure")
					}
					assertLoginTestFile(t, filepath.Join(shared, rel), "old-synthetic")
					return
				}
				if err := complete(nil); err != nil {
					t.Fatal(err)
				}
				_, next, _, check, err := (Config{AuthSource: shared, Runtime: filepath.Join(t.TempDir(), "review")}).IsolatedInvocationRuntime(Antigravity)
				if err != nil {
					t.Fatal(err)
				}
				assertLoginTestFile(t, filepath.Join(next, rel), "new-synthetic")
				if err := check(t.Context(), true); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(filepath.Join(shared, "history.json")); !os.IsNotExist(err) {
					t.Fatal("private history published")
				}
			})
		}
	}
}

func TestAntigravityLoginReplacesAlternateCredentialLayout(t *testing.T) {
	paths := CredentialRelPaths(Antigravity)
	if len(paths) != 2 {
		t.Fatalf("rel paths=%v", paths)
	}
	for _, oldRel := range paths {
		for _, newRel := range paths {
			if oldRel == newRel {
				continue
			}
			t.Run(oldRel+"->"+newRel, func(t *testing.T) {
				shared := t.TempDir()
				if err := os.MkdirAll(filepath.Dir(filepath.Join(shared, oldRel)), 0700); err != nil {
					t.Fatal(err)
				}
				writeLoginTestFile(t, filepath.Join(shared, oldRel), "old-synthetic")
				_, auth, complete, err := (Config{AuthSource: shared, Runtime: filepath.Join(t.TempDir(), "login")}).LoginRuntime(Antigravity)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(filepath.Join(auth, newRel)), 0700); err != nil {
					t.Fatal(err)
				}
				writeLoginTestFile(t, filepath.Join(auth, newRel), "new-synthetic")
				if err := complete(nil); err != nil {
					t.Fatal(err)
				}
				assertLoginTestFile(t, filepath.Join(shared, newRel), "new-synthetic")
				if _, err := os.Lstat(filepath.Join(shared, oldRel)); !os.IsNotExist(err) {
					t.Fatal("previous credential layout remained")
				}
				if strings.ContainsRune(oldRel, os.PathSeparator) {
					if _, err := os.Lstat(filepath.Dir(filepath.Join(shared, oldRel))); !os.IsNotExist(err) {
						t.Fatal("empty previous credential directory remained")
					}
				}
				_, next, _, check, err := (Config{AuthSource: shared, Runtime: filepath.Join(t.TempDir(), "review")}).IsolatedInvocationRuntime(Antigravity)
				if err != nil {
					t.Fatal(err)
				}
				assertLoginTestFile(t, filepath.Join(next, newRel), "new-synthetic")
				appData := next
				if nested := filepath.Join(next, "antigravity-cli"); isDir(nested) {
					appData = nested
				}
				assertLoginTestFile(t, filepath.Join(appData, antigravityOAuthTokenName), "new-synthetic")
				if newRel == antigravityOAuthTokenName && appData != next {
					t.Fatal("review still preferred the previous nested credential layout")
				}
				if err := check(t.Context(), true); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func writeLoginTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func assertLoginTestFile(t *testing.T, path, want string) {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil || string(body) != want {
		t.Fatalf("unexpected synthetic credential file: %v", err)
	}
}

func TestGrokLoginUsesPrivateCandidateAndPublishesOnlySuccess(t *testing.T) {
	shared := t.TempDir()
	writeLoginTestFile(t, filepath.Join(shared, "auth.json"), "saved-account")
	for _, nativeErr := range []error{errors.New("native login failed"), context.Canceled, context.DeadlineExceeded} {
		t.Run(nativeErr.Error(), func(t *testing.T) {
			_, auth, complete, err := (Config{AuthSource: shared, Runtime: filepath.Join(t.TempDir(), "login")}).LoginRuntime(Grok)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(filepath.Join(auth, "auth.json")); !os.IsNotExist(err) {
				t.Fatal("Grok login received the saved credential")
			}
			// A failed or cancelled login may truncate or partly write its file.
			writeLoginTestFile(t, filepath.Join(auth, "auth.json"), "partial")
			if err := complete(nativeErr); !errors.Is(err, nativeErr) {
				t.Fatalf("native login failure lost: %v", err)
			}
			assertLoginTestFile(t, filepath.Join(shared, "auth.json"), "saved-account")
		})
	}
	t.Run("success-without-candidate", func(t *testing.T) {
		_, _, complete, err := (Config{AuthSource: shared, Runtime: filepath.Join(t.TempDir(), "login")}).LoginRuntime(Grok)
		if err != nil {
			t.Fatal(err)
		}
		if err := complete(nil); Classify(err) != AuthenticationRequired {
			t.Fatalf("login without a credential was accepted: %v", err)
		}
		assertLoginTestFile(t, filepath.Join(shared, "auth.json"), "saved-account")
	})
	t.Run("success", func(t *testing.T) {
		_, auth, complete, err := (Config{AuthSource: shared, Runtime: filepath.Join(t.TempDir(), "login")}).LoginRuntime(Grok)
		if err != nil {
			t.Fatal(err)
		}
		writeLoginTestFile(t, filepath.Join(auth, "auth.json"), "new-account")
		writeLoginTestFile(t, filepath.Join(auth, "session.log"), "private")
		if err := complete(nil); err != nil {
			t.Fatal(err)
		}
		assertLoginTestFile(t, filepath.Join(shared, "auth.json"), "new-account")
		if _, err := os.Stat(filepath.Join(shared, "session.log")); !os.IsNotExist(err) {
			t.Fatal("login published private native state")
		}
	})
}

func TestGrokLoginCannotPublishAfterDisconnectBetweenPinAndCompletion(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	writeLoginTestFile(t, filepath.Join(root, "auth.json"), "saved-account")
	pinned, err := ResolveCredentials(root)
	if err != nil {
		t.Fatal(err)
	}
	_, auth, complete, err := (Config{AuthSource: pinned, Runtime: filepath.Join(t.TempDir(), "login")}).LoginRuntime(Grok)
	if err != nil {
		t.Fatal(err)
	}
	writeLoginTestFile(t, filepath.Join(auth, "auth.json"), "stale-approval")
	if err := DisconnectCredentials(ctx, Grok, root); err != nil {
		t.Fatal(err)
	}
	current, _ := ResolveCredentials(root)
	if err := CurrentCredentials(ctx, root, pinned, func() error { return complete(nil) }); Classify(err) != AuthenticationRequired {
		t.Fatalf("stale login published after disconnect: %v", err)
	}
	for _, dir := range []string{pinned, current} {
		if HasRequiredCredentials(Grok, dir) {
			t.Fatalf("stale login credential reached %s", dir)
		}
	}
}
