package cloudstage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// FixturePrepare builds and uploads a deterministic one-commit snapshot for
// the fixture workflow. It reports failures through the same stage_failure
// record and phase timing as Prepare; a failure is never a Publish task failure.
func FixturePrepare(ctx context.Context, raw []byte, host Host) (outcome Outcome, retErr error) {
	defer func() { describeStage(ctx, "fixture-prepare", raw, &outcome, &retErr) }()
	ctx, outerCancel, err := preparationContext(ctx)
	defer outerCancel()
	if err != nil {
		return preparationFailed("original_budget", err)
	}
	ctx, cancel := withStageTimeout(ctx, prepareDeadline)
	defer cancel()
	defer func() {
		if retErr != nil {
			if ctx.Err() == nil || errors.Is(reviewer.PrimaryFailure(retErr), context.Cause(ctx)) {
				logEndedDeadline(ctx, slog.LevelError, "run_id", StageRunID(raw), "phase", outcome.Phase)
			}
		}
	}()
	host = host.defaults()
	ctx, trace := telemetry.Collect(ctx, "fixture-prepare", StageRunID(raw))
	defer func() {
		if retErr != nil {
			logPreparationMeasurements(ctx, outcome.Phase)
		}
	}()
	if err := trace.CaptureTask(ctx); err != nil {
		out, err := preparationFailed("initialize_timing", preparationOperationError(ctx, err))
		out.DiagnosticsIncomplete = true
		return out, err
	}
	phase := telemetry.StartStage(ctx, "decode_request")
	req, err := DecodePrepare(raw)
	err = preparationOperationError(ctx, err)
	phase(err)
	if err != nil {
		return preparationFailed("decode_request", err)
	}
	fromStoredInput := req.StoredInput != nil
	phase = telemetry.StartStage(ctx, "validate_repository")
	owner, name, err := prepare.ParseRepository(req.Repository)
	err = preparationOperationError(ctx, err)
	phase(err)
	if err != nil {
		return preparationFailed("validate_repository", err)
	}
	phase = telemetry.StartStage(ctx, "load_artifact_store")
	store, err := host.loadStore(ctx)
	err = preparationOperationError(ctx, err)
	phase(err)
	if err != nil {
		return preparationFailed("load_artifact_store", err)
	}
	phase = telemetry.StartStage(ctx, "load_execution_input")
	err = req.hydrate(ctx, store)
	err = preparationOperationError(ctx, err)
	phase(err)
	if err != nil {
		return preparationFailed("load_execution_input", err)
	}
	ctx = withRecoveryGeneration(ctx, req.Recovery, fromStoredInput)
	phase = telemetry.StartStage(ctx, "verify_preparation_replay")
	replayed, err := replayPreparation(ctx, store, req, nil)
	phase(err)
	if err != nil {
		return preparationFailed("verify_preparation_replay", preparationOperationError(ctx, err))
	}
	if replayed {
		return Outcome{Status: StatusRecorded, Classification: "success"}, nil
	}
	phase = telemetry.StartStage(ctx, "create_workspace")
	root := host.PrepareRoot
	workDir, err := createPrepareWorkDir(root)
	err = preparationOperationError(ctx, err)
	phase(err)
	if err != nil {
		return preparationFailed("create_workspace", preparationCapacity(ctx, host, store, req, root, err))
	}
	logctx.Phase(ctx, "checkout_snapshot")
	phase = telemetry.StartStage(ctx, "init_fixture_repo")
	runner := githubcli.Run
	if host.TokenRunner != nil {
		// Fixtures need no GitHub token, but retain invocation-local Git state.
		runner = host.TokenRunner("")
	}
	head, err := initFixtureRepoWithRunner(ctx, filepath.Join(workDir, "git"), runner)
	err = preparationOperationError(ctx, err)
	phase(err)
	if err != nil {
		return preparationFailed("init_fixture_repo", preparationCapacity(ctx, host, store, req, workDir, err))
	}
	phase = telemetry.StartStage(ctx, "pack_checkout")
	err = prepare.PackCheckoutContext(ctx, filepath.Join(workDir, "git"), filepath.Join(workDir, "checkout.tar.gz"))
	err = preparationOperationError(ctx, err)
	phase(err)
	if err != nil {
		return preparationFailed("pack_checkout", preparationCapacity(ctx, host, store, req, workDir, err))
	}
	phase = telemetry.StartStage(ctx, "write_diff")
	err = os.WriteFile(filepath.Join(workDir, "diff.patch"), []byte(fixtureDiff), 0o600)
	if err != nil {
		err = failure.Wrap("fixture diff could not be written", err)
	}
	err = preparationOperationError(ctx, err)
	phase(err)
	if err != nil {
		return preparationFailed("write_diff", preparationCapacity(ctx, host, store, req, workDir, err))
	}
	phase = telemetry.StartStage(ctx, "build_manifest")
	prepared, err := fixturePrepared(req, workDir, owner, name, head, host.Now())
	err = preparationOperationError(ctx, err)
	phase(err)
	if err != nil {
		return preparationFailed("build_manifest", preparationCapacity(ctx, host, store, req, workDir, err))
	}
	if commitPhase, err := commitPreparation(ctx, host, store, req.Bucket, prepared, workDir); err != nil {
		return preparationFailed(commitPhase, err)
	}
	out := Outcome{Status: StatusRecorded, Classification: "success"}
	return out, nil
}

