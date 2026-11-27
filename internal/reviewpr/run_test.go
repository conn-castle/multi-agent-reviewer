package reviewpr

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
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
	norm := strings.Join(containerrun.FindingsAgentArgs(containerrun.FindingsAgentJob{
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

func (db *testDatabase) Record(ctx context.Context, rec postgres.Record, beforeCommit func(context.Context) error) (postgres.RecordedPublication, error) {
	if beforeCommit != nil {
		if err := beforeCommit(ctx); err != nil {
			return postgres.RecordedPublication{}, err
		}
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if _, ok := ctx.Deadline(); ok {
		db.sawDeadline = true
	}
	db.records = append(db.records, rec)
	return postgres.RecordedPublication{FinalizedAt: rec.Run.PublishCompletedAt}, nil
}

type testPublisher struct{}

func (testPublisher) Identity(context.Context) (string, error) { return "publisher", nil }

func (testPublisher) FindMarker(context.Context, string, string, int, string) (*postgres.Publication, error) {
	return nil, nil
}

func (testPublisher) Create(ctx context.Context, _, _ string, _ int, review publish.ReviewRequest, authorize func(context.Context) error) (*postgres.Publication, error) {
	if authorize != nil {
		if err := authorize(ctx); err != nil {
			return nil, err
		}
	}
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
	logs := captureLogs(t)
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
	store.failContains = "/output/"
	if err := stage.UploadRun(context.Background(), store, "mar-dev-bucket", prepared, work); err != nil {
		t.Fatal(err)
	}
	attempt := runProvider(context.Background(), Options{RepoRoot: root, Bucket: "mar-dev-bucket"}, Env{
		Store: store,
		Now:   func() time.Time { return time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC) },
		RunContainer: func(ctx context.Context, job containerrun.Job) ([]int, error) {
			script := "yes 'screened fixture line' | head -c 4400000"
			process, err := (reviewer.NativeRunner{}).Run(ctx, reviewer.ProcessSpec{Path: "/bin/sh", Args: []string{"-c", script},
				Evidence: &reviewer.EvidenceConfig{
					Directory: filepath.Join(job.OutputDir, "evidence"), Provider: job.Provider, Model: job.Model, Reasoning: job.Reasoning, Operation: "review",
					Sealed: &reviewer.SealedCaptureConfig{Identity: agentoutput.Invocation{Local: job.CaptureInvocation}},
				}})
			if err != nil {
				return nil, err
			}
			if len(process.Stdout) != 4400000 {
				t.Fatalf("fixture stdout did not drain: %d bytes", len(process.Stdout))
			}
			part := filepath.Join(job.OutputDir, "evidence", agentoutput.PartName(1))
			if _, err := os.Stat(part); err != nil {
				t.Fatalf("fixture did not publish the part that should fail mirroring: %v", err)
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
	if got := attempt.Manifest.ExecutionEvidence.Gap; got != "local sealed capture could not be verified" {
		t.Fatalf("gap does not name the mirror cause: %q", got)
	}
	record := logRecord(t, logs, "evidence_mirror_failed")
	if record["level"] != "WARN" || record["run_id"] != "abcdefghijklmnop" || record["provider"] != reviewer.Codex || record["provider_attempt_id"] != "codexattempt0001" {
		t.Fatalf("record=%v", record)
	}
}

func TestRunProviderRecordsConfiguredReviewerLabelAndIntensity(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Claude)
	work := t.TempDir()
	prepared, err := writePrepared(t, prepare.Request{
		Owner:       "acme",
		Name:        "widget",
		PullNumber:  3,
		ReviewerIDs: []string{reviewer.Claude},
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
	prepared.Manifest.Settings = &reviewsettings.Snapshot{Settings: reviewsettings.Settings{Instances: []reviewsettings.Instance{{
		ID: reviewer.Claude, Label: "Security Claude", Provider: reviewer.Claude,
		Reviewer: reviewsettings.Reviewer{Enabled: true, Selection: reviewsettings.Selection{Model: "opus", Reasoning: "high", ReviewIntensity: "high"}},
	}}}}
	var ran containerrun.Job
	attempt := runProvider(context.Background(), Options{RepoRoot: root, Bucket: "mar-dev-bucket"}, Env{
		Store: store,
		Now:   func() time.Time { return time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC) },
		RunContainer: func(_ context.Context, job containerrun.Job) ([]int, error) {
			ran = job
			return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
		},
	}, Result{RunID: "abcdefghijklmnop", RunDir: t.TempDir()}, prepared, reviewer.Claude, "claudeattempt000")
	if reviewer.Classify(attempt.Err) != reviewer.Success {
		t.Fatalf("err=%v", attempt.Err)
	}
	if ran.ReviewIntensity != "high" || attempt.Manifest.ReviewIntensity != "high" || attempt.Manifest.ReviewerLabel != "Security Claude" {
		t.Fatalf("job intensity=%q manifest=%+v", ran.ReviewIntensity, attempt.Manifest)
	}
}

func TestRunProviderExplainsAntigravityAuthFailureWithoutSecret(t *testing.T) {
	logs := captureLogs(t)
	root := t.TempDir()
	setupRepo(t, root, reviewer.Antigravity)
	work := t.TempDir()
	prepared, err := writePrepared(t, prepare.Request{
		Owner:       "acme",
		Name:        "widget",
		PullNumber:  3,
		ReviewerIDs: []string{reviewer.Antigravity},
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
		ProjectSecret: func(context.Context, string) (containerrun.SecretProjection, error) {
			return containerrun.SecretProjection{Unavailable: "python_missing"}, nil
		},
		RunContainer: func(_ context.Context, job containerrun.Job) ([]int, error) {
			if job.SecretFile != "" {
				t.Fatalf("unprojected secret mounted: %q", job.SecretFile)
			}
			status := `{"classification":"authentication_required","phase":"auth","message":"subscription authentication is required"}`
			if err := os.WriteFile(filepath.Join(job.OutputDir, "status.json"), []byte(status), 0o600); err != nil {
				return nil, err
			}
			return nil, &containerrun.ExitError{Code: 1}
		},
	}, Result{RunID: "abcdefghijklmnop", RunDir: t.TempDir()}, prepared, reviewer.Antigravity, "agyattempt000001")
	if reviewer.Classify(attempt.Err) != reviewer.AuthenticationRequired || !strings.Contains(attempt.Err.Error(), "antigravity secret was not projected (python_missing)") {
		t.Fatalf("err=%v", attempt.Err)
	}
	if !strings.Contains(attempt.Manifest.Failure, "subscription authentication is required") {
		t.Fatalf("primary failure lost: %q", attempt.Manifest.Failure)
	}
	// The missing-secret reason is tied to this run and attempt.
	record := logRecord(t, logs, "antigravity_secret_not_projected")
	if record["level"] != "WARN" || record["reason"] != "python_missing" || record["provider"] != reviewer.Antigravity ||
		record["run_id"] != "abcdefghijklmnop" || record["provider_attempt_id"] != "agyattempt000001" {
		t.Fatalf("record=%v", record)
	}
}

func TestRunProviderClassifiesContainerExitWithoutStatus(t *testing.T) {
	for _, provider := range []string{reviewer.Codex, reviewer.Grok, reviewer.Muse} {
		t.Run(provider, func(t *testing.T) {
			root := t.TempDir()
			setupRepo(t, root, provider)
			work := t.TempDir()
			prepared, err := writePrepared(t, prepare.Request{
				Owner:       "acme",
				Name:        "widget",
				PullNumber:  3,
				ReviewerIDs: []string{provider},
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
			}, Result{RunID: "abcdefghijklmnop", RunDir: t.TempDir()}, prepared, provider, "providerattempt1")
			if reviewer.Classify(attempt.Err) != reviewer.NativeFailed {
				t.Fatalf("class=%s err=%v", reviewer.Classify(attempt.Err), attempt.Err)
			}
			if attempt.Manifest.Failure == "" || strings.Contains(attempt.Manifest.Failure, "inspect correlated") || !strings.Contains(attempt.Manifest.Failure, "exited with code 2") {
				t.Fatalf("failure=%q err=%v", attempt.Manifest.Failure, attempt.Err)
			}
			if attempt.Manifest.ContainerExitCode == nil || *attempt.Manifest.ContainerExitCode != 2 {
				t.Fatalf("container exit=%v", attempt.Manifest.ContainerExitCode)
			}
		})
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
	if err == nil || result.RunDir != "" || result.Completed {
		t.Fatalf("invalid id created a run dir err=%v dir=%q completed=%v", err, result.RunDir, result.Completed)
	}
}

func TestRunConsumesS3NotLocalCopyAndIsolatesSiblings(t *testing.T) {
	logs := captureLogs(t)
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex, reviewer.Claude)
	store := newMemoryStore()
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001", "claudeattempt000"}
	var idMu sync.Mutex
	var claudeIntensity string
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
		BuildImages: func(context.Context, string, string, []string) error { return nil },
		Prepare: func(_ context.Context, req prepare.Request, _ prepare.Deps) (prepare.Result, error) {
			return writePrepared(t, req)
		},
		RunContainer: func(_ context.Context, job containerrun.Job) ([]int, error) {
			if _, err := os.Stat(filepath.Join(job.Checkout, ".git")); err != nil {
				return nil, err
			}
			if job.Provider == reviewer.Claude {
				claudeIntensity = job.ReviewIntensity
				return nil, reviewerClass(reviewer.Claude, reviewer.NativeFailed, "docker-wait", "forced sibling failure")
			}
			if err := os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600); err != nil {
				return nil, err
			}
			return nil, nil
		},
		RunFindingsAgent: writeApprovedConsolidated,
		Printer:          func(string) {},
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
	if result.Consolidation == nil || reviewer.Classify(result.Consolidation.Err) != reviewer.Success {
		t.Fatalf("consolidation=%+v", result.Consolidation)
	}
	if reviewer.Classify(claude.Err) != reviewer.NativeFailed {
		t.Fatalf("claude class=%s err=%v", reviewer.Classify(claude.Err), claude.Err)
	}
	if claudeIntensity == "" || claude.Manifest.ReviewIntensity != claudeIntensity {
		t.Fatalf("claude manifest intensity=%q, container ran with %q", claude.Manifest.ReviewIntensity, claudeIntensity)
	}
	claudeLogged := false
	for _, line := range bytes.Split(logs.Bytes(), []byte("\n")) {
		var record map[string]any
		if json.Unmarshal(line, &record) != nil || record["msg"] != "review_pr_provider_completed" || record["provider"] != reviewer.Claude {
			continue
		}
		claudeLogged = true
		if record["level"] != "WARN" || record["run_id"] != "abcdefghijklmnop" || record["provider_attempt_id"] != "claudeattempt000" || record["classification"] != "native_failed" || record["phase"] != "docker-wait" || record["outcome"] != "failed" {
			t.Fatalf("claude record=%v", record)
		}
	}
	if !claudeLogged {
		t.Fatalf("no claude provider record: %s", logs.String())
	}
	if strings.Contains(logs.String(), `"msg":"review_pr_completed"`) {
		t.Fatalf("published review wrote an aggregate summary: %s", logs)
	}
	if codex.NormalizationStatus != manifests.NormalizationRecorded || claude.NormalizationStatus != manifests.NormalizationSkippedNativeFailure {
		t.Fatalf("Normalize codex=%s claude=%s", codex.NormalizationStatus, claude.NormalizationStatus)
	}
	if !strings.Contains(result.Consolidation.Review.OverallMarkdown, "1 of 2 reviewers completed.") || !strings.Contains(result.Consolidation.Review.OverallMarkdown, "unavailable: provider process failed — ask the operator to inspect its logs.") {
		t.Fatalf("published review hid the unavailable reviewer: %s", result.Consolidation.Review.OverallMarkdown)
	}
	if result.PublishStageErr != nil || result.Publish == nil || result.Publish.Publication == nil {
		t.Fatalf("run was not published: %+v err=%v", result.Publish, result.PublishStageErr)
	}
	foundManifest := false
	foundBody := false
	store.mu.Lock()
	for key, body := range store.objects {
		if strings.Contains(key, "/review/claude/") && strings.HasSuffix(key, "/"+manifests.ReviewResultFile) {
			stored, err := manifests.DecodeReviewResult(body)
			if err != nil {
				t.Fatal(err)
			}
			foundManifest = true
			foundBody = stored.NativeOutput != nil
		}
		if strings.HasPrefix(key, "runs/abcdefghijklmnop/normalize/claude/") {
			t.Errorf("failed native review started Normalize: %s", key)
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
		t.Fatal("Publish context had no deadline")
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

func TestRunReportsCreatedReviewWhenPublicationFailsAfterGitHub(t *testing.T) {
	logs := captureLogs(t)
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	var printed []string
	var containerCorrelation, findingsCorrelation []slog.Attr
	db := &testDatabase{}
	env := withHistory(Env{
		Store:  newMemoryStore(),
		Region: "us-east-1",
		Now:    func() time.Time { return time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC) },
		NewID: func() (string, error) {
			id := ids[0]
			ids = ids[1:]
			return id, nil
		},
		GitHubAuth:  func(context.Context) error { return nil },
		BuildImages: func(context.Context, string, string, []string) error { return nil },
		Prepare: func(_ context.Context, req prepare.Request, _ prepare.Deps) (prepare.Result, error) {
			return writePrepared(t, req)
		},
		RunContainer: func(ctx context.Context, job containerrun.Job) ([]int, error) {
			containerCorrelation = logctx.Attrs(ctx)
			return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
		},
		RunFindingsAgent: func(ctx context.Context, job containerrun.FindingsAgentJob) ([]int, error) {
			if job.Operation == "group" {
				findingsCorrelation = logctx.Attrs(ctx)
			}
			return writeApprovedConsolidated(ctx, job)
		},
		Printer:  func(line string) { printed = append(printed, line) },
		Database: db,
		// GitHub accepted the review, then the process failed before history.
		AfterGitHub: func() error { return errors.New("injected loss after GitHub accepted review") },
	})
	result, err := Run(context.Background(), Options{RepoRoot: root, Repository: "acme/widget", PullNumber: 3, Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex}}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err == nil || !result.Failed || result.PublishStageErr == nil {
		t.Fatalf("Publish failure was hidden: err=%v failed=%v", err, result.Failed)
	}
	if result.Publish == nil || !result.Publish.Created || result.Publish.Publication == nil || result.Publish.Publication.ReviewID != 1 {
		t.Fatalf("created review was dropped: %+v", result.Publish)
	}
	if len(db.records) != 0 {
		t.Fatalf("history was recorded: %d", len(db.records))
	}
	const want = "finalizer-failed; published:1 (history not recorded)"
	if !slices.Contains(printed, "github: "+want) {
		t.Fatalf("summary did not report the created review: %q", printed)
	}
	record := logRecord(t, logs, "review_pr_completed")
	if record["level"] != "ERROR" || record["publication"] != want {
		t.Fatalf("completion record=%v", record)
	}
	// A Publish task failure is not a reviewer failure: it is named by reason and
	// phase, never mislabelled native_failed.
	if _, ok := record["classification"]; ok || record["reason"] != "finalization_failed" {
		t.Fatalf("Publish task failure misclassified: %v", record)
	}
	// Container runs get the run and attempt correlation through their context,
	// so every containerrun failure record carries it.
	if got := attrMap(containerCorrelation); got["run_id"] != "abcdefghijklmnop" || got["provider_attempt_id"] != "codexattempt0001" || got["provider"] != reviewer.Codex {
		t.Fatalf("provider container correlation=%v", got)
	}
	if got := attrMap(findingsCorrelation); got["run_id"] != "abcdefghijklmnop" || got["normalization_attempt_id"] != "aggregatenorm000" {
		t.Fatalf("Consolidate container correlation=%v", got)
	}
	// The completion record is the run's only failure record; the caller must
	// not log it again.
	if !result.Completed {
		t.Fatal("completed failed run was not marked completed")
	}
	errorRecords := 0
	for _, line := range bytes.Split(logs.Bytes(), []byte("\n")) {
		var record map[string]any
		if json.Unmarshal(line, &record) == nil && record["level"] == "ERROR" && strings.HasPrefix(record["msg"].(string), "review_pr_") {
			errorRecords++
		}
	}
	if errorRecords != 1 {
		t.Fatalf("review_pr ERROR records=%d logs=%s", errorRecords, logs.String())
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
		BuildImages: func(context.Context, string, string, []string) error { return nil },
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
	stored := decodeStored(t, store, "runs/abcdefghijklmnop/review/codex/codex/codexattempt0001/result.json.gz", manifests.DecodeReviewResult)
	if stored.NativeOutput != nil || stored.Manifest.NativeOutput != nil {
		t.Fatal("failed Review result retained native bytes")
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
		BuildImages: func(context.Context, string, string, []string) error { return nil },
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
	stored := decodeStored(t, store, "runs/abcdefghijklmnop/review/codex/codex/codexattempt0001/result.json.gz", manifests.DecodeReviewResult)
	if stored.NativeOutput != nil || stored.Manifest.NativeOutput != nil {
		t.Fatal("failed Review result retained native bytes")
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
		BuildImages: func(context.Context, string, string, []string) error { return nil },
		Prepare: func(_ context.Context, req prepare.Request, _ prepare.Deps) (prepare.Result, error) {
			return writePrepared(t, req)
		},
		RunContainer: func(context.Context, containerrun.Job) ([]int, error) {
			t.Fatal("container ran from unverified input")
			return nil, nil
		},
		Printer: func(string) {},
	}
	corrupt := &corruptAfterUpload{inner: store, prefix: "snapshots/abcdefghijklmnop/"}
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
		BuildImages: func(context.Context, string, string, []string) error { return nil },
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
	stored := decodeStored(t, store, "runs/abcdefghijklmnop/review/codex/codex/codexattempt0001/result.json.gz", manifests.DecodeReviewResult)
	if len(stored.NativeOutput) != 0 || stored.Manifest.DiscardedNativeOutput == nil {
		t.Fatalf("result retained discarded native bytes")
	}
}

func TestMissingAttemptManifestIsNotSuccess(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	store := newMemoryStore()
	store.failKey = "runs/abcdefghijklmnop/review/codex/codex/codexattempt0001/result.json.gz"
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
		BuildImages: func(context.Context, string, string, []string) error { return nil },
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
	if !strings.Contains(err.Error(), "review result could not be committed") {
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
		dir := containerrun.AuthPath(root, provider)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		switch provider {
		case reviewer.Codex, reviewer.Grok, reviewer.Muse:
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

// writeApprovedConsolidated is a deterministic findings agent: normalization records
// the whole native review as one finding through the actual finding tool, and
// consolidation keeps every finding as its own group.
func writeApprovedConsolidated(_ context.Context, job containerrun.FindingsAgentJob) ([]int, error) {
	input, err := os.ReadFile(filepath.Join(job.InputDir, job.InputFile))
	if err != nil {
		return nil, err
	}
	if job.Operation == string(findings.OpNormalize) {
		return nil, writeFindingToolFixture(job, map[string]any{"comment": "### Finding\n\n" + strings.TrimSpace(string(input))})
	}
	return nil, writeConsolidationFixture(job, input, nil)
}

// writeConsolidationFixture answers one consolidation call with singleton groups and
// the supplied advisory warnings.
func writeConsolidationFixture(job containerrun.FindingsAgentJob, input []byte, warnings []findings.FidelityWarning) error {
	var p struct {
		Findings []struct {
			ID string `json:"id"`
		} `json:"findings"`
	}
	if err := json.Unmarshal(input, &p); err != nil {
		return err
	}
	g := findings.Consolidation{Groups: []findings.FindingGroup{}, Warnings: []findings.FidelityWarning{}}
	for _, f := range p.Findings {
		g.Groups = append(g.Groups, findings.FindingGroup{Members: []string{f.ID}, Representative: f.ID, Rationale: "Distinct finding."})
	}
	g.Warnings = append(g.Warnings, warnings...)
	body, err := json.Marshal(g)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(job.OutputDir, job.OutputFile), body, 0o600)
}

// writeFindingToolFixture drives the real finding tool: one finding spanning
// the whole mounted source (fields override the add request), then finish.
func writeFindingToolFixture(job containerrun.FindingsAgentJob, fields map[string]any) error {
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
	req := map[string]any{"kind": "finding", "start_index": 0, "end_index": len(body), "body": string(body)}
	for k, v := range fields {
		req[k] = v
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	var result bytes.Buffer
	if findings.RunFindingTool([]string{"add"}, bytes.NewReader(raw), &result, &result, env) != 0 {
		return fmt.Errorf("fixture add: %s", result.String())
	}
	if findings.RunFindingTool([]string{"finish"}, strings.NewReader(""), &result, &result, env) != 0 {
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
		return missingObject(key)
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
		return 0, "", missingObject(key)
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

// missingObject matches the S3 SDK's NoSuchKey classification.
func missingObject(key string) error {
	return fmt.Errorf("S3 object %s is missing or unreadable: %w", key, &smithy.GenericAPIError{Code: "NoSuchKey"})
}

type corruptAfterUpload struct {
	inner  *memoryStore
	prefix string
}

func (c *corruptAfterUpload) HeadBucket(ctx context.Context, bucket string) error {
	return c.inner.HeadBucket(ctx, bucket)
}

func (c *corruptAfterUpload) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sha256hex, contentType string) error {
	err := c.inner.PutImmutable(ctx, bucket, key, body, size, sha256hex, contentType)
	if err == nil && strings.HasPrefix(key, c.prefix) {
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

func TestReviewerDownloadsOnlyCheckoutFromPrepareResult(t *testing.T) {
	for _, local := range []bool{false, true} {
		t.Run(fmt.Sprintf("local=%t", local), func(t *testing.T) {
			store := newMemoryStore()
			body := []byte("verified checkout archive")
			size, sum := artifacts.HashBytes(body)
			diff := []byte("diff")
			diffSize, diffSum := artifacts.HashBytes(diff)
			manifest := prepare.Manifest{
				SchemaVersion: prepare.RunManifestSchema, RunID: "abcdefghijklmnop",
				Repository: prepare.RepositoryIdentity{Owner: "acme", Name: "widget", ID: 1}, PullRequest: 3,
				BaseCommit: strings.Repeat("a", 40), HeadCommit: strings.Repeat("b", 40), MergeBaseCommit: strings.Repeat("a", 40),
				SelectedReviewers: []string{"codex"}, PreparedAt: "2026-09-04T04:00:00Z",
				Artifacts: []prepare.Artifact{
					{Path: "checkout.tar.gz", SizeBytes: size, SHA256: sum},
					{Path: "diff.patch", SizeBytes: diffSize, SHA256: diffSum},
				},
			}
			raw, err := json.Marshal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			manifestSize, manifestSum := artifacts.HashBytes(raw)
			// The reviewer downloads the verified checkout and leaves the embedded diff behind.
			store.objects["runs/abcdefghijklmnop/"+artifacts.PrepareResultPath] = testevidence.Preparation(t, raw, diff)
			snapshot, err := artifacts.SnapshotKey(manifest.RunID, sum)
			if err != nil {
				t.Fatal(err)
			}
			store.objects[snapshot] = body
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
	diff := []byte("diff")
	diffSize, diffSum := artifacts.HashBytes(diff)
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
			{Path: "diff.patch", SizeBytes: diffSize, SHA256: diffSum},
		},
	}
	rawManifest, err := json.Marshal(manifestData)
	if err != nil {
		t.Fatal(err)
	}
	manifestSum := sha256.Sum256(rawManifest)
	store.objects[artifacts.RunPrefix(runID)+"/"+artifacts.PrepareResultPath] = testevidence.Preparation(t, rawManifest, diff)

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

func TestRunCompletedNamesPublishStagePhaseWithoutReviewerClassification(t *testing.T) {
	logs := captureLogs(t)
	logRunCompleted(Result{RunID: "abcdefghijklmnop", Failed: true}, "finalization_failed", &publish.Error{Phase: "database", Message: "history could not be recorded"})
	record := logRecord(t, logs, "review_pr_completed")
	if _, ok := record["classification"]; ok || record["level"] != "ERROR" || record["reason"] != "finalization_failed" || record["phase"] != "database" || record["detail"] == "" {
		t.Fatalf("record=%v", record)
	}
	logs.Reset()
	logRunCompleted(Result{RunID: "abcdefghijklmnop", Failed: true}, "provider_uncommitted", &reviewer.Error{Provider: reviewer.Codex, Classification: reviewer.UsageLimit, Phase: "exec-review", Message: "usage limit reached"})
	if record := logRecord(t, logs, "review_pr_completed"); record["classification"] != string(reviewer.UsageLimit) || record["reason"] != "provider_uncommitted" || record["phase"] != "exec-review" {
		t.Fatalf("record=%v", record)
	}
}

func TestRunCompletedKeepsPublishLookupDeadlineDiagnosticOnly(t *testing.T) {
	for _, lookupCause := range []error{context.DeadlineExceeded, context.Canceled} {
		t.Run(lookupCause.Error(), func(t *testing.T) {
			logs := captureLogs(t)
			err := &publish.Error{
				Phase: "github", Message: "GitHub review creation failed",
				Cause:     githubcli.HTTPFailure("POST", "repos/acme/widget/pulls/3/reviews", 502, nil, nil, nil),
				LookupErr: &publish.Error{Phase: "github", Message: "GitHub review listing failed", Cause: lookupCause},
			}
			logRunCompleted(Result{RunID: "abcdefghijklmnop", Failed: true}, "finalization_failed", err)
			record := logRecord(t, logs, "review_pr_completed")
			detail, _ := record["detail"].(string)
			if _, classified := record["classification"]; classified || record["phase"] != "github" ||
				record["reason"] != "finalization_failed" || !strings.Contains(detail, "http_status=502") ||
				!strings.Contains(detail, "GitHub review listing failed") {
				t.Fatalf("record=%v", record)
			}
		})
	}
}

func attrMap(attrs []slog.Attr) map[string]string {
	out := map[string]string{}
	for _, attr := range attrs {
		out[attr.Key] = attr.Value.String()
	}
	return out
}

func (*testDatabase) LockPublication(context.Context, string) (func(), error) { return func() {}, nil }
