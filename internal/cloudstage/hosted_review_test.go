package cloudstage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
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
	if err := prepare.PackCheckoutContext(t.Context(), repo, filepath.Join(work, "checkout.tar.gz")); err != nil {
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
	store := newMemStore()
	size, sum := artifacts.HashBytes(raw)
	result = prepare.Result{Manifest: manifest, ManifestBytes: raw, ManifestSize: size, ManifestSHA256: sum}
	if err := stage.UploadRun(t.Context(), store, "mar-dev-bucket", result, work); err != nil {
		t.Fatal(err)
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

func storedReviewResult(t *testing.T, store *memStore, run, provider, attempt string, reviewerID ...string) manifests.ReviewResult {
	t.Helper()
	keyName := provider
	if len(reviewerID) > 0 {
		keyName = reviewerID[0]
	}
	key, err := artifacts.RunKey(run, manifests.ReviewResultPath(provider, keyName, attempt))
	if err != nil {
		t.Fatal(err)
	}
	result, err := manifests.DecodeReviewResult(store.Objects[key])
	if err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	return result
}

func TestHostedReviewCommitsVerifiedNativeOutput(t *testing.T) {
	store, raw, host := hostedReviewRun(t, nil)
	logs := logbudgettest.Capture(t, "review", logctx.TaskARN, logbudget.TaskARN)
	out, err := Review(context.Background(), raw, host)
	if err != nil || out.Status != StatusRecorded || out.Classification != string(reviewer.Success) {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	result := storedReviewResult(t, store, "abcdefghijklmnop", reviewer.Codex, "codexattempt0001")
	m := result.Manifest
	if m.Outcome != "success" || m.NativeOutput == nil || m.CheckoutIntegrity != "clean" || m.UnverifiedInput() || m.ExecutionEvidence == nil || !m.ExecutionEvidence.Complete {
		t.Fatalf("manifest=%+v", m)
	}
	size, sum := artifacts.HashBytes(result.NativeOutput)
	if size == 0 || size != m.NativeOutput.SizeBytes || sum != m.NativeOutput.SHA256 {
		t.Fatalf("native output %d/%s does not match its manifest identity", size, sum)
	}
	for _, record := range logctxtest.Lines(t, logs.Bytes()) {
		if record["msg"] == "review_completion" || record["msg"] == "stage_timing" {
			t.Fatalf("healthy review summary: %v", record)
		}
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
	records := logctxtest.Capture(t, "cloudstage")
	out, err := Review(context.Background(), raw, host)
	if err != nil || out.Status != StatusRecorded || out.Classification != string(reviewer.InvalidOutput) || out.Phase != "checkout" {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	result := storedReviewResult(t, store, "abcdefghijklmnop", reviewer.Codex, "codexattempt0001")
	m := result.Manifest
	if m.Outcome != "failed" || m.CheckoutIntegrity == "clean" || m.NativeOutput != nil || len(result.NativeOutput) != 0 {
		t.Fatalf("manifest=%+v", m)
	}
	record := logctxtest.OnlyRecord(t, records.Bytes(), "review_completion")
	if record["level"] != "WARN" || record["classification"] != "invalid_output" || record["phase"] != "checkout" {
		t.Fatalf("review_completion=%v", record)
	}
}

// Add stderr before the real fixture CLI's final review without changing the
// wrapper arguments or accepted native text.
type largerReview struct {
	bytes int
	wait  bool
}

func pacedReviewOutput(bytes int, wait bool) largerReview {
	return largerReview{bytes: bytes, wait: wait}
}

func (r largerReview) Run(ctx context.Context, s reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
	script := fmt.Sprintf("line=$(printf '%%16383s' 'screened fixture line'); yes \"$line\" | head -c %d >&2; ", r.bytes)
	if r.wait {
		script += "exec sleep 180"
	} else {
		script += "exec \"$@\""
	}
	s.Args = append([]string{"-c", script, "fixture", s.Path}, s.Args...)
	s.Path = "/bin/sh"
	return (reviewer.NativeRunner{}).Run(ctx, s)
}

func TestHostedReviewSealsOnlyFullPartsBesideResult(t *testing.T) {
	store, raw, host := hostedReviewRun(t, pacedReviewOutput(9<<20, false))
	out, err := Review(t.Context(), raw, host)
	if err != nil || out.Status != StatusRecorded || out.Classification != "success" {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	const step = "runs/abcdefghijklmnop/review/codex/codex/codexattempt0001/"
	if got := reviewObjectKeys(store); !slices.Equal(got, []string{
		step + "output/000001.gz", step + "output/000002.gz", step + "result.json.gz",
	}) {
		t.Fatalf("Review keys=%v", got)
	}
	result := storedReviewResult(t, store, "abcdefghijklmnop", reviewer.Codex, "codexattempt0001")
	if result.Capture == nil || !result.Capture.Metadata.Complete || result.Capture.DiscardedBytes != 0 || len(result.Capture.Parts) != 2 {
		t.Fatalf("invalid capture inventory: %+v", result.Manifest.ExecutionEvidence)
	}
	var stderr int
	for _, part := range result.Capture.Parts {
		key := step + "output/" + agentoutput.PartName(part.Sequence)
		decoded, info, err := agentoutput.DecodeSealedPart(store.Objects[key])
		if err != nil || info != part || info.Bytes != 4<<20 || decoded.Identity != result.Capture.Identity {
			t.Fatalf("part %s: %+v %v", key, info, err)
		}
		for _, record := range decoded.Records {
			if record.Stream == "stderr" {
				stderr += len(record.Data)
			}
		}
	}
	final, info, err := agentoutput.DecodeSealedPart(result.Capture.FinalPart)
	if err != nil || info.Sequence != 3 || info.Bytes >= 4<<20 {
		t.Fatalf("final part %+v: %v", info, err)
	}
	for _, record := range final.Records {
		if record.Stream == "stderr" {
			stderr += len(record.Data)
		}
	}
	if stderr != 9<<20 {
		t.Fatalf("captured stderr=%d bytes", stderr)
	}
	t.Logf("large one-reviewer fixture wrote %d objects: %s", len(reviewObjectKeys(store)), strings.Join(reviewObjectKeys(store), ", "))
}

func reviewObjectKeys(store *memStore) []string {
	var keys []string
	for k := range store.Objects {
		if strings.HasPrefix(k, "runs/abcdefghijklmnop/review/") {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

type cancelOnReviewPart struct {
	*memStore
	stop    context.CancelFunc
	stopped chan<- time.Time
}

func (s cancelOnReviewPart) PutImmutable(ctx context.Context, bucket, key string, data io.Reader, size int64, sum, typ string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := s.memStore.PutImmutable(ctx, bucket, key, data, size, sum, typ)
	// A retry of the same sealed part must still exercise the stop notification.
	if errors.Is(err, artifacts.ErrAlreadyExists) && strings.HasSuffix(key, "/output/000001.gz") {
		err = s.GetVerified(ctx, bucket, key, io.Discard, size, sum)
	}
	if err == nil && strings.HasSuffix(key, "/output/000001.gz") {
		select {
		case s.stopped <- time.Now():
		default:
		}
		s.stop()
	}
	return err
}

func TestHostedReviewOrderlyStopDrainsAndCommits(t *testing.T) {
	store, raw, host := hostedReviewRun(t, pacedReviewOutput(5<<20, true))
	ctx, stop := context.WithTimeout(t.Context(), 2*time.Minute)
	defer stop()
	stopped := make(chan time.Time, 1)
	host.Store = cancelOnReviewPart{store, stop, stopped}
	out, err := Review(ctx, raw, host)
	select {
	case at := <-stopped:
		if elapsed := time.Since(at); elapsed >= 120*time.Second {
			t.Fatalf("stop took %s after the first sealed part", elapsed)
		}
	default:
		t.Fatal("the first sealed part never triggered cancellation")
	}
	if err != nil || out.Status != StatusRecorded || out.Classification != string(reviewer.Cancelled) || !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("orderly stop: %+v %v, context=%v", out, err, ctx.Err())
	}
	result := storedReviewResult(t, store, "abcdefghijklmnop", reviewer.Codex, "codexattempt0001")
	if result.Capture == nil || len(result.Capture.Parts) != 1 || len(result.Capture.FinalPart) == 0 || result.NativeOutput != nil {
		t.Fatalf("capture did not drain: %+v", result.Manifest)
	}
	const step = "runs/abcdefghijklmnop/review/codex/codex/codexattempt0001/"
	if got := reviewObjectKeys(store); !slices.Equal(got, []string{step + "output/000001.gz", step + "result.json.gz"}) {
		t.Fatalf("Review keys=%v", got)
	}
}

func TestCancelOnReviewPartAllowsRepeatedWrites(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := make(chan time.Time, 1)
	store := cancelOnReviewPart{newMemStore(), cancel, stopped}
	data := "part"
	size, sum := artifacts.HashBytes([]byte(data))
	write := func() error {
		return store.PutImmutable(t.Context(), "test-bucket", "capture/output/000001.gz", strings.NewReader(data), size, sum, "application/gzip")
	}
	if err := write(); err != nil || ctx.Err() != context.Canceled {
		t.Fatalf("initial upload error=%v cancellation=%v", err, ctx.Err())
	}
	defer func() { <-stopped }()
	done := make(chan error, 1)
	go func() { done <- write() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second upload blocked while the stop notification was unread")
	}
}
