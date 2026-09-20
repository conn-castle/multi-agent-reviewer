package reviewpr

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
	"github.com/conn-castle/multi-agent-reviewer/internal/finalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestDockerRunArgsMountsCheckoutWithoutContextOrCloudCredentials(t *testing.T) {
	job := containerrun.Job{
		Provider:   reviewer.Grok,
		Name:       "mar-pr-abcdefghijklmnop-grok",
		Image:      containerrun.ImageName(reviewer.Grok),
		Auth:       "/tmp/auth",
		Checkout:   "/tmp/checkout",
		OutputDir:  "/tmp/output",
		OutputFile: "native-output",
		Base:       strings.Repeat("a", 40),
		Head:       strings.Repeat("b", 40),
		Model:      "grok-4.6",
		Reasoning:  "low",
	}
	args := strings.Join(containerrun.RunArgs(job), "\n")
	for _, leaked := range []string{"--context", ":/context", ":/input", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "GH_TOKEN", "GITHUB_TOKEN", "/.aws", "MAR_DATABASE_URL", "DATABASE_URL", "PGPASSWORD"} {
		if strings.Contains(args, leaked) {
			t.Fatalf("leaked %s", leaked)
		}
	}
	norm := strings.Join(containerrun.NormalizeArgs(containerrun.NormalizeJob{
		Provider:   reviewer.Grok,
		Name:       "mar-norm-abcdefghijklmnop-grok",
		Image:      containerrun.ImageName(reviewer.Codex),
		Auth:       "/tmp/auth",
		InputDir:   "/tmp/input",
		SchemaDir:  "/tmp/schema",
		OutputDir:  "/tmp/output",
		OutputFile: "normalized-output",
		Model:      "gpt-5.6-luna",
		Reasoning:  "low",
	}), "\n")
	for _, leaked := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "GH_TOKEN", "GITHUB_TOKEN", "MAR_DATABASE_URL", "DATABASE_URL", "PGPASSWORD"} {
		if strings.Contains(norm, leaked) {
			t.Fatalf("normalizer leaked %s", leaked)
		}
	}
}

func withHistory(env Env) Env {
	if env.Database == nil {
		env.Database = &testDatabase{}
	}
	if env.Publisher == nil {
		env.Publisher = testPublisher{}
	}
	return env
}

type testDatabase struct {
	mu          sync.Mutex
	records     []postgres.Record
	sawDeadline bool
}

func (*testDatabase) ExistingPublication(context.Context, string) (*postgres.Publication, error) {
	return nil, nil
}

func (db *testDatabase) Record(ctx context.Context, rec postgres.Record) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if _, ok := ctx.Deadline(); ok {
		db.sawDeadline = true
	}
	db.records = append(db.records, rec)
	return nil
}

type testPublisher struct{}

func (testPublisher) Identity(context.Context) (string, error) { return "publisher", nil }

func (testPublisher) FindMarker(context.Context, string, string, int, string) (*postgres.Publication, error) {
	return nil, nil
}

func (testPublisher) Create(_ context.Context, _, _ string, _ int, review finalize.ReviewRequest) (*postgres.Publication, error) {
	return &postgres.Publication{
		ReviewID: 1,
		URL:      "https://github.com/acme/widget/pull/3#pullrequestreview-1",
		Commit:   review.CommitID,
		Login:    "publisher",
	}, nil
}

func TestRunProviderRejectsInvalidAttemptPrefix(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	work := t.TempDir()
	prepared, err := writePrepared(t, prepare.Request{
		Owner:       "acme",
		Name:        "widget",
		PullNumber:  3,
		ReviewerIDs: []string{reviewer.Codex},
		RunID:       "abcdefghijklmnop",
		WorkDir:     work,
	})
	if err != nil {
		t.Fatal(err)
	}
	store := newMemoryStore()
	if err := stage.UploadRun(context.Background(), store, "mar-dev-bucket", prepared, work); err != nil {
		t.Fatal(err)
	}
	attempt := runProvider(context.Background(), Options{RepoRoot: root, Bucket: "mar-dev-bucket"}, Env{
		Store: store,
		Now:   func() time.Time { return time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC) },
		RunContainer: func(context.Context, containerrun.Job) ([]int, error) {
			t.Fatal("container must not start with invalid evidence prefix")
			return nil, nil
		},
	}, Result{RunID: "bad", RunDir: t.TempDir()}, prepared, reviewer.Codex, "codexattempt0001")
	if reviewer.Classify(attempt.Err) != reviewer.InvalidRequest {
		t.Fatalf("class=%s err=%v", reviewer.Classify(attempt.Err), attempt.Err)
	}
	if attempt.Err == nil || !strings.Contains(attempt.Err.Error(), "invalid attempt identity") {
		t.Fatalf("err=%v", attempt.Err)
	}
}

