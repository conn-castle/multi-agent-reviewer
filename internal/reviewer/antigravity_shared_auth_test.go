package reviewer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// antigravityLayouts are the durable credential layouts Antigravity accepts:
// the flat token, and the same token nested under antigravity-cli.
var antigravityLayouts = map[string][]string{
	"flat":   {antigravityOAuthTokenName},
	"nested": {antigravityOAuthTokenName, filepath.Join("antigravity-cli", antigravityOAuthTokenName)},
}

func seedAntigravityAuth(t *testing.T, durable string, rels []string) {
	t.Helper()
	for _, rel := range rels {
		path := filepath.Join(durable, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(`{"token":"seed-synthetic"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// A native failure and a redirected credential are both reported: the native
// failure stays primary and the credential failure is a secondary failure.
func TestAntigravityJoinsNativeAndCredentialFailures(t *testing.T) {
	req, root := testRequest(t)
	bin := filepath.Join(root, "agy")
	script := "#!/bin/sh\nln -sf /etc/passwd \"$JETSKI_APP_DATA_DIR/antigravity-oauth-token\" && exit 2\n"
	requireAuthSuccess(t, os.WriteFile(bin, []byte(script), 0700))
	adapter := testAdapter(t, Antigravity, Config{Binary: bin, AuthSource: filepath.Join(root, "auth"), Runtime: filepath.Join(root, "runtime")})
	err := adapter.Review(context.Background(), req)
	var primary *Error
	if !errors.As(err, &primary) || primary.Classification != NativeFailed || primary.Reason != "native_exit_nonzero" || primary.ExitCode == nil || *primary.ExitCode != 2 {
		t.Fatalf("primary=%+v err=%v", primary, err)
	}
	secondary := SecondaryFailures(err)
	if len(secondary) != 1 || secondary[0].Classification != LaunchFailed || secondary[0].Phase != "auth-source" {
		t.Fatalf("secondary=%+v", secondary)
	}
	summary := FailureSummary(err)
	if !strings.Contains(summary, "the provider's tool stopped with an error") || !strings.Contains(summary, "could not confirm that this provider's updated sign-in was saved") {
		t.Fatalf("summary=%q", summary)
	}
}

type antigravityRefreshRunner struct {
	ready chan struct{}
	value string
}

func (r antigravityRefreshRunner) Run(ctx context.Context, spec ProcessSpec) (ProcessResult, error) {
	home := envValue(spec, "JETSKI_APP_DATA_DIR")
	token := filepath.Join(home, antigravityOAuthTokenName)
	if _, err := os.Stat(filepath.Join(home, "prior-session")); !os.IsNotExist(err) {
		return ProcessResult{}, fmt.Errorf("private state was inherited")
	}
	if err := os.WriteFile(filepath.Join(home, "prior-session"), []byte("this review only"), 0o600); err != nil {
		return ProcessResult{}, err
	}
	if body, err := os.ReadFile(token); err != nil || string(body) != `{"token":"seed-synthetic"}` {
		return ProcessResult{}, fmt.Errorf("review started with the wrong token: %v", err)
	}
	if err := atomicReplaceFile(token, []byte(r.value), 0o600, nil); err != nil {
		return ProcessResult{}, err
	}
	// Rendezvous after both renames so the reviews race to save.
	select {
	case r.ready <- struct{}{}:
	case <-r.ready:
	case <-ctx.Done():
		return ProcessResult{}, ctx.Err()
	}
	return ProcessResult{Stdout: []byte(recoveryStream(recoveryConversation, "SUCCESS", "native review\n", ""))}, nil
}

func TestConcurrentAntigravityReviewsShareCredentialsButNotSessionState(t *testing.T) {
	for layout, rels := range antigravityLayouts {
		t.Run(layout, func(t *testing.T) {
			durable := t.TempDir()
			seedAntigravityAuth(t, durable, rels)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ready := make(chan struct{})
			results := make(chan error, 2)
			for i := 0; i < 2; i++ {
				req, _ := testRequest(t)
				runner := antigravityRefreshRunner{ready, fmt.Sprint(i)}
				adapter := AntigravityReviewer{Config: Config{Binary: "/bin/true", AuthSource: durable, Runtime: t.TempDir(), Runner: runner}}
				go func() { results <- adapter.Review(ctx, req) }()
			}
			// Both completions and the next review must see the same winner.
			written := rels[len(rels)-1]
			var first string
			for i := 0; i < 2; i++ {
				requireAuthSuccess(t, <-results)
				body, err := os.ReadFile(filepath.Join(durable, written))
				requireAuthSuccess(t, err)
				if i == 0 {
					first = string(body)
				}
				if (first != "0" && first != "1") || string(body) != first {
					t.Fatalf("saved %q, then %q", first, body)
				}
			}
			runtime := filepath.Join(t.TempDir(), "link") // A symlinked runtime directory is allowed.
			requireAuthSuccess(t, os.Symlink(t.TempDir(), runtime))
			_, auth, _, check, err := (Config{AuthSource: durable, Runtime: runtime}).IsolatedInvocationRuntime(Antigravity)
			requireAuthSuccess(t, err)
			assertLoginTestFile(t, filepath.Join(auth, written), first)
			writeLoginTestFile(t, filepath.Join(auth, written), "next")
			requireAuthSuccess(t, check())
			assertLoginTestFile(t, filepath.Join(durable, written), "next")
			var names []string
			_ = filepath.WalkDir(durable, func(path string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() && d.Name() != ".mar-lock" {
					rel, _ := filepath.Rel(durable, path)
					names = append(names, rel)
				}
				return nil
			})
			if len(names) != len(rels) {
				t.Fatalf("non-auth state persisted in shared storage: %v", names)
			}
		})
	}
}

func TestAntigravityDualLayoutAuthoritativeResolution(t *testing.T) {
	nestedRel := filepath.Join(antigravityProfileDir, antigravityOAuthTokenName)
	for _, breakNested := range []string{"deleted", "truncated"} {
		t.Run("broken-nested/"+breakNested, func(t *testing.T) {
			durable := t.TempDir()
			seedAntigravityAuth(t, durable, antigravityLayouts["nested"])
			_, _, _, check, err := (Config{AuthSource: durable, Runtime: t.TempDir()}).IsolatedInvocationRuntime(Antigravity)
			requireAuthSuccess(t, err)
			nested := filepath.Join(durable, nestedRel)
			if breakNested == "deleted" {
				requireAuthSuccess(t, os.Remove(nested))
			} else {
				writeLoginTestFile(t, nested, "")
			}
			if err := check(); Classify(err) != AuthenticationRequired {
				t.Fatalf("check=%v, want %s", err, AuthenticationRequired)
			}
			if HasRequiredCredentials(Antigravity, durable) {
				t.Fatal("HasRequiredCredentials accepted flat fallback for broken nested profile")
			}
			if digest, err := CredentialDigest(Antigravity, durable); err != nil || digest != "" {
				t.Fatalf("digest=%q err=%v, want empty", digest, err)
			}
		})
	}

	for _, tc := range []struct {
		name, fromRel, toRel string
		refresh              bool
	}{
		{"nested-to-flat-no-refresh", nestedRel, antigravityOAuthTokenName, false},
		{"nested-to-flat-refresh", nestedRel, antigravityOAuthTokenName, true},
		{"flat-to-nested-no-refresh", antigravityOAuthTokenName, nestedRel, false},
		{"flat-to-nested-refresh", antigravityOAuthTokenName, nestedRel, true},
	} {
		t.Run("layout-switch/"+tc.name, func(t *testing.T) {
			durable := t.TempDir()
			seedAntigravityAuth(t, durable, []string{tc.fromRel})
			_, auth, _, check, err := (Config{AuthSource: durable, Runtime: t.TempDir()}).IsolatedInvocationRuntime(Antigravity)
			requireAuthSuccess(t, err)
			_, login, complete, err := (Config{AuthSource: durable, Runtime: t.TempDir()}).LoginRuntime(Antigravity)
			requireAuthSuccess(t, err)
			requireAuthSuccess(t, os.MkdirAll(filepath.Dir(filepath.Join(login, tc.toRel)), 0o700))
			writeLoginTestFile(t, filepath.Join(login, tc.toRel), "new-account")
			requireAuthSuccess(t, complete(nil))
			if tc.refresh {
				requireAuthSuccess(t, atomicReplaceFile(filepath.Join(auth, tc.fromRel), []byte("refreshed-old"), 0o600, nil))
			}
			requireAuthSuccess(t, check())
			assertLoginTestFile(t, filepath.Join(durable, tc.toRel), "new-account")
			if _, err := os.Lstat(filepath.Join(durable, tc.fromRel)); !os.IsNotExist(err) {
				t.Fatalf("old layout reappeared: %v", err)
			}
		})
	}

	for _, flatState := range []string{"missing", "empty"} {
		t.Run("unused-flat/"+flatState, func(t *testing.T) {
			durable := t.TempDir()
			seedAntigravityAuth(t, durable, []string{nestedRel})
			if flatState == "empty" {
				writeLoginTestFile(t, filepath.Join(durable, antigravityOAuthTokenName), "")
			}
			_, auth, _, check, err := (Config{AuthSource: durable, Runtime: t.TempDir()}).IsolatedInvocationRuntime(Antigravity)
			requireAuthSuccess(t, err)
			if flatState == "empty" {
				writeLoginTestFile(t, filepath.Join(auth, antigravityOAuthTokenName), "")
			}
			requireAuthSuccess(t, atomicReplaceFile(filepath.Join(auth, nestedRel), []byte("refreshed-nested"), 0o600, nil))
			requireAuthSuccess(t, check())
			assertLoginTestFile(t, filepath.Join(durable, nestedRel), "refreshed-nested")
		})
	}

	for _, tc := range []struct {
		name, unrelated, wantRel string
	}{
		{"deleted-nested", "", antigravityOAuthTokenName},
		{"unrelated-nested-file", filepath.Join(antigravityProfileDir, "note.txt"), nestedRel},
	} {
		t.Run("reconnect-flat/"+tc.name, func(t *testing.T) {
			durable := t.TempDir()
			requireAuthSuccess(t, os.MkdirAll(filepath.Join(durable, antigravityProfileDir), 0o700))
			if tc.unrelated != "" {
				writeLoginTestFile(t, filepath.Join(durable, tc.unrelated), "keep-me")
			}
			_, login, complete, err := (Config{AuthSource: durable, Runtime: t.TempDir()}).LoginRuntime(Antigravity)
			requireAuthSuccess(t, err)
			writeLoginTestFile(t, filepath.Join(login, antigravityOAuthTokenName), "reconnected")
			requireAuthSuccess(t, CurrentCredentials(t.Context(), durable, durable, func() error { return complete(nil) }))
			if got := CredentialRelPath(Antigravity, durable); got != tc.wantRel || !HasRequiredCredentials(Antigravity, durable) {
				t.Fatalf("rel=%q has=%v want=%q", got, HasRequiredCredentials(Antigravity, durable), tc.wantRel)
			}
			assertLoginTestFile(t, filepath.Join(durable, tc.wantRel), "reconnected")
			if tc.unrelated != "" {
				assertLoginTestFile(t, filepath.Join(durable, tc.unrelated), "keep-me")
				if _, err := os.Lstat(filepath.Join(durable, antigravityOAuthTokenName)); !os.IsNotExist(err) {
					t.Fatalf("flat shadow remained: %v", err)
				}
			} else if _, err := os.Lstat(filepath.Join(durable, antigravityProfileDir)); !os.IsNotExist(err) {
				t.Fatalf("empty nested dir remained: %v", err)
			}
			_, auth, _, check, err := (Config{AuthSource: durable, Runtime: t.TempDir()}).IsolatedInvocationRuntime(Antigravity)
			requireAuthSuccess(t, err)
			assertLoginTestFile(t, filepath.Join(auth, tc.wantRel), "reconnected")
			requireAuthSuccess(t, check())
		})
	}

	t.Run("concurrent-layout-switch", func(t *testing.T) {
		durable := t.TempDir()
		seedAntigravityAuth(t, durable, []string{antigravityOAuthTokenName})
		_, _, _, nonRefreshCheck, err := (Config{AuthSource: durable, Runtime: t.TempDir()}).IsolatedInvocationRuntime(Antigravity)
		requireAuthSuccess(t, err)
		_, refreshAuth, _, refreshCheck, err := (Config{AuthSource: durable, Runtime: t.TempDir()}).IsolatedInvocationRuntime(Antigravity)
		requireAuthSuccess(t, err)
		loginRuntime, probeRuntime := t.TempDir(), t.TempDir()

		done := make(chan struct{})
		errs := make(chan error, 1)
		go func() {
			defer close(done)
			for i := 0; i < 40; i++ {
				targetRel := nestedRel
				if i%2 == 1 {
					targetRel = antigravityOAuthTokenName
				}
				_, login, complete, err := (Config{AuthSource: durable, Runtime: loginRuntime}).LoginRuntime(Antigravity)
				if err != nil {
					errs <- err
					return
				}
				if err := os.MkdirAll(filepath.Dir(filepath.Join(login, targetRel)), 0o700); err != nil {
					errs <- err
					return
				}
				if err := os.WriteFile(filepath.Join(login, targetRel), []byte(fmt.Sprintf("account-%d", i)), 0o600); err != nil {
					errs <- err
					return
				}
				if err := CurrentCredentials(t.Context(), durable, durable, func() error { return complete(nil) }); err != nil {
					errs <- err
					return
				}
			}
		}()

		var probeErr error
		for iter := 0; probeErr == nil; iter++ {
			select {
			case <-done:
				goto finished
			default:
			}
			if err := nonRefreshCheck(); err != nil {
				probeErr = fmt.Errorf("non-refreshing check failed during layout switch: %w", err)
			} else if err := atomicReplaceFile(filepath.Join(refreshAuth, antigravityOAuthTokenName), []byte(fmt.Sprintf("refreshed-%d", iter)), 0o600, nil); err != nil {
				probeErr = err
			} else if err := refreshCheck(); err != nil {
				probeErr = fmt.Errorf("refreshing check failed during layout switch: %w", err)
			} else if _, _, _, check, err := (Config{AuthSource: durable, Runtime: probeRuntime}).IsolatedInvocationRuntime(Antigravity); err != nil {
				probeErr = fmt.Errorf("shareCredentials failed during layout switch: %w", err)
			} else if err := check(); err != nil {
				probeErr = fmt.Errorf("new invocation check failed during layout switch: %w", err)
			}
		}
	finished:
		<-done
		select {
		case err := <-errs:
			t.Fatal(err)
		default:
		}
		if probeErr != nil {
			t.Fatal(probeErr)
		}
	})
}
