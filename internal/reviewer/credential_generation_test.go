package reviewer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
)

// signIn publishes body as Authenticate does and returns the new generation.
func signIn(t *testing.T, provider, root, pinned, body string) (string, error) {
	t.Helper()
	_, login, validate, publish, err := (Config{AuthSource: pinned, Runtime: t.TempDir()}).LoginRuntime(provider)
	requireAuthSuccess(t, err)
	writeLoginTestFile(t, filepath.Join(login, CredentialRelPaths(provider)[0]), body)
	return CurrentCredentials(t.Context(), provider, root, pinned, func() error { return validate(nil) }, publish)
}

func TestSignInRotatesGenerationForEveryStoredProvider(t *testing.T) {
	for _, provider := range []string{Codex, Grok, Muse, Antigravity} {
		t.Run(provider, func(t *testing.T) {
			account := func(token string) string {
				return `{"providers":{"meta":{"mechanism":"oauth","access_token":"` + token + `"}}}`
			}
			root, rel := t.TempDir(), CredentialRelPaths(provider)[0]
			first, err := signIn(t, provider, root, root, account("first"))
			requireAuthSuccess(t, err)
			second, err := signIn(t, provider, root, first, account("second"))
			requireAuthSuccess(t, err)
			if HasRequiredCredentials(provider, first) {
				t.Fatal("new sign-in left the previous credential")
			}
			// A review still pinned to the first account refreshes its token.
			writeLoginTestFile(t, filepath.Join(first, rel), account("late-refresh"))
			// Another sign-in started before the second one finished.
			if _, err := signIn(t, provider, root, first, account("competing")); Classify(err) != AuthenticationRequired {
				t.Fatalf("competing sign-in: %v", err)
			}
			current, err := ResolveCredentials(root)
			if err != nil || current != second || first == root {
				t.Fatalf("current=%q second=%q err=%v", current, second, err)
			}
			assertLoginTestFile(t, filepath.Join(current, rel), account("second"))
		})
	}
}

func TestFailedSignInKeepsPreviousConnection(t *testing.T) {
	for _, step := range []string{"publish", "activate"} {
		t.Run(step, func(t *testing.T) {
			root := t.TempDir()
			saved, marker := filepath.Join(root, "auth.json"), filepath.Join(root, credentialGenerationFile)
			writeLoginTestFile(t, saved, "saved")
			_, err := CurrentCredentials(t.Context(), Codex, root, root, func() error { return nil }, func(dir string) error {
				writeLoginTestFile(t, filepath.Join(dir, "auth.json"), "new")
				if step == "publish" {
					return errors.New("synthetic failure")
				}
				return os.Mkdir(marker, 0700) // A file cannot replace a directory.
			})
			if err == nil {
				t.Fatal("failed sign-in reported success")
			}
			if step == "activate" {
				requireAuthSuccess(t, os.Remove(marker))
			}
			if current, err := ResolveCredentials(root); err != nil || current != root {
				t.Fatalf("current=%q err=%v", current, err)
			}
			assertLoginTestFile(t, saved, "saved")
			if unused, err := os.ReadDir(filepath.Join(root, credentialGenerationsDir)); err != nil || len(unused) != 0 {
				t.Fatalf("unused generation remains: %v %v", unused, err)
			}
		})
	}
}

func TestFailedSweepDoesNotFailSignIn(t *testing.T) {
	logs := logctxtest.Capture(t, "cloudstage")
	root := t.TempDir()
	first, err := signIn(t, Codex, root, root, "first")
	requireAuthSuccess(t, err)
	link := filepath.Join(filepath.Dir(first), "0123456789abcdef0123456789abcdef")
	requireAuthSuccess(t, os.Symlink(t.TempDir(), link))
	second, err := signIn(t, Codex, root, first, "second")
	requireAuthSuccess(t, err)
	assertLoginTestFile(t, filepath.Join(second, "auth.json"), "second")
	if record := logctxtest.OnlyRecord(t, logs.Bytes(), "retired_credentials_sweep_failed"); record["level"] != "ERROR" || record["provider"] != Codex {
		t.Fatalf("record=%v", record)
	}
	requireAuthSuccess(t, os.Remove(link))
	_, err = signIn(t, Codex, root, second, "third")
	requireAuthSuccess(t, err)
	if HasRequiredCredentials(Codex, first) {
		t.Fatal("the next sign-in did not retry the sweep")
	}
}