func TestRunProviderKeepsNativeOutputWhenEvidenceMirrorFails(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	work := t.TempDir()
	prepared, err := writePrepared(t, prepare.Request{
		Owner:       "acme",
		Name:        "widget",
		PullNumber:  3,
		ReviewerIDs: []string{reviewer.Codex},
		RunID:       "abcdefghijklmnop",
		WorkDir:     work,
	})
	if err != nil {
		t.Fatal(err)
	}
	store := newMemoryStore()
	store.failContains = "/evidence/"
	if err := stage.UploadRun(context.Background(), store, "mar-dev-bucket", prepared, work); err != nil {
		t.Fatal(err)
	}
	attempt := runProvider(context.Background(), Options{RepoRoot: root, Bucket: "mar-dev-bucket"}, Env{
		Store: store,
		Now:   func() time.Time { return time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC) },
		RunContainer: func(_ context.Context, job containerrun.Job) ([]int, error) {
			if err := os.MkdirAll(filepath.Join(job.OutputDir, "evidence"), 0o700); err != nil {
				return nil, err
			}
			if err := os.WriteFile(filepath.Join(job.OutputDir, "evidence", "index.json"), []byte(`{"version":"execution-evidence.v1","complete":true,"chunks":[]}`), 0o600); err != nil {
				return nil, err
			}
			return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
		},
	}, Result{RunID: "abcdefghijklmnop", RunDir: t.TempDir()}, prepared, reviewer.Codex, "codexattempt0001")
	if reviewer.Classify(attempt.Err) != reviewer.Success || attempt.Manifest.NativeOutput == nil {
		t.Fatalf("evidence mirror discarded native success: class=%s err=%v native=%+v", reviewer.Classify(attempt.Err), attempt.Err, attempt.Manifest.NativeOutput)
	}
	if attempt.Manifest.ExecutionEvidence == nil || attempt.Manifest.ExecutionEvidence.Complete {
		t.Fatalf("missing incomplete evidence: %+v", attempt.Manifest.ExecutionEvidence)
	}
}

func TestRunProviderClassifiesContainerExitWithoutStatus(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	work := t.TempDir()
	prepared, err := writePrepared(t, prepare.Request{
		Owner:       "acme",
		Name:        "widget",
		PullNumber:  3,
		ReviewerIDs: []string{reviewer.Codex},
		RunID:       "abcdefghijklmnop",
		WorkDir:     work,
	})
	if err != nil {
		t.Fatal(err)
	}
	store := newMemoryStore()
	if err := stage.UploadRun(context.Background(), store, "mar-dev-bucket", prepared, work); err != nil {
		t.Fatal(err)
	}
	attempt := runProvider(context.Background(), Options{RepoRoot: root, Bucket: "mar-dev-bucket"}, Env{
		Store: store,
		Now:   func() time.Time { return time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC) },
		RunContainer: func(context.Context, containerrun.Job) ([]int, error) {
			return nil, &containerrun.ExitError{Code: 2}
		},
	}, Result{RunID: "abcdefghijklmnop", RunDir: t.TempDir()}, prepared, reviewer.Codex, "codexattempt0001")
	if reviewer.Classify(attempt.Err) != reviewer.NativeFailed {
		t.Fatalf("class=%s err=%v", reviewer.Classify(attempt.Err), attempt.Err)
	}
	if attempt.Manifest.Failure == "" || strings.Contains(attempt.Manifest.Failure, "inspect correlated") || !strings.Contains(attempt.Manifest.Failure, "exited with code 2") {
		t.Fatalf("failure=%q err=%v", attempt.Manifest.Failure, attempt.Err)
	}
	if attempt.Manifest.ContainerExitCode == nil || *attempt.Manifest.ContainerExitCode != 2 {
		t.Fatalf("container exit=%v", attempt.Manifest.ContainerExitCode)
	}
}

func TestRunRejectsInvalidInjectedID(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root)
	result, err := Run(context.Background(), Options{
		RepoRoot:   root,
		Repository: "acme/widget",
		PullNumber: 3,
		Bucket:     "mar-dev-bucket",
		Providers:  []string{reviewer.Codex},
	}, withHistory(Env{
		Store:      newMemoryStore(),
		Region:     "us-east-1",
		GitHubAuth: func(context.Context) error { return nil },
		NewID:      func() (string, error) { return "not-a-valid-id", nil },
		Printer:    func(string) {},
	}))
	if err == nil || result.RunDir != "" {
		t.Fatalf("invalid id created a run dir err=%v dir=%q", err, result.RunDir)
	}
}

