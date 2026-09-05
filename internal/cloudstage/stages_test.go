package cloudstage

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

func TestPrepareBoundsWorkAndReturnsMintFailure(t *testing.T) {
	want := errors.New("installation is unavailable")
	raw := []byte(`{"run_id":"abcdefghijklmnop","repository":"acme/widget","pull_number":3,"bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}]}`)
	called := false
	out, err := Prepare(context.Background(), raw, Host{Mint: func(ctx context.Context, owner, repo string, publication bool) (string, error) {
		called = true
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 30*time.Minute || owner != "acme" || repo != "widget" || publication {
			t.Fatal("preparation did not bound a read-only repository token request")
		}
		return "", want
	}})
	if !called || !errors.Is(err, want) || out.Status != StatusFinalizerFailed {
		t.Fatalf("outcome=%+v err=%v called=%v", out, err, called)
	}
}

func TestCreatePrepareWorkDirIsOwnerOnlyAndPreservesCause(t *testing.T) {
	root := t.TempDir()
	dir, err := createPrepareWorkDir(root)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("perm=%o", info.Mode().Perm())
	}
	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocked, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = createPrepareWorkDir(blocked)
	if err == nil || !strings.Contains(err.Error(), "run directory could not be created") {
		t.Fatalf("err=%v", err)
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		t.Fatalf("cause was not preserved: %v", err)
	}
}

func TestCreatePrepareWorkDirRejectsExistingDirectory(t *testing.T) {
	root := t.TempDir()
	existing := filepath.Join(root, "prepare")
	if err := os.Mkdir(existing, 0o755); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(existing)
	if err != nil {
		t.Fatal(err)
	}
	_, err = createPrepareWorkDir(root)
	if err == nil || !errors.Is(err, os.ErrExist) || !strings.Contains(err.Error(), "run directory could not be created") {
		t.Fatalf("err=%v", err)
	}
	after, err := os.Stat(existing)
	if err != nil {
		t.Fatal(err)
	}
	if after.Mode() != before.Mode() {
		t.Fatalf("existing directory was modified: before=%s after=%s", before.Mode(), after.Mode())
	}
}

func TestNormalizeAllFailedSkipsNativeWork(t *testing.T) {
	store := &memStore{objects: map[string][]byte{}}
	manifest := stage.NewProviderManifest("abcdefghijklmnop", "codex", "codexattempt0001", "gpt-5.6-luna", "low", stringsRepeat("a", 64), 1, time.Now().UTC())
	manifest.Outcome = "failed"
	manifest.Classification = string(reviewer.AuthenticationRequired)
	manifest.CompletedAt = manifest.StartedAt
	manifest.CheckoutIntegrity = "unknown"
	body, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	put(store, "runs/abcdefghijklmnop/providers/codex/review/codexattempt0001/manifest.json", body)
	raw := []byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}]}`)
	out, err := Normalize(context.Background(), raw, Host{Store: store})
	if err != nil || out.Status != StatusNoop || len(store.objects) != 1 {
		t.Fatalf("outcome=%+v err=%v objects=%d", out, err, len(store.objects))
	}
}

func TestNormalizeMissingCompletionFailsWithoutWriting(t *testing.T) {
	store := &memStore{objects: map[string][]byte{}}
	raw := []byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","providers":[{"provider":"codex","provider_attempt_id":"codexattempt0001"}]}`)
	out, err := Normalize(context.Background(), raw, Host{Store: store})
	if err == nil || out.Status != StatusFinalizerFailed || len(store.objects) != 0 {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
}

func TestInitFixtureRepoHonorsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := initFixtureRepo(ctx, t.TempDir()); err == nil {
		t.Fatal("canceled context started git")
	}
}

func TestHandoffFailureIsLaunchFailure(t *testing.T) {
	err := HandOffReadableTree(t.TempDir() + "/missing")
	if reviewer.Classify(err) != reviewer.LaunchFailed {
		t.Fatalf("handoff failure misclassified: %v", err)
	}
}
