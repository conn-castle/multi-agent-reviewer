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
	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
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
	store, err := host.loadStore(ctx)
	if err != nil {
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
		owner, name = "acme", "widget"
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
	store, err := host.loadStore(ctx)
	if err != nil {
		return uncommittedReview(req, host, reviewer.LaunchFailed, "S3 store could not be opened")
	}
	started := host.Now()
	if req.ProductOutcome == "uncommitted" {
		out := Outcome{Status: StatusFinalizerFailed, Provider: req.Provider, Classification: string(stage.ClassificationArtifactTransfer)}
		return out, fmt.Errorf("completion manifest was not committed")
	}
	loaded, err := stage.LoadRunManifest(ctx, store, req.Bucket, req.RunID)
	if err != nil {
		return uncommittedReview(req, host, stage.ClassificationArtifactTransfer, "run manifest could not be verified")
	}
	selection := selectionFor(req.Provider)
	manifest := stage.NewProviderManifest(req.RunID, req.Provider, req.ProviderAttemptID, selection.Model, selection.Reasoning, loaded.SHA256, loaded.Size, started)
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

func fixtureNormalize(ctx context.Context, req NormalizeRequest, host Host, store artifacts.Store, loaded []stage.LoadedProviderAttempt, started time.Time) (Outcome, error) {
	runLoaded, err := stage.LoadRunManifest(ctx, store, req.Bucket, req.RunID)
	if err != nil {
		return uncommittedNormalize(req, host, stage.ClassificationArtifactTransfer, "run manifest could not be verified")
	}
	diff, err := loadRunDiff(ctx, store, req.Bucket, req.RunID, runLoaded.Manifest)
	if err != nil {
		return commitNormalize(ctx, host, store, req, started, nil, nil, reviewerClass(reviewer.Codex, stage.ClassificationArtifactTransfer, "s3-download", "reviewed diff could not be verified"))
	}
	modelInput, err := normalize.ComposeModelInput(stage.ComposeSources(loaded), diff)
	if err != nil {
		return commitNormalize(ctx, host, store, req, started, nil, nil, err)
	}
	schemaBytes, err := loadNormalizationSchema()
	if err != nil {
		return commitNormalize(ctx, host, store, req, started, nil, nil, err)
	}
	input, err := stage.NormalizationInputFrom(runLoaded.Size, runLoaded.SHA256, runLoaded.Manifest.Artifacts, loaded, modelInput)
	if err != nil {
		return uncommittedNormalize(req, host, stage.ClassificationArtifactTransfer, err.Error())
	}
	selection := containerrun.Defaults[reviewer.Codex]
	work := stage.NormalizationWork{
		RunID:                  req.RunID,
		Bucket:                 req.Bucket,
		NormalizationAttemptID: req.NormalizationAttemptID,
		Model:                  selection.Model,
		Reasoning:              selection.Reasoning,
		Input:                  input,
		ModelInput:             modelInput,
		SchemaBytes:            schemaBytes,
	}
	manifest := stage.NewNormalizationManifest(work.RunID, work.NormalizationAttemptID, work.Model, work.Reasoning, &work.Input, started)
	instructionObj, schemaObj, modelObj, cfgErr := stage.PersistNormalizationConfig(ctx, store, work)
	manifest.Instruction = instructionObj
	manifest.OutputSchema = schemaObj
	manifest.ModelInput = modelObj
	if cfgErr != nil {
		return commitNormalize(ctx, host, store, req, started, &work, &manifest, reviewerClass(reviewer.Codex, stage.ClassificationArtifactTransfer, "s3-upload", "normalization configuration could not be uploaded"))
	}
	canonicalJSON := []byte(`{"overall_markdown":"fixture review","event":"COMMENT","inline_comments":[]}`)
	_, sum := artifacts.HashBytes(canonicalJSON)
	inspected := normalize.InspectedRaw{SHA256: sum, Body: canonicalJSON}
	canonical := normalize.CanonicalResult{
		Canonical: canonicalJSON,
		Review: normalize.Review{
			OverallMarkdown: "fixture review",
			Event:           "COMMENT",
		},
	}
	return finishHostedNormalization(ctx, host, store, req, started, work, manifest, &inspected, &canonical, nil)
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
		SchemaVersion:     "run-manifest.v1",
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
		RepositoryID:   1,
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