func TestRunConsumesS3NotLocalCopyAndIsolatesSiblings(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex, reviewer.Claude)
	store := newMemoryStore()
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001", "claudeattempt000"}
	var idMu sync.Mutex
	env := Env{
		Store:  store,
		Region: "us-east-1",
		Now:    func() time.Time { return time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC) },
		NewID: func() (string, error) {
			idMu.Lock()
			defer idMu.Unlock()
			id := ids[0]
			ids = ids[1:]
			return id, nil
		},
		GitHubAuth:  func(context.Context) error { return nil },
		BuildImages: func(context.Context, string, []string) error { return nil },
		Prepare: func(_ context.Context, req prepare.Request, _ prepare.Deps) (prepare.Result, error) {
			return writePrepared(t, req)
		},
		RunContainer: func(_ context.Context, job containerrun.Job) ([]int, error) {
			if _, err := os.Stat(filepath.Join(job.Checkout, ".git")); err != nil {
				return nil, err
			}
			if job.Provider == reviewer.Claude {
				return nil, reviewerClass(reviewer.Claude, reviewer.NativeFailed, "docker-wait", "forced sibling failure")
			}
			if err := os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600); err != nil {
				return nil, err
			}
			return nil, nil
		},
		RunNormalize: writeApprovedNormalized,
		Printer:      func(string) {},
	}
	db := &testDatabase{}
	env.Database = db
	env = withHistory(env)
	result, err := Run(context.Background(), Options{
		RepoRoot:   root,
		Repository: "acme/widget",
		PullNumber: 3,
		Bucket:     "mar-dev-bucket",
		Providers:  []string{reviewer.Codex, reviewer.Claude},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil || result.Failed {
		t.Fatalf("recorded sibling failure failed the aggregate: err=%v failed=%v", err, result.Failed)
	}
	if len(result.Attempts) != 2 {
		t.Fatalf("attempts=%d", len(result.Attempts))
	}
	var codex, claude ProviderAttempt
	for _, attempt := range result.Attempts {
		switch attempt.Provider {
		case reviewer.Codex:
			codex = attempt
		case reviewer.Claude:
			claude = attempt
		}
	}
	if reviewer.Classify(codex.Err) != reviewer.Success || codex.Manifest.NativeOutput == nil {
		t.Fatalf("codex=%+v err=%v", codex.Manifest, codex.Err)
	}
	if result.Normalization == nil || reviewer.Classify(result.Normalization.Err) != reviewer.Success {
		t.Fatalf("normalization=%+v", result.Normalization)
	}
	if reviewer.Classify(claude.Err) != reviewer.NativeFailed {
		t.Fatalf("claude class=%s err=%v", reviewer.Classify(claude.Err), claude.Err)
	}
	if result.FinalizerErr != nil || result.Finalization == nil || result.Finalization.Publication == nil {
		t.Fatalf("run was not published: %+v err=%v", result.Finalization, result.FinalizerErr)
	}
	foundManifest := false
	foundBody := false
	store.mu.Lock()
	for key := range store.objects {
		if strings.Contains(key, "/providers/claude/review/") && strings.HasSuffix(key, "/manifest.json") {
			foundManifest = true
		}
		if strings.Contains(key, "/providers/claude/review/") && strings.HasSuffix(key, "/native-output") {
			foundBody = true
		}
	}
	store.mu.Unlock()
	if !foundManifest {
		t.Fatal("failed provider did not upload an attempt manifest")
	}
	if foundBody {
		t.Fatal("failed provider uploaded a native body")
	}
	if !db.sawDeadline {
		t.Fatal("finalization context had no deadline")
	}
	if len(db.records) != 1 {
		t.Fatalf("records=%d", len(db.records))
	}
	rec := db.records[0]
	if rec.Run.GitHubReviewID == nil || *rec.Run.GitHubReviewID != 1 || rec.Run.PublisherLogin != "publisher" {
		t.Fatalf("publication record=%+v", rec.Run)
	}
	if len(rec.Attempts) != 3 {
		t.Fatalf("attempts=%d", len(rec.Attempts))
	}
}

func TestContainerFailureCannotBecomeSuccessFromOutputFile(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	store := newMemoryStore()
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	env := Env{
		Store:  store,
		Region: "us-east-1",
		Now:    func() time.Time { return time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC) },
		NewID: func() (string, error) {
			id := ids[0]
			ids = ids[1:]
			return id, nil
		},
		GitHubAuth:  func(context.Context) error { return nil },
		BuildImages: func(context.Context, string, []string) error { return nil },
		Prepare: func(_ context.Context, req prepare.Request, _ prepare.Deps) (prepare.Result, error) {
			return writePrepared(t, req)
		},
		RunContainer: func(_ context.Context, job containerrun.Job) ([]int, error) {
			if err := os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("apparently useful review\n"), 0o600); err != nil {
				return nil, err
			}
			return nil, &containerrun.ExitError{Code: 137}
		},
		Printer: func(string) {},
	}
	env = withHistory(env)
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex},
	}, env)
	if err != nil || reviewer.Classify(result.Attempts[0].Err) != reviewer.NativeFailed {
		t.Fatalf("container failure became success: result=%+v err=%v", result.Attempts[0], err)
	}
	if result.Attempts[0].Manifest.NativeOutput != nil {
		t.Fatal("failed provider retained a native output")
	}
	if result.Attempts[0].Manifest.ContainerExitCode == nil || *result.Attempts[0].Manifest.ContainerExitCode != 137 {
		t.Fatalf("container exit code was lost: %+v", result.Attempts[0].Manifest)
	}
	if _, ok := store.objects["runs/abcdefghijklmnop/providers/codex/review/codexattempt0001/native-output"]; ok {
		t.Fatal("failed provider uploaded a native output")
	}
	if _, statErr := os.Stat(filepath.Join(result.RunDir, "providers", reviewer.Codex, "output", "native-output")); !os.IsNotExist(statErr) {
		t.Fatal("failed provider left its output in the local run")
	}
}

