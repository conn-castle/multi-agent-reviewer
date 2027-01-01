package reviewer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
)

type sharedAuthRunner struct {
	ready   *sync.WaitGroup
	rotated chan struct{}
	writer  bool
}

func (r sharedAuthRunner) Run(ctx context.Context, spec ProcessSpec) (ProcessResult, error) {
	auth := envValue(spec, "GROK_AUTH_PATH")
	private := envValue(spec, "GROK_HOME")
	if _, err := os.Stat(filepath.Join(private, "prior-session")); !os.IsNotExist(err) {
		return ProcessResult{}, fmt.Errorf("private state was inherited")
	}
	if err := os.WriteFile(filepath.Join(private, "prior-session"), []byte("this review only"), 0600); err != nil {
		return ProcessResult{}, err
	}
	r.ready.Done()
	r.ready.Wait()
	if r.writer {
		if err := atomicReplaceFile(auth, []byte(`{"access_token":"renewed-synthetic"}`), 0600, nil); err != nil {
			return ProcessResult{}, err
		}
		close(r.rotated)
	} else {
		select {
		case <-r.rotated:
		case <-ctx.Done():
			return ProcessResult{}, ctx.Err()
		}
		body, err := os.ReadFile(auth)
		if err != nil || string(body) != `{"access_token":"renewed-synthetic"}` {
			return ProcessResult{}, fmt.Errorf("peer could not see shared refresh")
		}
	}
	return ProcessResult{Stdout: []byte(`{"stopReason":"end_turn","text":"native review"}`)}, nil
}

