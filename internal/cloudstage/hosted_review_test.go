package cloudstage

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// buildReviewerFakeCLI builds the reviewer package's fake native CLI.
func buildReviewerFakeCLI(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "fakecli")
	cmd := exec.Command("go", "build", "-o", bin, "./testdata/fakecli")
	cmd.Dir = filepath.Join("..", "reviewer")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fakecli: %v\n%s", err, out)
	}
	return bin
}

// hostedSnapshot retains a verified two-commit run snapshot selecting codex.
func hostedSnapshot(t *testing.T) *memStore {
	t.Helper()
	return hostedSnapshotFor(t, reviewer.Codex, "codexattempt0001")
}

// hostedSnapshotFor retains a verified two-commit run snapshot selecting one
// provider attempt.
func hostedSnapshotFor(t *testing.T, provider, attempt string) *memStore {
	t.Helper()
	ctx := context.Background()
	work := t.TempDir()
	repo := filepath.Join(work, "git")
	// Keep production errors secret-safe while retaining bounded native Git
	// diagnostics for this isolated, credential-free test repository.
	runner := diagnosticGitRunner(t)("")
	base, err := initFixtureRepoWithRunner(ctx, repo, runner)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "README"), []byte("repo reviewed change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		env := []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.test", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.test"}
		out, err := runner(ctx, "git", args, githubcli.RunOpts{Dir: repo, Env: env, ManageProcessGroup: true})
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	git("commit", "--no-gpg-sign", "-am", "reviewed change")
	head := git("rev-parse", "HEAD")
	if err := prepare.PackCheckout(repo, filepath.Join(work, "checkout.tar.gz")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "diff.patch"), []byte(fixtureDiff), 0o600); err != nil {
		t.Fatal(err)
	}
	req := PrepareRequest{RunID: "abcdefghijklmnop", PullNumber: 1, Providers: []ProviderWork{{Provider: provider, ProviderAttemptID: attempt}}}
	result, err := fixturePrepared(req, work, "acme", "widget", head, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	manifest := result.Manifest
	manifest.BaseCommit, manifest.MergeBaseCommit = base, base
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	store := &memStore{objects: map[string][]byte{}}
	put(store, "runs/abcdefghijklmnop/run-manifest.json", raw)
	for _, name := range []string{"checkout.tar.gz", "diff.patch"} {
		body, err := os.ReadFile(filepath.Join(work, name))
		if err != nil {
			t.Fatal(err)
		}
		put(store, "runs/abcdefghijklmnop/"+name, body)
	}
	return store
}

// hostedReviewRun returns a hosted (non-fixture) codex review request over a
// verified snapshot and a host whose native runtime is the fake CLI under
// test directories.
func hostedReviewRun(t *testing.T, runner reviewer.Runner) (*memStore, []byte, Host) {
	t.Helper()
	store := hostedSnapshot(t)
	useTaskWorkRoot(t)
	restoreWritable(t, taskWorkRoot)
	auth := filepath.Join(t.TempDir(), "auth")
	if err := os.MkdirAll(auth, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(auth, "auth.json"), []byte(`{"auth_mode":"test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	binary := buildReviewerFakeCLI(t)
	runtime := filepath.Join(t.TempDir(), "runtime")
	host := Host{
		Store:          store,
		PrepareRuntime: func() error { return nil },
		ReviewerConfig: func(string) (reviewer.Config, error) {
			return reviewer.Config{Binary: binary, AuthSource: auth, Runtime: runtime, Runner: runner}, nil
		},
	}
	req, _ := json.Marshal(ReviewRequest{RunID: "abcdefghijklmnop", Bucket: "mar-dev-bucket", Provider: reviewer.Codex, ProviderAttemptID: "codexattempt0001"})
	return store, req, host
}

func TestHostedReviewCommitsVerifiedNativeOutput(t *testing.T) {
	store, raw, host := hostedReviewRun(t, nil)
	logs := logbudgettest.Capture(t, "review", logctx.TaskARN, logbudget.TaskARN)
	out, err := Review(context.Background(), raw, host)
	if err != nil || out.Status != StatusRecorded || out.Classification != string(reviewer.Success) {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	key, _ := artifacts.AttemptKey("abcdefghijklmnop", reviewer.Codex, "codexattempt0001", "manifest.json")
	m, err := manifests.DecodeProviderAttempt(store.objects[key])
	if err != nil {
		t.Fatal(err)
	}
	if m.Outcome != "success" || m.NativeOutput == nil || m.CheckoutIntegrity != "clean" || m.UnverifiedInput() || m.ExecutionEvidence == nil || !m.ExecutionEvidence.Complete {
		t.Fatalf("manifest=%+v", m)
	}
	nativeKey, _ := artifacts.AttemptKey("abcdefghijklmnop", reviewer.Codex, "codexattempt0001", "native-output")
	size, sum := artifacts.HashBytes(store.objects[nativeKey])
	if size == 0 || size != m.NativeOutput.SizeBytes || sum != m.NativeOutput.SHA256 {
		t.Fatalf("native output %d/%s does not match its manifest identity", size, sum)
	}
	record := onlyRecord(t, decodeLogRecords(t, logs.Bytes()), "review_completion")
	if record["level"] != "INFO" || record["committed"] != true || record["classification"] != "success" || record["evidence_status"] != "complete" {
		t.Fatalf("review_completion=%v", record)
	}
	logbudgettest.Check(t, logbudget.Review, logs.Bytes())
}

// mutatingRunner stands in for a native reviewer that writes into the
// reviewed checkout.
type mutatingRunner struct{}

func (mutatingRunner) Run(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
	if err := os.Chmod(spec.Dir, 0o755); err != nil {
		return reviewer.ProcessResult{}, err
	}
	if err := os.WriteFile(filepath.Join(spec.Dir, "injected.txt"), []byte("mutation\n"), 0o644); err != nil {
		return reviewer.ProcessResult{}, err
	}
	return (reviewer.NativeRunner{}).Run(ctx, spec)
}

func TestHostedReviewRejectsCheckoutMutation(t *testing.T) {
	store, raw, host := hostedReviewRun(t, mutatingRunner{})
	records := captureStageLogs(t)
	out, err := Review(context.Background(), raw, host)
	if err != nil || out.Status != StatusRecorded || out.Classification != string(reviewer.InvalidOutput) || out.Phase != "checkout" {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	nativeKey, _ := artifacts.AttemptKey("abcdefghijklmnop", reviewer.Codex, "codexattempt0001", "native-output")
	if _, ok := store.objects[nativeKey]; ok {
		t.Fatal("output of a checkout-mutating review was retained")
	}
	key, _ := artifacts.AttemptKey("abcdefghijklmnop", reviewer.Codex, "codexattempt0001", "manifest.json")
	m, err := manifests.DecodeProviderAttempt(store.objects[key])
	if err != nil || m.Outcome != "failed" || m.CheckoutIntegrity == "clean" || m.NativeOutput != nil {
		t.Fatalf("manifest=%+v err=%v", m, err)
	}
	record := onlyRecord(t, records(), "review_completion")
	if record["level"] != "ERROR" || record["classification"] != "invalid_output" || record["phase"] != "checkout" {
		t.Fatalf("review_completion=%v", record)
	}
}
