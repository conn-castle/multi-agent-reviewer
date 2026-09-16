package cloudstage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

func FixturePrepare(ctx context.Context, raw []byte, host Host) (Outcome, error) {
	host = host.defaults()
	req, err := DecodePrepare(raw)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	ctx, cancel := withStageTimeout(ctx, 30*time.Minute)
	defer cancel()
	store, err := host.loadStore(ctx)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	if err := req.hydrate(ctx, store); err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	workDir := filepath.Join(WorkRoot, "prepare")
	if err := os.MkdirAll(filepath.Join(workDir, "context"), 0o755); err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	checkout := filepath.Join(workDir, "git")
	head, err := initFixtureRepo(ctx, checkout)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	if err := prepare.PackCheckout(checkout, filepath.Join(workDir, "checkout.tar.gz")); err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	if err := os.WriteFile(filepath.Join(workDir, "diff.patch"), []byte("diff --git a/README b/README\nindex 1111111..2222222 100644\n--- a/README\n+++ b/README\n@@ -1 +1 @@\n-repo\n+repo fixture\n"), 0o600); err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	if err := os.WriteFile(filepath.Join(workDir, "context", "README.md"), []byte("# fixture PR\n"), 0o600); err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	owner, name, err := prepare.ParseRepository(req.Repository)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	prepared, err := fixturePrepared(req, workDir, owner, name, head, host.Now())
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	if err := stage.UploadRun(ctx, store, req.Bucket, prepared, workDir); err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	out := Outcome{Status: StatusRecorded, Classification: "success"}
	return out, nil
}

func fixtureReview(ctx context.Context, req ReviewRequest, host Host) (Outcome, error) {
	if req.ProductOutcome == "launch_failed" {
		out := Outcome{Status: StatusFinalizerFailed, Provider: req.Provider, Classification: string(reviewer.LaunchFailed)}
		return out, fmt.Errorf("launch_failed fixture must not reach the review container")
	}
	if req.ProductOutcome == "uncommitted" {
		out := Outcome{Status: StatusFinalizerFailed, Provider: req.Provider, Classification: string(stage.ClassificationArtifactTransfer)}
		return out, fmt.Errorf("completion manifest was not committed")
	}
	store, err := host.loadStore(ctx)
	if err != nil {
		return uncommittedReview(req, host, reviewer.LaunchFailed, "S3 store could not be opened")
	}
	started := host.Now()
	loaded, err := stage.LoadRunManifest(ctx, store, req.Bucket, req.RunID)
	if err != nil {
		return uncommittedReview(req, host, stage.ClassificationArtifactTransfer, "run manifest could not be verified")
	}
	selection, err := runSelection(loaded.Manifest, req.ReviewerKey(), req.Provider)
	if err != nil {
		return uncommittedReview(req, host, reviewer.LaunchFailed, err.Error())
	}
	manifest := stage.NewProviderManifest(req.RunID, req.Provider, req.ProviderAttemptID, selection.Model, selection.Reasoning, loaded.SHA256, loaded.Size, started)
	manifest.ReviewIntensity = selection.ReviewIntensity
	if loaded.Manifest.Settings != nil {
		item, _ := loaded.Manifest.Settings.Settings.FindInstance(req.ReviewerKey())
		manifest.ReviewerLabel = item.Label
	}
	manifest.CheckoutIntegrity = "clean"
	if req.ProductOutcome == "native_failed" {
		return commitReview(ctx, host, store, req, started, &manifest, reviewerClass(req.Provider, reviewer.NativeFailed, "review", "fixture native failure"), nil)
	}
	body := []byte("fixture native review for " + req.Provider + "\n")
	_, sum := artifacts.HashBytes(body)
	inspected := reviewer.InspectedOutput{
		Classification: reviewer.Success,
		Body:           body,
		Meta:           reviewer.OutputMeta{Size: int64(len(body)), SHA256: sum},
	}
	return commitReview(ctx, host, store, req, started, &manifest, nil, &inspected)
}

func fixtureCanonicalReview() (normalize.CanonicalResult, error) {
	raw, err := json.Marshal(normalize.Review{
		OverallMarkdown: "fixture review",
		Event:           normalize.EventComment,
		InlineComments:  []normalize.InlineComment{},
	})
	if err != nil {
		return normalize.CanonicalResult{}, err
	}
	return normalize.Canonicalize(raw)
}

func fixtureNormalizedResult(ctx context.Context, host Host, store artifacts.Store, req NormalizeRequest, started time.Time, work stage.NormalizationWork, manifest stage.NormalizationManifest) (Outcome, error) {
	canonical, err := fixtureCanonicalReview()
	if err != nil {
		return finishHostedNormalization(ctx, host, store, req, started, work, manifest, normalize.PipelineResult{}, err)
	}
	_, sum := artifacts.HashBytes(canonical.Canonical)
	logBytes, err := normalize.EncodeCallLog(nil)
	if err != nil {
		return finishHostedNormalization(ctx, host, store, req, started, work, manifest, normalize.PipelineResult{}, err)
	}
	piped := normalize.PipelineResult{
		Final:     &canonical,
		Draft:     &canonical,
		DraftRaw:  normalize.InspectedRaw{SHA256: sum, Body: canonical.Canonical},
		Inspected: &normalize.InspectedRaw{SHA256: sum, Body: canonical.Canonical},
		LogBytes:  logBytes,
	}
	return finishHostedNormalization(ctx, host, store, req, started, work, manifest, piped, nil)
}

func fixturePrepared(req PrepareRequest, workDir, owner, name, head string, now time.Time) (prepare.Result, error) {
	artifactsList := make([]prepare.Artifact, 0, 3)
	for _, rel := range []string{"checkout.tar.gz", "diff.patch", "context/README.md"} {
		size, sum, err := artifacts.HashRegularFile(filepath.Join(workDir, filepath.FromSlash(rel)))
		if err != nil {
			return prepare.Result{}, err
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
		SelectedProviders: SelectedProviders(req.Providers),
		PreparedAt:        now.UTC().Format(time.RFC3339),
		Artifacts:         artifactsList,
	}
	if req.Settings != nil {
		manifest.Repository.ID = req.Settings.RepositoryID
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return prepare.Result{}, err
	}
	raw = append(raw, '\n')
	size, sum := artifacts.HashBytes(raw)
	if err := os.WriteFile(filepath.Join(workDir, "run-manifest.json"), raw, 0o600); err != nil {
		return prepare.Result{}, err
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

func initFixtureRepo(ctx context.Context, dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("repo fixture\n"), 0o644); err != nil {
		return "", err
	}
	run := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_AUTHOR_NAME=Fixture",
			"GIT_AUTHOR_EMAIL=fixture@example.test",
			"GIT_COMMITTER_NAME=Fixture",
			"GIT_COMMITTER_EMAIL=fixture@example.test",
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("git %v: %v\n%s", args, err, out)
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
