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
			requireAuthSuccess(t, check(t.Context(), true))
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
