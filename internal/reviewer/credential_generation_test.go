package reviewer

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
)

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
	candidate := t.TempDir()
	write(filepath.Join(candidate, "auth.json"), "new-account")
	published := false
	_, err = CurrentCredentials(t.Context(), Codex, old, candidate, nil, func(string) error { published = true; return nil })
	if Classify(err) != AuthenticationRequired || published {
		t.Fatal("stale browser approval published credentials")
	}
	// A blocked sweep must not undo sign-in. The next disconnect retries it.
	logs := logctxtest.Capture(t, "cloudstage")
	link := filepath.Join(root, credentialGenerationsDir, "0123456789abcdef0123456789abcdef")
	requireAuthSuccess(t, os.Symlink(t.TempDir(), link))
	for range 2 { // Rotate the empty generation, then replace an account.
		previous := current
		current, err = CurrentCredentials(t.Context(), Codex, previous, candidate, nil, func(dir string) error {
			return projectCredentials(Codex, candidate, dir, true, nil)
		})
		if err != nil || current == previous || HasRequiredCredentials(Codex, previous) {
			t.Fatalf("sign-in did not replace the previous generation: %v", err)
		}
	}
	if records := logctxtest.Records(t, logs.Bytes(), "retired_credentials_sweep_failed"); len(records) != 2 || records[0]["level"] != "ERROR" || records[0]["provider"] != Codex {
		t.Fatalf("cleanup failures: %v", records)
	}
	requireAuthSuccess(t, os.Remove(link))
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

// EFS can apply the marker rename and still report an error. A read-only store
// makes activation fail; the applied case has already moved the marker.
func TestActivationErrorRemovesOnlyAnInactiveGeneration(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only store")
	}
	for name, applied := range map[string]bool{"applied": true, "not applied": false} {
		t.Run(name, func(t *testing.T) {
			root, candidate := t.TempDir(), t.TempDir()
			seedTestCredentials(t, Codex, root)
			seedTestCredentials(t, Codex, candidate)
			t.Cleanup(func() { _ = os.Chmod(root, 0700) })
			want := root
			published, err := CurrentCredentials(t.Context(), Codex, root, candidate, nil, func(dir string) error {
				if applied {
					want = dir
					requireAuthSuccess(t, activateGeneration(root, dir))
				}
				requireAuthSuccess(t, projectCredentials(Codex, candidate, dir, true, nil))
				return os.Chmod(root, 0500)
			})
			if applied != (err == nil && published == want) {
				t.Fatalf("published=%q err=%v", published, err)
			}
			if active, err := ResolveCredentials(root); err != nil || active != want || !HasRequiredCredentials(Codex, active) {
				t.Fatalf("active=%q want=%q err=%v", active, want, err)
			}
			if dirs, err := os.ReadDir(filepath.Join(root, credentialGenerationsDir)); err != nil || (len(dirs) == 1) != applied {
				t.Fatalf("generations=%v err=%v", dirs, err)
			}
		})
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
	write(filepath.Join(genA, "auth.json"), "account-a")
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
	write(filepath.Join(genB, "auth.json"), "account-b")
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