const fixtureDiff = "diff --git a/README b/README\nindex 1111111..2222222 100644\n--- a/README\n+++ b/README\n@@ -1 +1 @@\n-repo\n+repo fixture\n"

func fixtureReview(ctx context.Context, req ReviewRequest, host Host, store artifacts.Store, started time.Time) (Outcome, error) {
	if req.ProductOutcome == "uncommitted" {
		out := Outcome{Status: StatusStageFailed, Provider: req.Provider, Classification: string(stage.ClassificationArtifactTransfer)}
		return out, failure.New("completion manifest was not committed")
	}
	logctx.Phase(ctx, "hydrate_snapshot")
	phase := telemetry.StartStage(ctx, "download_run_manifest")
	loaded, err := stage.LoadRunManifest(ctx, store, req.Bucket, req.RunID)
	err = preparationOperationError(ctx, err)
	phase(err)
	if err != nil {
		return uncommittedReview(req, host, stage.ClassificationArtifactTransfer, "run manifest could not be verified")
	}
	phase = telemetry.StartStage(ctx, "resolve_settings")
	selection, err := runSelection(loaded.Manifest, req.ReviewerKey(), req.Provider)
	err = preparationOperationError(ctx, err)
	phase(err)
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
	if req.ProductOutcome == "usage_limit" {
		return commitReview(ctx, host, store, req, started, &manifest, reviewerClass(req.Provider, reviewer.UsageLimit, "review", "fixture subscription usage limit"), nil, nil)
	}
	if req.ProductOutcome == "native_failed" {
		return commitReview(ctx, host, store, req, started, &manifest, reviewerClass(req.Provider, reviewer.NativeFailed, "review", "fixture native failure"), nil, nil)
	}
	body := []byte(fixtureNativeReview)
	_, sum := artifacts.HashBytes(body)
	inspected := reviewer.InspectedOutput{
		Classification: reviewer.Success,
		Body:           body,
		Meta:           reviewer.OutputMeta{Size: int64(len(body)), SHA256: sum},
	}
	return commitReview(ctx, host, store, req, started, &manifest, nil, &inspected, nil)
}

// fixtureNativeReview is deterministic native prose containing one concern
// and one positive check. Identical prose from several reviewers exercises
// duplicate consolidation and attribution.
const fixtureNativeReview = "README now reads \"repo fixture\"; confirm the fixture wording is intentional.\n\nChecked the rest of the diff; no other issues were found.\n"

// fixtureFindingsAgent replaces only the model: it drives the real finding tool
// over the source and returns schema-valid consolidation, so fixture runs exercise
// the production normalization, validation, storage and rendering contracts.
// Each call retains real execution evidence (its result snapshot) under the
// same per-call prefix as a hosted model call.
type fixtureFindingsAgent struct {
	evidence reviewer.EvidenceConfig
}

func (f fixtureFindingsAgent) Run(ctx context.Context, req findings.Request) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var err error
	switch req.Operation {
	case findings.OpNormalize:
		err = fixtureNormalize(req)
	case findings.OpConsolidate:
		err = fixtureGroup(req)
	default:
		return reviewerClass(reviewer.Codex, reviewer.InvalidRequest, "fixture", "fixture agent does not support operation "+string(req.Operation))
	}
	cfg := reviewer.Config{}
	evidence := callEvidence(f.evidence, req)
	if configErr := cfg.ConfigureEvidence(evidence); configErr != nil {
		return reviewer.WithSecondary(err, configErr)
	}
	sequence := cfg.NewProcessSequence(ctx)
	if output, readErr := os.ReadFile(req.OutputPath); readErr == nil {
		sequence.Snapshot("fixture-output", output)
	} else if err == nil {
		sequence.EvidenceGap("fixture output is missing")
	}
	return sequence.Finish(err)
}