func TestMutatedCheckoutCannotBecomeSuccessfulAttempt(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	store := newMemoryStore()
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	env := Env{
		Store:  store,
		Region: "us-east-1",
		Now:    func() time.Time { return time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC) },
		NewID: func() (string, error) {
			id := ids[0]
			ids = ids[1:]
			return id, nil
		},
		GitHubAuth:  func(context.Context) error { return nil },
		BuildImages: func(context.Context, string, []string) error { return nil },
		Prepare: func(_ context.Context, req prepare.Request, _ prepare.Deps) (prepare.Result, error) {
			return writePrepared(t, req)
		},
		RunContainer: func(_ context.Context, job containerrun.Job) ([]int, error) {
			if err := os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("apparently useful review\n"), 0o600); err != nil {
				return nil, err
			}
			return nil, os.WriteFile(filepath.Join(job.Checkout, "provider-created-file"), []byte("mutation\n"), 0o600)
		},
		Printer: func(string) {},
	}
	env = withHistory(env)
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex},
	}, env)
	if err != nil || reviewer.Classify(result.Attempts[0].Err) != reviewer.InvalidOutput {
		t.Fatalf("mutated checkout became success: result=%+v err=%v", result.Attempts[0], err)
	}
	if result.Attempts[0].Manifest.CheckoutIntegrity != "mutated" || result.Attempts[0].Manifest.NativeOutput != nil {
		t.Fatalf("mutated attempt manifest=%+v", result.Attempts[0].Manifest)
	}
	if _, ok := store.objects["runs/abcdefghijklmnop/providers/codex/review/codexattempt0001/native-output"]; ok {
		t.Fatal("mutated attempt uploaded a native output")
	}
	if _, statErr := os.Stat(filepath.Join(result.RunDir, "providers", reviewer.Codex, "output", "native-output")); !os.IsNotExist(statErr) {
		t.Fatal("mutated attempt left its output in the local run")
	}
}

