package cloudstage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestFixtureReviewRejectsLaunchFailedProductOutcome(t *testing.T) {
	out, err := Review(context.Background(), []byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","provider":"codex","provider_attempt_id":"codexattempt0001","fixture":true,"product_outcome":"launch_failed"}`), Host{})
	if err == nil || out.Classification == string(reviewer.Success) {
		t.Fatalf("launch_failed fixture was treated as container success: %+v %v", out, err)
	}
	if !strings.Contains(err.Error(), "must not reach the review container") {
		t.Fatalf("wrong rejection: %v", err)
	}
}

func TestInitFixtureRepoHonorsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := initFixtureRepoWithRunner(ctx, t.TempDir(), githubcli.Run); err == nil {
		t.Fatal("canceled context started git")
	}
}

func TestFixturePreparedUsesExportedRunManifestSchema(t *testing.T) {
	workDir := t.TempDir()
	for _, rel := range []string{"checkout.tar.gz", "diff.patch"} {
		if err := os.WriteFile(filepath.Join(workDir, filepath.FromSlash(rel)), []byte("content"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	head := strings.Repeat("a", 40)
	runID, err := artifacts.NewID()
	if err != nil {
		t.Fatal(err)
	}
	attemptID, err := artifacts.NewID()
	if err != nil {
		t.Fatal(err)
	}
	req := PrepareRequest{
		RunID:      runID,
		PullNumber: 1,
		Providers: []ProviderWork{
			{Provider: "codex", ProviderAttemptID: attemptID},
		},
	}
	res, err := fixturePrepared(req, workDir, "acme", "widget", head, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if res.Manifest.SchemaVersion != prepare.RunManifestSchema {
		t.Fatalf("SchemaVersion=%q want %q", res.Manifest.SchemaVersion, prepare.RunManifestSchema)
	}
	if err := prepare.ValidateStandaloneManifest(res.Manifest); err != nil {
		t.Fatalf("ValidateStandaloneManifest=%v", err)
	}
}

// diagnosticGitRunner runs fixture Git through the production runner and logs
// the bounded command detail that stage errors deliberately omit, so a failed
// fixture repository build names its Git or process-cleanup cause. The fixture
// environment carries no credentials.
func diagnosticGitRunner(t *testing.T) func(string) githubcli.Runner {
	t.Helper()
	return func(string) githubcli.Runner {
		return func(ctx context.Context, name string, args []string, opts githubcli.RunOpts) ([]byte, error) {
			out, err := githubcli.Run(ctx, name, args, opts)
			if err == nil {
				return out, nil
			}
			const limit = 2048
			bounded := func(b []byte) string { return string(b[:min(len(b), limit)]) }
			var command *githubcli.CommandError
			if errors.As(err, &command) {
				t.Logf("%s %s failed: exit=%d cause=%v stdout=%q stderr=%q", name, strings.Join(args, " "), command.ExitCode, command.Cause, bounded(command.Stdout), bounded(command.Stderr))
			} else {
				t.Logf("%s %s failed: %v", name, strings.Join(args, " "), err)
			}
			return out, err
		}
	}
}

func initFixtureRepo(ctx context.Context, root string) (string, error) {
	return initFixtureRepoWithRunner(ctx, root, githubcli.Run)
}

func artifactByName(artifacts []prepare.Artifact, path string) (prepare.Artifact, bool) {
	for _, artifact := range artifacts {
		if artifact.Path == path {
			return artifact, true
		}
	}
	return prepare.Artifact{}, false
}

func TestFixtureReviewCommitsOneResultWithTiming(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	store := hostedSnapshot(t)
	out, err := Review(context.Background(), []byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","provider":"codex","provider_attempt_id":"codexattempt0001","fixture":true}`), Host{Store: store})
	if err != nil || out.Status != StatusRecorded || out.Classification != "success" {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	const prefix = "runs/abcdefghijklmnop/review/"
	const key = prefix + "codex/codex/codexattempt0001/result.json.gz"
	var keys []string
	for k := range store.Objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	if len(keys) != 1 || keys[0] != key {
		t.Fatalf("Review objects = %q, want only %s", keys, key)
	}
	result := storedReviewResult(t, store, "abcdefghijklmnop", reviewer.Codex, "codexattempt0001")
	for _, name := range []string{"decode_request", "load_artifact_store", "download_run_manifest", "resolve_settings"} {
		var started, completed bool
		for _, event := range result.Measurements.Events {
			if event.Name != name {
				continue
			}
			started = started || event.Phase == "started"
			completed = completed || (event.Phase == "completed" && event.DurationMS != nil && *event.DurationMS >= 0 && event.Outcome == "success")
		}
		if !started || !completed {
			t.Errorf("Review result is missing the %s start or completion with duration", name)
		}
	}
	if result.Manifest.NativeOutput == nil || result.Manifest.NativeOutput.Path != "" {
		t.Fatalf("inline native output has a separate path: %+v", result.Manifest.NativeOutput)
	}
	t.Logf("one-reviewer fixture wrote %d object under %s: %s", len(keys), prefix, key)
}

const fixtureDiff = "diff --git a/README b/README\nindex 1111111..2222222 100644\n--- a/README\n+++ b/README\n@@ -1 +1 @@\n-repo\n+repo fixture\n"

func fixturePrepared(req PrepareRequest, workDir, owner, name, head string, now time.Time) (prepare.Result, error) {
	artifactsList := make([]prepare.Artifact, 0, 2)
	for _, rel := range []string{"checkout.tar.gz", "diff.patch"} {
		size, sum, err := artifacts.HashRegularFile(filepath.Join(workDir, filepath.FromSlash(rel)))
		if err != nil {
			return prepare.Result{}, failure.Wrap("fixture input "+rel+" could not be hashed", err)
		}
		artifactsList = append(artifactsList, prepare.Artifact{Path: rel, SizeBytes: size, SHA256: sum})
	}
	manifest := prepare.Manifest{
		Settings:          req.Settings,
		SelectedReviewers: SelectedReviewers(req.Providers),
		SchemaVersion:     prepare.RunManifestSchema,
		RunID:             req.RunID,
		Repository:        prepare.RepositoryIdentity{Owner: owner, Name: name, ID: 1},
		PullRequest:       req.PullNumber,
		BaseCommit:        head,
		HeadCommit:        head,
		MergeBaseCommit:   head,
		PreparedAt:        now.UTC().Format(time.RFC3339),
		Artifacts:         artifactsList,
	}
	if req.Settings != nil {
		manifest.Repository.ID = req.Settings.RepositoryID
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return prepare.Result{}, failure.Wrap("fixture run manifest could not be encoded", err)
	}
	raw = append(raw, '\n')
	size, sum := artifacts.HashBytes(raw)
	if err := os.WriteFile(filepath.Join(workDir, "run-manifest.json"), raw, 0o600); err != nil {
		return prepare.Result{}, failure.Wrap("fixture run manifest could not be written", err)
	}
	return prepare.Result{
		Owner:          owner,
		Name:           name,
		RepositoryID:   manifest.Repository.ID,
		PullNumber:     req.PullNumber,
		BaseCommit:     head,
		HeadCommit:     head,
		MergeBase:      head,
		PreparedAt:     now.UTC(),
		CheckoutDir:    filepath.Join(workDir, "git"),
		Manifest:       manifest,
		ManifestBytes:  raw,
		ManifestSHA256: sum,
		ManifestSize:   size,
	}, nil
}

func initFixtureRepoWithRunner(ctx context.Context, dir string, runner githubcli.Runner) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", failure.Wrap("fixture repository directory could not be created", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("repo fixture\n"), 0o644); err != nil {
		return "", failure.Wrap("fixture README could not be written", err)
	}
	run := func(args ...string) (string, error) {
		env := []string{
			"PATH=" + os.Getenv("PATH"),
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_AUTHOR_NAME=Fixture",
			"GIT_AUTHOR_EMAIL=fixture@example.test",
			"GIT_COMMITTER_NAME=Fixture",
			"GIT_COMMITTER_EMAIL=fixture@example.test",
		}
		out, err := runner(ctx, "git", args, githubcli.RunOpts{Dir: dir, Env: env, ManageProcessGroup: true})
		if err != nil {
			if ctx.Err() != nil {
				// A plain signaled exec failure can omit CommandContext's cause.
				// Independent permission/application errors survive later cleanup.
				var native *exec.ExitError
				interrupted := errors.As(err, &native) && native.ProcessState != nil && native.ProcessState.ExitCode() < 0
				if err == ctx.Err() || errors.Is(err, context.Cause(ctx)) || interrupted {
					err = errors.Join(err, ctx.Err(), context.Cause(ctx))
				}
			}
			return "", failure.Wrap("fixture git "+args[0]+" failed", err)
		}
		return string(bytes.TrimSpace(out)), nil
	}
	if _, err := run("init", "-b", "main"); err != nil {
		return "", err
	}
	if _, err := run("add", "README"); err != nil {
		return "", err
	}
	if _, err := run("commit", "--no-gpg-sign", "-m", "fixture"); err != nil {
		return "", err
	}
	return run("rev-parse", "HEAD")
}