// fixtureNormalize records the first paragraph as a finding and every later
// paragraph as context, then finishes through the finding tool CLI contract.
func fixtureNormalize(req findings.Request) error {
	source, err := os.ReadFile(req.InputPath)
	if err != nil {
		return reviewerClass(reviewer.Codex, reviewer.InvalidRequest, "fixture", "fixture source could not be read")
	}
	statePath := filepath.Join(filepath.Dir(req.OutputPath), "findings.json")
	env := map[string]string{"MAR_FINDINGS_SOURCE": req.InputPath, "MAR_FINDINGS_STATE": statePath}
	tool := func(args []string, entry any) error {
		var stdin bytes.Buffer
		if entry != nil {
			if err := json.NewEncoder(&stdin).Encode(entry); err != nil {
				return err
			}
		}
		var stdout bytes.Buffer
		if findings.RunFindingTool(args, &stdin, &stdout, io.Discard, func(name string) string { return env[name] }) != 0 {
			return reviewerClass(reviewer.Codex, reviewer.InvalidOutput, "fixture", "fixture finding tool rejected "+args[0]+": "+strings.TrimSpace(stdout.String()))
		}
		return nil
	}
	for i, p := range paragraphs(source) {
		body := string(source[p[0]:p[1]])
		entry := map[string]any{"kind": "context", "start_index": p[0], "end_index": p[1], "body": body, "reason": "Fixture positive check."}
		if i == 0 {
			entry = map[string]any{"kind": "finding", "start_index": p[0], "end_index": p[1], "body": body, "comment": "### Fixture finding\n\n" + body}
		}
		if err := tool([]string{"add"}, entry); err != nil {
			return err
		}
	}
	if err := tool([]string{"finish"}, nil); err != nil {
		return err
	}
	state, err := os.ReadFile(statePath)
	if err != nil {
		return reviewerClass(reviewer.Codex, reviewer.InvalidOutput, "fixture", "fixture Normalize state is missing")
	}
	return os.WriteFile(req.OutputPath, state, 0o600)
}

// paragraphs returns byte ranges of maximal runs of nonblank lines, excluding
// the final line terminator.
func paragraphs(source []byte) [][2]int {
	var out [][2]int
	start := -1
	for offset := 0; offset < len(source); {
		end := bytes.IndexByte(source[offset:], '\n')
		if end < 0 {
			end = len(source)
		} else {
			end += offset
		}
		blank := len(bytes.TrimSpace(source[offset:end])) == 0
		if !blank && start < 0 {
			start = offset
		}
		if blank && start >= 0 {
			out = append(out, [2]int{start, offset - 1})
			start = -1
		}
		offset = end + 1
	}
	if start >= 0 {
		out = append(out, [2]int{start, len(bytes.TrimRight(source, "\n"))})
	}
	return out
}

// fixtureGroup groups findings whose normalized comments are identical and
// selects the first member, returning the production consolidation schema.
func fixtureGroup(req findings.Request) error {
	raw, err := os.ReadFile(req.InputPath)
	if err != nil {
		return reviewerClass(reviewer.Codex, reviewer.InvalidRequest, "fixture", "fixture Consolidate input could not be read")
	}
	var input struct {
		Findings []struct {
			ID      string `json:"id"`
			Comment string `json:"comment"`
		} `json:"findings"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		return reviewerClass(reviewer.Codex, reviewer.InvalidRequest, "fixture", "fixture Consolidate input is invalid")
	}
	consolidation := findings.Consolidation{Groups: []findings.FindingGroup{}, Warnings: []findings.FidelityWarning{}}
	index := map[string]int{}
	for _, f := range input.Findings {
		if i, ok := index[f.Comment]; ok {
			consolidation.Groups[i].Members = append(consolidation.Groups[i].Members, f.ID)
			continue
		}
		index[f.Comment] = len(consolidation.Groups)
		consolidation.Groups = append(consolidation.Groups, findings.FindingGroup{Members: []string{f.ID}, Representative: f.ID, Rationale: "Fixture: identical normalized comment."})
	}
	out, err := json.Marshal(consolidation)
	if err != nil {
		return err
	}
	return os.WriteFile(req.OutputPath, out, 0o600)
}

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

// initFixtureRepo commits the fixture README. Git output is never copied into
// the error: failures carry a MAR message naming the git operation.
func initFixtureRepo(ctx context.Context, dir string) (string, error) {
	return initFixtureRepoWithRunner(ctx, dir, githubcli.Run)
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