func TestDisconnectedCredentialsCannotBeRestoredByOldRefreshOrLogin(t *testing.T) {
	root := t.TempDir()
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "auth.json"), "old-account")
	write(filepath.Join(root, "keep.txt"), "unrelated")
	old, err := ResolveCredentials(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := DisconnectCredentials(context.Background(), Codex, root); err != nil {
		t.Fatal(err)
	}
	current, err := ResolveCredentials(root)
	if err != nil || current == old || HasRequiredCredentials(Codex, current) {
		t.Fatalf("disconnected credentials remain active: %q %v", current, err)
	}
	if _, err := os.Stat(filepath.Join(old, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("old credential was not removed: %v", err)
	}
	// Simulate the atomic refresh of a native process that already held the
	// previous generation. It cannot address a later connection's directory.
	write(filepath.Join(old, "auth.json"), "late-refresh")
	if HasRequiredCredentials(Codex, current) {
		t.Fatal("old refresh restored active credentials")
	}
	if _, err := signIn(t, Codex, root, old, "stale-approval"); Classify(err) != AuthenticationRequired || HasRequiredCredentials(Codex, current) {
		t.Fatalf("stale browser approval published credentials: %v", err)
	}
	current, err = signIn(t, Codex, root, current, "new-account")
	requireAuthSuccess(t, err)
	write(filepath.Join(old, "auth.json"), "late-refresh-again")
	body, err := os.ReadFile(filepath.Join(current, "auth.json"))
	if err != nil || string(body) != "new-account" {
		t.Fatal("old refresh replaced new account")
	}
	if err := DisconnectCredentials(context.Background(), Codex, root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(current, "auth.json")); !os.IsNotExist(err) {
		t.Fatal("second disconnect did not remove current account")
	}
	if _, err := os.Stat(filepath.Join(root, "auth.json")); !os.IsNotExist(err) {
		t.Fatal("second disconnect did not clear refreshed credentials at the root")
	}
	if body, err := os.ReadFile(filepath.Join(root, "keep.txt")); err != nil || string(body) != "unrelated" {
		t.Fatal("disconnect modified unrelated data")
	}
}

func TestCredentialGenerationRejectsUnsafeBindings(t *testing.T) {
	for _, value := range []string{"../outside", "", "abc", "ABCDEF0123456789ABCDEF0123456789"} {
		t.Run(value, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, credentialGenerationFile), []byte(value), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := ResolveCredentials(root); err == nil {
				t.Fatal("unsafe generation accepted")
			}
		})
	}
}

func TestDisconnectSweepsLateWritesInEveryRetiredGeneration(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	exists := func(path string) bool {
		_, err := os.Lstat(path)
		return err == nil
	}
	if err := DisconnectCredentials(ctx, Codex, root); err != nil {
		t.Fatal(err)
	}
	genA, err := ResolveCredentials(root)
	if err != nil {
		t.Fatal(err)
	}
	genA, err = signIn(t, Codex, root, genA, "account-a")
	requireAuthSuccess(t, err)
	write(filepath.Join(genA, "native-state.txt"), "unrelated")
	unrelated := filepath.Join(root, ".mar-generations", "operator-notes")
	if err := os.Mkdir(unrelated, 0700); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(unrelated, "auth.json"), "not a generation")
	// Disconnect A -> B; a review still pinned to A then refreshes into A.
	if err := DisconnectCredentials(ctx, Codex, root); err != nil {
		t.Fatal(err)
	}
	genB, _ := ResolveCredentials(root)
	write(filepath.Join(genA, "auth.json"), "late-refresh-a")
	genB, err = signIn(t, Codex, root, genB, "account-b")
	requireAuthSuccess(t, err)
	write(filepath.Join(genA, "auth.json"), "later-refresh-a")
	// Disconnect B -> C must clean B and the older retired A.
	if err := DisconnectCredentials(ctx, Codex, root); err != nil {
		t.Fatal(err)
	}
	genC, _ := ResolveCredentials(root)
	if genC == genA || genC == genB {
		t.Fatal("disconnect did not create a new generation")
	}
	for _, path := range []string{filepath.Join(genA, "auth.json"), filepath.Join(genB, "auth.json")} {
		if exists(path) {
			t.Fatalf("retired credential survived disconnect: %s", path)
		}
	}
	if !exists(filepath.Join(genA, "native-state.txt")) || !exists(filepath.Join(unrelated, "auth.json")) {
		t.Fatal("disconnect removed data that is not a supported credential in a generation")
	}
}

func TestDisconnectRefusesUnsafeRetiredGeneration(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "auth.json"), []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := DisconnectCredentials(ctx, Codex, root); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, ".mar-generations", "0123456789abcdef0123456789abcdef")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if err := DisconnectCredentials(ctx, Codex, root); err == nil {
		t.Fatal("disconnect followed a generation-named symlink")
	}
	if body, err := os.ReadFile(filepath.Join(outside, "auth.json")); err != nil || string(body) != "outside" {
		t.Fatal("disconnect modified a symlink target")
	}
}

func TestReleaseRetiredCredentialsOnlyCleansNonCurrentPinnedGeneration(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := DisconnectCredentials(ctx, Codex, root); err != nil {
		t.Fatal(err)
	}
	pinned, _ := ResolveCredentials(root)
	write(filepath.Join(pinned, "auth.json"), "connected")
	if err := ReleaseRetiredCredentials(ctx, Codex, root, pinned); err != nil {
		t.Fatal(err)
	}
	if !HasRequiredCredentials(Codex, pinned) {
		t.Fatal("release removed the current connected account")
	}
	if err := DisconnectCredentials(ctx, Codex, root); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(pinned, "auth.json"), "late-refresh")
	if err := ReleaseRetiredCredentials(ctx, Codex, root, pinned); err != nil {
		t.Fatal(err)
	}
	if HasRequiredCredentials(Codex, pinned) {
		t.Fatal("release kept a retired generation's late refresh")
	}
	if err := ReleaseRetiredCredentials(ctx, Codex, root, t.TempDir()); err == nil {
		t.Fatal("release accepted a directory outside the generation store")
	}
}