func TestConcurrentReviewsShareCredentialsButNotSessionState(t *testing.T) {
	root := t.TempDir()
	auth := filepath.Join(root, "auth")
	if err := os.Mkdir(auth, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(auth, "auth.json"), []byte(`{"access_token":"old-synthetic"}`), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var ready sync.WaitGroup
	ready.Add(2)
	rotated := make(chan struct{})
	results := make(chan error, 2)
	// Enter both real adapter invocations before allowing either native writer
	// to complete, reproducing the old stale-copy-back ordering.
	for i := 0; i < 2; i++ {
		req, _ := testRequest(t)
		adapter := GrokReviewer{Config: Config{Binary: "/bin/true", AuthSource: auth, Runtime: filepath.Join(root, fmt.Sprint(i)), Runner: sharedAuthRunner{&ready, rotated, i == 0}}}
		go func() { results <- adapter.Review(ctx, req) }()
	}
	for i := 0; i < 2; i++ {
		select {
		case err := <-results:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	body, err := os.ReadFile(filepath.Join(auth, "auth.json"))
	if err != nil || string(body) != `{"access_token":"renewed-synthetic"}` {
		t.Fatalf("stale writeback: %q %v", body, err)
	}
	entries, err := os.ReadDir(auth)
	if err != nil || len(entries) != 1 || entries[0].Name() != "auth.json" {
		t.Fatalf("non-auth state persisted: %v %v", entries, err)
	}
}

func TestLostCredentialLinkFailsEvenWhenOldCredentialStillExists(t *testing.T) {
	root := t.TempDir()
	auth := filepath.Join(root, "auth")
	if err := os.Mkdir(auth, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(auth, "auth.json"), []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	inv, err := openInvocation(Codex, Config{AuthSource: auth, Runtime: filepath.Join(root, "runtime")})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(inv.Auth, "auth.json")); err != nil {
		t.Fatal(err)
	}
	err = inv.checkAuth()
	if err == nil {
		t.Fatal("lost shared credential link was reported as success")
	}
	if Classify(err) != LaunchFailed || !strings.Contains(err.Error(), "could not confirm that this provider's updated sign-in was saved") {
		t.Fatalf("err=%v", err)
	}
	if _, statErr := os.Stat(filepath.Join(auth, "auth.json")); statErr != nil {
		t.Fatal(statErr)
	}
}

func requireAuthSuccess(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestNativeCredentialRefresh(t *testing.T) {
	for _, provider := range []string{Codex, Claude, Antigravity} {
		t.Run(provider, func(t *testing.T) {
			root := t.TempDir()
			requireAuthSuccess(t, DisconnectCredentials(t.Context(), provider, root))
			pinned, err := ResolveCredentials(root)
			requireAuthSuccess(t, err)
			rel := CredentialRelPaths(provider)[0]
			shared := filepath.Join(pinned, rel)
			writeLoginTestFile(t, shared, "seed")
			cfg := Config{AuthSource: pinned, Runtime: t.TempDir()}
			_, auth, _, check, err := cfg.IsolatedInvocationRuntime(provider)
			requireAuthSuccess(t, err)
			token := filepath.Join(auth, rel)
			refresh := func(value string, want Classification, stored string) {
				t.Helper()
				// A native rename detaches a linked credential; MAR's writer refuses to.
				writeLoginTestFile(t, token+".new", value)
				requireAuthSuccess(t, os.Rename(token+".new", token))
				if err := check(t.Context(), true); Classify(err) != want {
					t.Fatalf("got %v, want %s", err, want)
				}
				assertLoginTestFile(t, shared, stored)
			}
			logs := logctxtest.Capture(t, "normalize")
			stageCtx := logctx.With(t.Context(), logctx.Generation, "2", logctx.TaskARN, "arn:aws:ecs:us-east-1:123456789012:task/test/1")
			if provider == Codex {
				writeLoginTestFile(t, shared, "peer")
				refresh("detached", LaunchFailed, "peer")
				if err := check(stageCtx, false); Classify(err) != LaunchFailed {
					t.Fatalf("unconfirmed link check: %v", err)
				}
				if skipped := logctxtest.Records(t, logs.Bytes(), "credential_refresh_save_skipped"); len(skipped) != 0 {
					t.Fatalf("symlink provider logged skipped save: %v", skipped)
				}
				return
			}
			requireAuthSuccess(t, atomicReplaceFile(token, []byte("unconfirmed"), 0600, nil))
			requireAuthSuccess(t, check(stageCtx, false))
			assertLoginTestFile(t, shared, "seed")
			skipped := logctxtest.Records(t, logs.Bytes(), "credential_refresh_save_skipped")
			if len(skipped) != 1 || skipped[0]["level"] != "WARN" || skipped[0]["provider"] != provider || skipped[0]["reason"] != "termination_unconfirmed" || skipped[0]["generation"] != "2" || skipped[0]["task_arn"] == nil {
				t.Fatalf("skipped=%v", skipped)
			}
			refresh("", LaunchFailed, "seed")
			refresh(strings.Repeat("x", maxCredentialBytes+1), LaunchFailed, "seed")
			refresh("mine", Success, "mine")
			refresh("again", Success, "again")
			writeLoginTestFile(t, shared, "peer")
			refresh("again", Success, "peer") // unchanged rewrite
			refresh("late", Success, "peer")

			_, login, complete, err := (Config{AuthSource: pinned, Runtime: t.TempDir()}).LoginRuntime(provider)
			requireAuthSuccess(t, err)
			writeLoginTestFile(t, filepath.Join(login, rel), "new account")
			current, err := complete(t.Context(), nil)
			requireAuthSuccess(t, err)
			shared = filepath.Join(current, rel)
			refresh("previous account", AuthenticationRequired, "new account")
			requireAuthSuccess(t, DisconnectCredentials(t.Context(), provider, root))
			writeLoginTestFile(t, token, "disconnected")
			if err := check(stageCtx, false); Classify(err) != AuthenticationRequired || HasRequiredCredentials(provider, pinned) {
				t.Fatalf("unconfirmed check after disconnect: %v", err)
			}
			if err := check(t.Context(), true); Classify(err) != AuthenticationRequired || HasRequiredCredentials(provider, pinned) {
				t.Fatalf("refresh after disconnect: %v", err)
			}
		})
	}
}

// Two reviews start with the same token and one review's refresh is accepted.
// The other review finishes first, holding what its CLI left behind.
func TestSignedOutCopyCannotReplaceSharedCredential(t *testing.T) {
	const claude, agy = `{"claudeAiOauth":{"accessToken":"%[1]s","refreshToken":"%[1]s"}}`, `{"token":{"access_token":"%[1]s","refresh_token":"%[1]s"}}`
	for _, tc := range []struct{ provider, format, left string }{
		{Claude, claude, fmt.Sprintf(claude, "")}, // Claude 2.1.358 after invalid_grant
		{Claude, claude, `{}`},
		{Antigravity, agy, `{"token":{"access_token":"cut`},
		{Claude, claude, fmt.Sprintf(agy, "other")},
		{Antigravity, agy, fmt.Sprintf(claude, "other")},
	} {
		t.Run(tc.provider+tc.left, func(t *testing.T) {
			durable, rel := t.TempDir(), CredentialRelPaths(tc.provider)[0]
			shared, renewed := filepath.Join(durable, rel), fmt.Sprintf(tc.format, "new")
			writeLoginTestFile(t, shared, fmt.Sprintf(tc.format, "old"))
			start := func(leave string) func(context.Context, bool) error {
				_, auth, _, check, err := (Config{AuthSource: durable, Runtime: t.TempDir()}).IsolatedInvocationRuntime(tc.provider)
				requireAuthSuccess(t, err)
				requireAuthSuccess(t, atomicReplaceFile(filepath.Join(auth, rel), []byte(leave), 0600, nil))
				return check
			}
			accepted, rejected := start(renewed), start(tc.left)
			if err := rejected(t.Context(), true); Classify(err) != LaunchFailed || !errors.Is(err, errCredentialSignedOut) {
				t.Fatalf("signed-out copy: %v", err)
			}
			requireAuthSuccess(t, accepted(t.Context(), true))
			assertLoginTestFile(t, shared, renewed)
		})
	}
}

func TestAntigravityEmptyProfileAndRedirects(t *testing.T) {
	cfg := Config{AuthSource: t.TempDir(), Runtime: t.TempDir()}
	shared := filepath.Join(cfg.AuthSource, antigravityOAuthTokenName)
	writeLoginTestFile(t, shared, "seed")
	profile := filepath.Join(cfg.AuthSource, "antigravity-cli")
	requireAuthSuccess(t, os.Mkdir(profile, 0700))
	if _, _, _, _, err := cfg.IsolatedInvocationRuntime(Antigravity); Classify(err) != AuthenticationRequired {
		t.Fatalf("empty selected profile: %v", err)
	}
	requireAuthSuccess(t, os.Remove(profile))
	_, auth, _, check, err := cfg.IsolatedInvocationRuntime(Antigravity)
	requireAuthSuccess(t, err)
	verify := func(want Classification) {
		t.Helper()
		if err := check(t.Context(), true); Classify(err) != want {
			t.Fatalf("got %v, want %s", err, want)
		}
		assertLoginTestFile(t, shared, "seed")
	}
	verify(Success)
	token := filepath.Join(auth, antigravityOAuthTokenName)
	requireAuthSuccess(t, os.Remove(token))
	requireAuthSuccess(t, os.Symlink(shared, token))
	verify(LaunchFailed)
	requireAuthSuccess(t, os.RemoveAll(auth))
	requireAuthSuccess(t, os.Symlink(cfg.AuthSource, auth))
	verify(LaunchFailed)
}

func TestHostedClaudeEnvironmentAuthDoesNotLinkOrValidateCredentialFiles(t *testing.T) {
	root := t.TempDir()
	auth := filepath.Join(root, "auth")
	if err := os.Mkdir(auth, 0700); err != nil {
		t.Fatal(err)
	}
	inv, err := openInvocation(Claude, Config{AuthSource: auth, Runtime: filepath.Join(root, "runtime"), ClaudeOAuthToken: "synthetic-setup-token"})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(inv.Auth, ".credentials.json")
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("environment auth received a credential link")
	}
	if err := os.WriteFile(path, []byte("native-private-state"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := inv.checkAuth(); err != nil {
		t.Fatalf("native private file affected setup-token auth: %v", err)
	}
	if files, err := os.ReadDir(auth); err != nil || len(files) != 0 {
		t.Fatal("environment auth changed shared storage")
	}
}