func TestRunRejectsCorruptS3ObjectInsteadOfLocalCopy(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	store := newMemoryStore()
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	env := Env{
		Store:  store,
		Region: "us-east-1",
		Now:    func() time.Time { return time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC) },
		NewID: func() (string, error) {
			id := ids[0]
			ids = ids[1:]
			return id, nil
		},
		GitHubAuth:  func(context.Context) error { return nil },
		BuildImages: func(context.Context, string, []string) error { return nil },
		Prepare: func(_ context.Context, req prepare.Request, _ prepare.Deps) (prepare.Result, error) {
			return writePrepared(t, req)
		},
		RunContainer: func(context.Context, containerrun.Job) ([]int, error) {
			t.Fatal("container ran from unverified input")
			return nil, nil
		},
		Printer: func(string) {},
	}
	corrupt := &corruptAfterUpload{inner: store, key: "runs/abcdefghijklmnop/checkout.tar.gz"}
	env.Store = corrupt
	env = withHistory(env)
	result, err := Run(context.Background(), Options{
		RepoRoot:   root,
		Repository: "acme/widget",
		PullNumber: 3,
		Bucket:     "mar-dev-bucket",
		Providers:  []string{reviewer.Codex},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	_ = err
	if reviewer.Classify(result.Attempts[0].Err) != ClassificationArtifactTransfer {
		t.Fatalf("class=%s err=%v", reviewer.Classify(result.Attempts[0].Err), result.Attempts[0].Err)
	}
	if result.Attempts[0].Manifest.NativeOutput != nil {
		t.Fatal("corrupt S3 object produced a native body")
	}
}

func TestCredentialRejectedAttemptKeepsDigestOnly(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	store := newMemoryStore()
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	secret := "token sk-ant-api03-" + strings.Repeat("A", 24)
	env := Env{
		Store:  store,
		Region: "us-east-1",
		Now:    func() time.Time { return time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC) },
		NewID: func() (string, error) {
			id := ids[0]
			ids = ids[1:]
			return id, nil
		},
		GitHubAuth:  func(context.Context) error { return nil },
		BuildImages: func(context.Context, string, []string) error { return nil },
		Prepare: func(_ context.Context, req prepare.Request, _ prepare.Deps) (prepare.Result, error) {
			return writePrepared(t, req)
		},
		RunContainer: func(_ context.Context, job containerrun.Job) ([]int, error) {
			return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte(secret), 0o600)
		},
		Printer: func(string) {},
	}
	env = withHistory(env)
	result, err := Run(context.Background(), Options{
		RepoRoot:   root,
		Repository: "acme/widget",
		PullNumber: 3,
		Bucket:     "mar-dev-bucket",
		Providers:  []string{reviewer.Codex},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil {
		t.Fatalf("recorded credential rejection failed the aggregate: %v", err)
	}
	attempt := result.Attempts[0]
	if attempt.Manifest.NativeOutput != nil || attempt.Manifest.DiscardedNativeOutput == nil {
		t.Fatalf("manifest=%+v", attempt.Manifest)
	}
	if _, ok := store.objects["runs/abcdefghijklmnop/providers/codex/review/codexattempt0001/native-output"]; ok {
		t.Fatal("credential body was uploaded")
	}
	raw := store.objects["runs/abcdefghijklmnop/providers/codex/review/codexattempt0001/manifest.json"]
	if bytes.Contains(raw, []byte("sk-ant-")) {
		t.Fatalf("leaked credential: %s", raw)
	}
}

func TestMissingAttemptManifestIsNotSuccess(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	store := newMemoryStore()
	store.failKey = "runs/abcdefghijklmnop/providers/codex/review/codexattempt0001/manifest.json"
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	var printed []string
	env := Env{
		Store:  store,
		Region: "us-east-1",
		Now:    func() time.Time { return time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC) },
		NewID: func() (string, error) {
			id := ids[0]
			ids = ids[1:]
			return id, nil
		},
		GitHubAuth:  func(context.Context) error { return nil },
		BuildImages: func(context.Context, string, []string) error { return nil },
		Prepare: func(_ context.Context, req prepare.Request, _ prepare.Deps) (prepare.Result, error) {
			return writePrepared(t, req)
		},
		RunContainer: func(_ context.Context, job containerrun.Job) ([]int, error) {
			return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("ok review\n"), 0o600)
		},
		Printer: func(line string) { printed = append(printed, line) },
	}
	env = withHistory(env)
	result, err := Run(context.Background(), Options{
		RepoRoot:   root,
		Repository: "acme/widget",
		PullNumber: 3,
		Bucket:     "mar-dev-bucket",
		Providers:  []string{reviewer.Codex},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err == nil || reviewer.Classify(result.Attempts[0].Err) != ClassificationArtifactTransfer {
		t.Fatalf("missing manifest class=%s err=%v", reviewer.Classify(result.Attempts[0].Err), err)
	}
	if !strings.Contains(err.Error(), "attempt manifest could not be uploaded") {
		t.Fatalf("aggregate err=%v", err)
	}
	if strings.Contains(err.Error(), "completion manifest was not committed") {
		t.Fatalf("masked root cause: %v", err)
	}
	if result.Attempts[0].Manifest.Outcome != "failed" || result.Attempts[0].Manifest.Classification != string(ClassificationArtifactTransfer) || result.Attempts[0].Manifest.NativeOutput != nil {
		t.Fatalf("uncommitted attempt was presented as complete: %+v", result.Attempts[0].Manifest)
	}
	summary := strings.Join(printed, "\n")
	if strings.Contains(summary, "codex  success") || strings.Contains(summary, "native-output") {
		t.Fatalf("summary presented uncommitted success:\n%s", summary)
	}
}

func setupRepo(t *testing.T, root string, providers ...string) {
	t.Helper()
	makeAuth(t, root, reviewer.Codex)
	makeAuth(t, root, providers...)
	writeNormalizeSchema(t, root)
}

func makeAuth(t *testing.T, root string, providers ...string) {
	t.Helper()
	for _, provider := range providers {
		dir := filepath.Join(root, containerrun.AuthDir(provider))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		switch provider {
		case reviewer.Codex, reviewer.Grok:
			if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{"auth_mode":"test"}`), 0o600); err != nil {
				t.Fatal(err)
			}
		case reviewer.Antigravity:
			if err := os.WriteFile(filepath.Join(dir, "antigravity-oauth-token"), []byte(`{"token":{}}`), 0o600); err != nil {
				t.Fatal(err)
			}
		case reviewer.Claude:
			if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), []byte(`{"claudeAiOauth":{}}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func writeNormalizeSchema(t *testing.T, root string) {
	t.Helper()
	srcDir := filepath.Join(repoRoot(t), "schemas")
	destDir := filepath.Join(root, "schemas")
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(srcDir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(destDir, entry.Name()), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func writeApprovedNormalized(_ context.Context, job containerrun.NormalizeJob) ([]int, error) {
	input, err := os.ReadFile(filepath.Join(job.InputDir, job.InputFile))
	if err != nil {
		return nil, err
	}
	var body []byte
	if job.Operation == string(normalize.OpExtract) {
		return nil, writeFindingToolFixture(job, []string{"add", "--kind", "context", "--reason", "Fixture review has no concrete finding."})
	} else {
		var p struct {
			Findings []normalize.SourceFinding `json:"findings"`
		}
		if err := json.Unmarshal(input, &p); err != nil {
			return nil, err
		}
		g := normalize.Grouping{Groups: []normalize.FindingGroup{}, Event: normalize.EventApprove, OverallMarkdown: "Looks good."}
		for _, f := range p.Findings {
			g.Groups = append(g.Groups, normalize.FindingGroup{Members: []string{f.ID}, Representative: f.ID, Rationale: "Distinct finding."})
		}
		body, _ = json.Marshal(g)
	}
	return nil, os.WriteFile(filepath.Join(job.OutputDir, job.OutputFile), body, 0o600)
}

func writeFindingToolFixture(job containerrun.NormalizeJob, args []string) error {
	input := filepath.Join(job.InputDir, job.InputFile)
	state := filepath.Join(job.OutputDir, job.OutputFile)
	body, err := os.ReadFile(input)
	if err != nil {
		return err
	}
	env := func(key string) string {
		if key == "MAR_FINDINGS_SOURCE" {
			return input
		}
		if key == "MAR_FINDINGS_STATE" {
			return state
		}
		return ""
	}
	var result bytes.Buffer
	if normalize.RunFindingTool(args, bytes.NewReader(body), &result, &result, env) != 0 {
		return fmt.Errorf("fixture add: %s", result.String())
	}
	if normalize.RunFindingTool([]string{"finish"}, strings.NewReader(""), &result, &result, env) != 0 {
		return fmt.Errorf("fixture finish: %s", result.String())
	}
	return nil
}

const testDiff = `diff --git a/README b/README
--- a/README
+++ b/README
@@ -1 +1 @@
-repo
+widget
`

func writePrepared(t *testing.T, req prepare.Request) (prepare.Result, error) {
	t.Helper()
	if err := os.MkdirAll(req.WorkDir, 0o755); err != nil {
		return prepare.Result{}, err
	}
	if err := os.WriteFile(filepath.Join(req.WorkDir, "diff.patch"), []byte(testDiff), 0o600); err != nil {
		return prepare.Result{}, err
	}
	checkout := filepath.Join(req.WorkDir, "checkout")
	head := initGit(t, checkout)
	if err := prepare.PackCheckout(checkout, filepath.Join(req.WorkDir, "checkout.tar.gz")); err != nil {
		return prepare.Result{}, err
	}
	base := strings.Repeat("a", 40)
	manifest, raw, err := testBuildManifest(req, base, head)
	if err != nil {
		return prepare.Result{}, err
	}
	if err := os.WriteFile(filepath.Join(req.WorkDir, "run-manifest.json"), raw, 0o600); err != nil {
		return prepare.Result{}, err
	}
	size, sum := artifacts.HashBytes(raw)
	return prepare.Result{
		Owner:          req.Owner,
		Name:           req.Name,
		PullNumber:     req.PullNumber,
		BaseCommit:     base,
		HeadCommit:     head,
		MergeBase:      base,
		CheckoutDir:    checkout,
		Manifest:       manifest,
		ManifestBytes:  raw,
		ManifestSHA256: sum,
		ManifestSize:   size,
	}, nil
}

func testBuildManifest(req prepare.Request, base, head string) (prepare.Manifest, []byte, error) {
	files := []string{"checkout.tar.gz", "diff.patch"}
	arts := make([]prepare.Artifact, 0, len(files))
	for _, rel := range files {
		data, err := os.ReadFile(filepath.Join(req.WorkDir, filepath.FromSlash(rel)))
		if err != nil {
			return prepare.Manifest{}, nil, err
		}
		size, sum := artifacts.HashBytes(data)
		arts = append(arts, prepare.Artifact{Path: rel, SizeBytes: size, SHA256: sum})
	}
	manifest := prepare.Manifest{
		SchemaVersion:     prepare.RunManifestSchema,
		RunID:             req.RunID,
		Repository:        prepare.RepositoryIdentity{Owner: req.Owner, Name: req.Name, ID: 1},
		PullRequest:       req.PullNumber,
		BaseCommit:        base,
		HeadCommit:        head,
		MergeBaseCommit:   base,
		SelectedReviewers: append([]string(nil), req.ReviewerIDs...),
		PreparedAt:        "2026-09-04T04:00:00Z",
		Artifacts:         arts,
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return prepare.Manifest{}, nil, err
	}
	return manifest, append(raw, '\n'), nil
}

func initGit(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
			// This fixture is archived immediately after commit returns.
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=maintenance.auto",
			"GIT_CONFIG_VALUE_0=false",
			"GIT_TERMINAL_PROMPT=0",
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.test",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.test",
			"GIT_AUTHOR_DATE=2026-01-15T12:00:00Z",
			"GIT_COMMITTER_DATE=2026-01-15T12:00:00Z",
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("repo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("init", "-b", "main")
	run("add", "-A")
	run("commit", "--no-gpg-sign", "-m", "test")
	return run("rev-parse", "HEAD")
}

type memoryStore struct {
	mu           sync.Mutex
	objects      map[string][]byte
	failKey      string
	failContains string
}

func newMemoryStore() *memoryStore {
	return &memoryStore{objects: map[string][]byte{}}
}

func (m *memoryStore) HeadBucket(context.Context, string) error { return nil }

func (m *memoryStore) PutImmutable(_ context.Context, _, key string, body io.Reader, size int64, sha256hex, _ string) error {
	if key == m.failKey || (m.failContains != "" && strings.Contains(key, m.failContains)) {
		return fmt.Errorf("S3 upload of %s failed", key)
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if int64(len(data)) != size {
		return fmt.Errorf("S3 upload of %s failed", key)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != sha256hex {
		return fmt.Errorf("S3 upload of %s failed", key)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.objects[key]; exists {
		return fmt.Errorf("S3 object %s already exists", key)
	}
	m.objects[key] = data
	return nil
}

func (m *memoryStore) GetVerified(_ context.Context, _, key string, dest io.Writer, size int64, sha256hex string) error {
	m.mu.Lock()
	data, ok := m.objects[key]
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("S3 object %s is missing or unreadable", key)
	}
	limited := data
	if int64(len(data)) > size+1 {
		limited = data[:size+1]
	}
	if _, err := dest.Write(limited); err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	if int64(len(data)) != size || hex.EncodeToString(sum[:]) != sha256hex {
		return fmt.Errorf("S3 object %s failed checksum or size verification", key)
	}
	return nil
}

func (m *memoryStore) GetExact(_ context.Context, _, key string, dest io.Writer, maxBytes int64) (int64, string, error) {
	m.mu.Lock()
	data, ok := m.objects[key]
	m.mu.Unlock()
	if !ok {
		return 0, "", fmt.Errorf("S3 object %s is missing or unreadable", key)
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return 0, "", fmt.Errorf("S3 object %s exceeded the download limit", key)
	}
	if _, err := dest.Write(data); err != nil {
		return 0, "", err
	}
	sum := sha256.Sum256(data)
	return int64(len(data)), hex.EncodeToString(sum[:]), nil
}

type corruptAfterUpload struct {
	inner *memoryStore
	key   string
}

func (c *corruptAfterUpload) HeadBucket(ctx context.Context, bucket string) error {
	return c.inner.HeadBucket(ctx, bucket)
}

func (c *corruptAfterUpload) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sha256hex, contentType string) error {
	err := c.inner.PutImmutable(ctx, bucket, key, body, size, sha256hex, contentType)
	if err == nil && key == c.key {
		c.inner.mu.Lock()
		c.inner.objects[key] = []byte("corrupted")
		c.inner.mu.Unlock()
	}
	return err
}

func (c *corruptAfterUpload) GetVerified(ctx context.Context, bucket, key string, dest io.Writer, size int64, sha256hex string) error {
	return c.inner.GetVerified(ctx, bucket, key, dest, size, sha256hex)
}

func (c *corruptAfterUpload) GetExact(ctx context.Context, bucket, key string, dest io.Writer, maxBytes int64) (int64, string, error) {
	return c.inner.GetExact(ctx, bucket, key, dest, maxBytes)
}

func TestReadStatusValidatesClassifications(t *testing.T) {
	dir := t.TempDir()

	if err := readStatus(dir, reviewer.Codex); err != nil {
		t.Fatalf("missing status returned err: %v", err)
	}

	tests := []struct {
		name      string
		content   string
		wantClass reviewer.Classification
	}{
		{
			name:      "malformed json",
			content:   "{",
			wantClass: reviewer.InvalidOutput,
		},
		{
			name:      "unknown classification",
			content:   `{"classification": "attacker_selected", "phase": "review"}`,
			wantClass: reviewer.InvalidOutput,
		},
		{
			name:      "credential_detected rejected from status file",
			content:   `{"classification": "credential_detected", "phase": "output"}`,
			wantClass: reviewer.InvalidOutput,
		},
		{
			name:      "success rejected for container failure",
			content:   `{"classification": "success", "phase": "review"}`,
			wantClass: reviewer.InvalidOutput,
		},
		{
			name:      "empty classification",
			content:   `{"classification": "", "phase": "review"}`,
			wantClass: reviewer.InvalidOutput,
		},
		{
			name:      "negative exit code",
			content:   `{"classification": "native_failed", "exit_code": -1}`,
			wantClass: reviewer.InvalidOutput,
		},
		{
			name:      "overflow exit code",
			content:   `{"classification": "native_failed", "exit_code": 256}`,
			wantClass: reviewer.InvalidOutput,
		},
		{
			name:      "valid authentication_required",
			content:   `{"classification": "authentication_required", "phase": "auth", "message": "need login"}`,
			wantClass: reviewer.AuthenticationRequired,
		},
		{
			name:      "valid native_failed with code",
			content:   `{"classification": "native_failed", "phase": "process", "exit_code": 1}`,
			wantClass: reviewer.NativeFailed,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			statusFile := filepath.Join(dir, "status.json")
			if err := os.WriteFile(statusFile, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			err := readStatus(dir, reviewer.Codex)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if reviewer.Classify(err) != tc.wantClass {
				t.Fatalf("got classification %s, want %s (err: %v)", reviewer.Classify(err), tc.wantClass, err)
			}
		})
	}

	t.Run("symlink status file", func(t *testing.T) {
		target := filepath.Join(dir, "target-status.json")
		if err := os.WriteFile(target, []byte(`{"classification": "native_failed"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		statusFile := filepath.Join(dir, "status.json")
		_ = os.Remove(statusFile)
		if err := os.Symlink(target, statusFile); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(statusFile)
		err := readStatus(dir, reviewer.Codex)
		if err == nil || reviewer.Classify(err) != reviewer.InvalidOutput {
			t.Fatalf("expected InvalidOutput for symlink status, got: %v", err)
		}
	})

	t.Run("oversized status file", func(t *testing.T) {
		statusFile := filepath.Join(dir, "status.json")
		_ = os.Remove(statusFile)
		bigData := append([]byte(`{"classification":"native_failed","message":"`), bytes.Repeat([]byte("a"), maxStatusBytes+10)...)
		bigData = append(bigData, []byte(`"}`)...)
		if err := os.WriteFile(statusFile, bigData, 0o600); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(statusFile)
		err := readStatus(dir, reviewer.Codex)
		if err == nil || reviewer.Classify(err) != reviewer.InvalidOutput {
			t.Fatalf("expected InvalidOutput for oversized status, got: %v", err)
		}
	})
}

func TestReviewerDownloadsOnlyCheckoutFromHistoricalManifest(t *testing.T) {
	for _, local := range []bool{false, true} {
		t.Run(fmt.Sprintf("local=%t", local), func(t *testing.T) {
			store := newMemoryStore()
			body := []byte("verified checkout archive")
			size, sum := artifacts.HashBytes(body)
			manifest := prepare.Manifest{
				SchemaVersion: prepare.RunManifestSchema, RunID: "abcdefghijklmnop",
				Repository: prepare.RepositoryIdentity{Owner: "acme", Name: "widget", ID: 1}, PullRequest: 3,
				BaseCommit: strings.Repeat("a", 40), HeadCommit: strings.Repeat("b", 40), MergeBaseCommit: strings.Repeat("a", 40),
				SelectedReviewers: []string{"codex"}, PreparedAt: "2026-09-04T04:00:00Z",
				Artifacts: []prepare.Artifact{
					{Path: "checkout.tar.gz", SizeBytes: size, SHA256: sum},
					{Path: "diff.patch", SizeBytes: 4, SHA256: strings.Repeat("d", 64)},
					{Path: "context/reviews.json", SizeBytes: 4, SHA256: strings.Repeat("e", 64)},
				},
			}
			raw, err := json.Marshal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			manifestSize, manifestSum := artifacts.HashBytes(raw)
			// The diff and old context objects are deliberately unavailable. Neither
			// is a reviewer input; attempting to download either must fail this test.
			store.objects["runs/abcdefghijklmnop/run-manifest.json"] = raw
			store.objects["runs/abcdefghijklmnop/checkout.tar.gz"] = body
			dest := filepath.Join(t.TempDir(), "input")
			if local {
				err = stage.ConsumePrepared(context.Background(), store, "bucket", dest, prepare.Result{
					Owner: "acme", Name: "widget", PullNumber: 3,
					Manifest: manifest, ManifestBytes: raw, ManifestSize: manifestSize, ManifestSHA256: manifestSum,
					BaseCommit: manifest.BaseCommit, HeadCommit: manifest.HeadCommit, MergeBase: manifest.MergeBaseCommit,
				})
			} else {
				_, err = stage.ConsumeRun(context.Background(), store, "bucket", dest, manifest.RunID)
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(filepath.Join(dest, "checkout.tar.gz"))
			if err != nil || !bytes.Equal(got, body) {
				t.Fatalf("checkout=%q err=%v", got, err)
			}
			entries, err := os.ReadDir(dest)
			if err != nil || len(entries) != 1 {
				t.Fatalf("unexpected materialized input: %v %v", entries, err)
			}
		})
	}
}

func TestConsumeRunCleansUpOnArtifactFailure(t *testing.T) {
	store := newMemoryStore()
	runID := "abcdefghijklmnop"
	manifestData := prepare.Manifest{
		SchemaVersion:     prepare.RunManifestSchema,
		RunID:             runID,
		Repository:        prepare.RepositoryIdentity{Owner: "acme", Name: "widget", ID: 1},
		PullRequest:       7,
		BaseCommit:        strings.Repeat("a", 40),
		HeadCommit:        strings.Repeat("b", 40),
		MergeBaseCommit:   strings.Repeat("a", 40),
		SelectedReviewers: []string{reviewer.Codex},
		PreparedAt:        time.Date(2026, 9, 4, 3, 0, 0, 0, time.UTC).Format(time.RFC3339),
		Artifacts: []prepare.Artifact{
			{Path: "checkout.tar.gz", SizeBytes: 12, SHA256: strings.Repeat("c", 64)},
			{Path: "diff.patch", SizeBytes: 4, SHA256: strings.Repeat("d", 64)},
		},
	}
	rawManifest, err := json.Marshal(manifestData)
	if err != nil {
		t.Fatal(err)
	}
	manifestSum := sha256.Sum256(rawManifest)
	manifestKey, _ := artifacts.ManifestKey(runID)
	_ = store.PutImmutable(context.Background(), "bucket", manifestKey, bytes.NewReader(rawManifest), int64(len(rawManifest)), hex.EncodeToString(manifestSum[:]), "application/json")

	dest := filepath.Join(t.TempDir(), "consumed-input")
	prepared := prepare.Result{
		Owner: "acme", Name: "widget", PullNumber: 7,
		BaseCommit: manifestData.BaseCommit, MergeBase: manifestData.MergeBaseCommit,
		Manifest:       manifestData,
		ManifestBytes:  rawManifest,
		ManifestSize:   int64(len(rawManifest)),
		ManifestSHA256: hex.EncodeToString(manifestSum[:]),
		HeadCommit:     strings.Repeat("b", 40),
	}
	err = stage.ConsumePrepared(context.Background(), store, "bucket", dest, prepared)
	if err == nil {
		t.Fatal("expected consumeRun to fail on missing artifact")
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Fatalf("expected dest directory to be removed on error, stat err: %v", statErr)
	}
}
