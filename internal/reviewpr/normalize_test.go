package reviewpr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
	"github.com/conn-castle/multi-agent-reviewer/internal/finalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

func TestRunExtractionDeadlineNamesFrozenAgent(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex, reviewer.Claude)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0600)
	}, func(context.Context, containerrun.NormalizeJob) ([]int, error) {
		return nil, context.DeadlineExceeded
	})
	env.Prepare = func(_ context.Context, req prepare.Request, _ prepare.Deps) (prepare.Result, error) {
		prepared, err := writePrepared(t, req)
		if err != nil {
			return prepared, err
		}
		settings := reviewsettings.Defaults()
		settings.Normalization = &reviewsettings.AgentSelection{Agent: reviewer.Claude, Selection: reviewsettings.Selection{Model: "haiku", Reasoning: "medium"}}
		prepared.Manifest.Settings = &reviewsettings.Snapshot{Revision: 1, RepositoryID: prepared.Manifest.Repository.ID, Settings: settings}
		prepared.ManifestBytes, err = json.Marshal(prepared.Manifest)
		prepared.ManifestSize, prepared.ManifestSHA256 = artifacts.HashBytes(prepared.ManifestBytes)
		return prepared, err
	}
	result, err := Run(context.Background(), Options{RepoRoot: root, Repository: "acme/widget", PullNumber: 3, Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex}}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil || len(result.Attempts) != 1 {
		t.Fatalf("run did not retain the failed extraction: %+v %v", result, err)
	}
	var failure *reviewer.Error
	if !errors.As(result.Attempts[0].Extraction.Err, &failure) || failure.Provider != reviewer.Claude || failure.Classification != reviewer.TimedOut {
		t.Fatalf("deadline lost the frozen stage agent: %v", result.Attempts[0].Extraction.Err)
	}
}

func TestDockerNormalizerRejectsInvalidAttemptIdentity(t *testing.T) {
	d := &dockerNormalizer{
		runID:    "bad",
		evidence: "normalization/normalize0000001/evidence",
		run: func(context.Context, containerrun.NormalizeJob) ([]int, error) {
			t.Fatal("container must not start with invalid evidence prefix")
			return nil, nil
		},
	}
	err := d.Normalize(context.Background(), normalize.Request{Agent: "codex"})
	if reviewer.Classify(err) != reviewer.InvalidRequest {
		t.Fatalf("class=%s err=%v", reviewer.Classify(err), err)
	}
	if err == nil || !strings.Contains(err.Error(), "invalid attempt identity") {
		t.Fatalf("err=%v", err)
	}
}

func TestDockerNormalizerNamesEvidenceMirrorCause(t *testing.T) {
	logs := captureLogs(t)
	store := newMemoryStore()
	store.failContains = "/evidence/"
	d := &dockerNormalizer{
		store:    store,
		bucket:   "mar-dev-bucket",
		runID:    "abcdefghijklmnop",
		evidence: "normalization/normalize0000001/evidence",
		name:     "pr",
		run: func(_ context.Context, job containerrun.NormalizeJob) ([]int, error) {
			if err := os.MkdirAll(filepath.Join(job.OutputDir, "evidence"), 0o700); err != nil {
				return nil, err
			}
			return nil, os.WriteFile(filepath.Join(job.OutputDir, "evidence", "index.json"), []byte(`{"version":"execution-evidence.v1","complete":true,"chunks":[]}`), 0o600)
		},
	}
	callDir := t.TempDir()
	evidence := &reviewer.EvidenceReference{}
	// The caller's correlation names the normalization attempt the call serves.
	ctx := logctx.With(context.Background(), "normalization_attempt_id", "normalize0000001")
	if err := d.Normalize(ctx, normalize.Request{Agent: "codex",
		Evidence:   evidence,
		InputPath:  filepath.Join(callDir, "input", "model-input"),
		SchemaPath: filepath.Join(callDir, "schema", "schema.json"),
		OutputPath: filepath.Join(callDir, "output", "normalized-output"),
	}); err != nil {
		t.Fatalf("evidence mirror failure replaced a successful normalizer: %v", err)
	}
	if evidence.Complete || evidence.Gap != "local evidence mirror failed: local execution evidence upload failed" {
		t.Fatalf("evidence=%+v", evidence)
	}
	record := logRecord(t, logs, "evidence_mirror_failed")
	if record["level"] != "WARN" || record["detail"] != "local execution evidence upload failed" || record["run_id"] != "abcdefghijklmnop" || record["container"] == "" || record["normalization_attempt_id"] != "normalize0000001" {
		t.Fatalf("record=%v", record)
	}
}

func TestRunRequiresFrozenStageAuthBeforeUploadsOrNativeWork(t *testing.T) {
	t.Setenv("MAR_CLAUDE_SETUP_TOKEN_FILE", "")
	for _, missing := range []string{reviewer.Codex, reviewer.Claude, reviewer.Muse} {
		t.Run(missing, func(t *testing.T) {
			root := t.TempDir()
			setupRepo(t, root, reviewer.Grok, reviewer.Claude, reviewer.Muse)
			if err := os.RemoveAll(containerrun.AuthPath(root, missing)); err != nil {
				t.Fatal(err)
			}
			ids := []string{"abcdefghijklmnop", "aggregatenorm000", "grokattempt00000"}
			env := successEnv(t, root, ids, func(context.Context, containerrun.Job) ([]int, error) {
				t.Fatal("reviewer ran before stage credentials were checked")
				return nil, nil
			}, func(context.Context, containerrun.NormalizeJob) ([]int, error) {
				t.Fatal("normalizer ran without credentials")
				return nil, nil
			})
			env.BuildImages = func(context.Context, string, string, []string) error {
				t.Fatal("images built before stage credentials were checked")
				return nil
			}
			env.Prepare = func(_ context.Context, req prepare.Request, _ prepare.Deps) (prepare.Result, error) {
				prepared, err := writePrepared(t, req)
				if err != nil {
					return prepared, err
				}
				if missing != reviewer.Codex {
					settings := reviewsettings.Defaults()
					settings.Normalization = &reviewsettings.AgentSelection{Agent: reviewer.Claude, Selection: reviewsettings.Selection{Model: "haiku", Reasoning: "medium"}}
					settings.Combination = &reviewsettings.AgentSelection{Agent: reviewer.Muse, Selection: reviewsettings.Selection{Model: "muse-spark-1.3", Reasoning: "high"}}
					prepared.Manifest.Settings = &reviewsettings.Snapshot{Revision: 1, RepositoryID: prepared.Manifest.Repository.ID, Settings: settings}
					prepared.ManifestBytes, err = json.Marshal(prepared.Manifest)
					prepared.ManifestSize, prepared.ManifestSHA256 = artifacts.HashBytes(prepared.ManifestBytes)
				}
				return prepared, err
			}
			result, err := Run(context.Background(), Options{RepoRoot: root, Repository: "acme/widget", PullNumber: 3, Bucket: "mar-dev-bucket", Providers: []string{reviewer.Grok}}, env)
			var failure *reviewer.Error
			wantReason := "normalizer_auth_missing"
			if missing == reviewer.Codex {
				wantReason = "codex_auth_missing"
			}
			if !errors.As(err, &failure) || failure.Provider != missing || failure.Classification != reviewer.AuthenticationRequired || !result.Failed || result.Completed || result.Reason != wantReason {
				t.Fatalf("missing frozen stage auth lost its diagnosis: result=%+v err=%v", result, err)
			}
			if len(env.Store.(*memoryStore).objects) != 0 {
				t.Fatal("stage auth failure uploaded run artifacts")
			}
		})
	}
}

func TestRunBuildsCodexImageForNormalizer(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Grok)
	var built []string
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "grokattempt00000"}
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, writeApprovedNormalized)
	env.BuildImages = func(_ context.Context, _, _ string, providers []string) error {
		built = append([]string(nil), providers...)
		return nil
	}
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Grok},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(built) != 2 || built[0] != reviewer.Grok || built[1] != reviewer.Codex {
		t.Fatalf("built=%v", built)
	}
}

func TestRunBuildsAndUsesFrozenStageAgentImages(t *testing.T) {
	for _, tc := range []struct {
		combination string
		setupToken  bool
	}{{reviewer.Muse, false}, {reviewer.Claude, false}, {reviewer.Claude, true}} {
		t.Run(tc.combination+"/setup-token="+strconv.FormatBool(tc.setupToken), func(t *testing.T) {
			root := t.TempDir()
			setupRepo(t, root, reviewer.Grok, reviewer.Claude, reviewer.Muse)
			if err := os.RemoveAll(containerrun.AuthPath(root, reviewer.Codex)); err != nil {
				t.Fatal(err)
			}
			tokenFile := ""
			if tc.setupToken {
				tokenFile = filepath.Join(root, "claude-setup-token")
				if err := os.WriteFile(tokenFile, []byte("synthetic-token"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.RemoveAll(containerrun.AuthPath(root, reviewer.Claude)); err != nil {
					t.Fatal(err)
				}
				t.Setenv("MAR_CLAUDE_SETUP_TOKEN_FILE", tokenFile)
			} else {
				t.Setenv("MAR_CLAUDE_SETUP_TOKEN_FILE", "")
			}
			wantBuilt := []string{reviewer.Grok, reviewer.Claude}
			if tc.combination != reviewer.Claude {
				wantBuilt = append(wantBuilt, tc.combination)
			}
			ids := []string{"abcdefghijklmnop", "aggregatenorm000", "grokattempt00000"}
			var built []string
			seen := map[string]string{}
			env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
				return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0600)
			}, func(ctx context.Context, job containerrun.NormalizeJob) ([]int, error) {
				seen[job.Operation] = job.Provider
				if job.Provider == reviewer.Claude && job.ClaudeSetupTokenFile != tokenFile {
					t.Errorf("Claude stage lost setup-token source: %+v", job)
				}
				if job.Image != containerrun.ImageName(job.Provider) || job.Auth != containerrun.AuthPath(root, job.Provider) || !slices.Contains(built, job.Provider) {
					t.Errorf("stage ran without its configured image/auth: %+v; built=%v", job, built)
				}
				return writeApprovedNormalized(ctx, job)
			})
			env.Prepare = func(_ context.Context, req prepare.Request, _ prepare.Deps) (prepare.Result, error) {
				prepared, err := writePrepared(t, req)
				if err != nil {
					return prepared, err
				}
				settings := reviewsettings.Defaults()
				settings.Normalization = &reviewsettings.AgentSelection{Agent: reviewer.Claude, Selection: reviewsettings.Selection{Model: "haiku", Reasoning: "medium"}}
				settings.Combination = &reviewsettings.AgentSelection{Agent: tc.combination, Selection: reviewsettings.Selection{Model: "fixture-model", Reasoning: "high"}}
				prepared.Manifest.Settings = &reviewsettings.Snapshot{Revision: 1, RepositoryID: prepared.Manifest.Repository.ID, Settings: settings}
				prepared.ManifestBytes, err = json.Marshal(prepared.Manifest)
				if err != nil {
					return prepared, err
				}
				prepared.ManifestSize, prepared.ManifestSHA256 = artifacts.HashBytes(prepared.ManifestBytes)
				return prepared, nil
			}
			env.BuildImages = func(_ context.Context, _, _ string, providers []string) error {
				built = append([]string(nil), providers...)
				return nil
			}
			result, err := Run(context.Background(), Options{RepoRoot: root, Repository: "acme/widget", PullNumber: 3, Bucket: "mar-dev-bucket", Providers: []string{reviewer.Grok}}, env)
			if err != nil || result.Failed || !slices.Equal(built, wantBuilt) || seen[string(normalize.OpExtract)] != reviewer.Claude || seen[string(normalize.OpGroup)] != tc.combination {
				t.Fatalf("configured stages did not complete with their own images: built=%v stages=%v result=%+v err=%v", built, seen, result, err)
			}

		})
	}
}

func TestAllFailedProvidersSkipNormalizationAndStillFinalize(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex, reviewer.Grok)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001", "grokattempt00000"}
	normalizeCalled := false
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, &containerrun.ExitError{Code: 1}
	}, func(_ context.Context, job containerrun.NormalizeJob) ([]int, error) {
		normalizeCalled = true
		t.Fatal("normalizer ran after every committed provider failed")
		return nil, nil
	})
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex, reviewer.Grok},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil || result.Failed {
		t.Fatalf("committed provider failures failed the aggregate: err=%v failed=%v", err, result.Failed)
	}
	if normalizeCalled {
		t.Fatal("normalizer ran after every committed provider failed")
	}
	if result.Normalization != nil {
		t.Fatalf("skipped normalization was retained: %+v", result.Normalization)
	}
	if result.Preview != "" {
		t.Fatal("skipped normalization produced a preview")
	}
	if result.Finalization == nil || result.Finalization.Publication != nil {
		t.Fatalf("all-failed run was published: %+v", result.Finalization)
	}
	if result.Finalization.Outcome != "failed" || result.Finalization.Classification != "" {
		t.Fatalf("all-failed classification=%q outcome=%q", result.Finalization.Classification, result.Finalization.Outcome)
	}
	store := env.Store.(*memoryStore)
	for _, key := range []string{
		"runs/abcdefghijklmnop/normalization/aggregatenorm000/manifest.json",
		"runs/abcdefghijklmnop/normalization/aggregatenorm000/model-input",
	} {
		if _, ok := store.objects[key]; ok {
			t.Fatalf("skipped normalization uploaded %s", key)
		}
	}
}

func TestGroupingFailureIsRecordedWithoutPublication(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex, reviewer.Grok)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001", "grokattempt00000"}
	var printed []string
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, func(ctx context.Context, job containerrun.NormalizeJob) ([]int, error) {
		if job.Operation == string(normalize.OpExtract) {
			return writeApprovedNormalized(ctx, job)
		}
		return nil, os.WriteFile(filepath.Join(job.OutputDir, job.OutputFile), []byte("{"), 0o600)
	})
	env.Printer = func(line string) { printed = append(printed, line) }
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex, reviewer.Grok},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil || result.Failed {
		t.Fatalf("recorded grouping failure failed the aggregate: err=%v failed=%v", err, result.Failed)
	}
	for _, attempt := range result.Attempts {
		if attempt.ExtractionStatus != manifests.ExtractionRecorded {
			t.Fatalf("%s extraction=%s err=%v", attempt.Provider, attempt.ExtractionStatus, attempt.Extraction.Err)
		}
	}
	if result.Normalization == nil || reviewer.Classify(result.Normalization.Err) != reviewer.InvalidOutput {
		t.Fatalf("normalization=%+v", result.Normalization)
	}
	_, wantRaw := artifacts.HashBytes([]byte("{"))
	if result.Normalization.Manifest.RawModelOutputSHA256 != wantRaw {
		t.Fatalf("invalid JSON dropped raw digest: %s", result.Normalization.Manifest.RawModelOutputSHA256)
	}
	if result.Preview != "" {
		t.Fatal("failed normalization produced a preview")
	}
	if result.Normalization.Manifest.Instruction == nil || result.Normalization.Manifest.OutputSchema == nil {
		t.Fatal("invalid JSON attempt did not retain instruction and schema identities")
	}
	if result.Finalization == nil || result.Finalization.Publication != nil {
		t.Fatalf("failed normalization was published: %+v", result.Finalization)
	}
	store := env.Store.(*memoryStore)
	decodeStored(t, store, "runs/abcdefghijklmnop/normalization/aggregatenorm000/manifest.json", manifests.DecodeNormalizationAttempt)
	summary := strings.Join(printed, "\n")
	if !strings.Contains(summary, "codex") || !strings.Contains(summary, "native-output") || !strings.Contains(summary, "recorded") {
		t.Fatalf("successful artifacts missing from summary:\n%s", summary)
	}
}

// Extraction starts as soon as a branch's native manifest commits. The slow
// sibling is held until the fast branch's extraction container has started,
// so a hidden all-reviewers barrier deadlocks into this test's timeout.
func TestExtractionStartsBeforeSlowSiblingFinishes(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex, reviewer.Grok)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001", "grokattempt00000"}
	fastExtracting := make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	var extractJobs []containerrun.NormalizeJob
	var events []string
	record := func(event string) {
		mu.Lock()
		events = append(events, event)
		mu.Unlock()
	}
	groupCalls := 0
	env := successEnv(t, root, ids, func(ctx context.Context, job containerrun.Job) ([]int, error) {
		if job.Provider == reviewer.Grok {
			select {
			case <-fastExtracting:
			case <-time.After(10 * time.Second):
				t.Error("slow sibling review finished before the fast branch was extracted")
			}
		}
		record("review-done:" + job.Provider)
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte(job.Provider+" review\n"), 0o600)
	}, func(ctx context.Context, job containerrun.NormalizeJob) ([]int, error) {
		if job.Operation == string(normalize.OpGroup) {
			mu.Lock()
			groupCalls++
			mu.Unlock()
			record("group")
			return writeApprovedNormalized(ctx, job)
		}
		input, err := os.ReadFile(filepath.Join(job.InputDir, job.InputFile))
		if err != nil {
			return nil, err
		}
		provider := strings.TrimSuffix(strings.TrimSuffix(string(input), "\n"), " review")
		mu.Lock()
		extractJobs = append(extractJobs, job)
		mu.Unlock()
		record("extract:" + provider)
		if provider == reviewer.Codex {
			once.Do(func() { close(fastExtracting) })
		}
		return writeApprovedNormalized(ctx, job)
	})
	db := env.Database.(*testDatabase)
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex, reviewer.Grok},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil || result.Failed {
		t.Fatalf("err=%v failed=%v", err, result.Failed)
	}
	order := strings.Join(events, ",")
	if !strings.Contains(order, "extract:grok") || strings.Index(order, "extract:codex") > strings.Index(order, "review-done:grok") {
		t.Fatalf("fast branch waited for the slow sibling: %s", order)
	}
	if !strings.HasSuffix(order, ",group") || groupCalls != 1 {
		t.Fatalf("grouping must run once after every branch: %s", order)
	}
	if len(extractJobs) != 2 {
		t.Fatalf("extract jobs=%d", len(extractJobs))
	}
	a, b := extractJobs[0], extractJobs[1]
	if a.Name == b.Name || a.InputDir == b.InputDir || a.OutputDir == b.OutputDir || a.SchemaDir == b.SchemaDir {
		t.Fatalf("extractions shared private state:\n%+v\n%+v", a, b)
	}
	for _, attempt := range result.Attempts {
		if attempt.ExtractionStatus != manifests.ExtractionRecorded || !stage.ExtractionCommitted(attempt.Extraction) {
			t.Fatalf("%s extraction=%s err=%v", attempt.Provider, attempt.ExtractionStatus, attempt.Extraction.Err)
		}
		if len(attempt.Extraction.Findings) != 1 || !strings.Contains(attempt.Extraction.Findings[0].Text, attempt.Provider+" review") {
			t.Fatalf("%s extraction findings=%+v", attempt.Provider, attempt.Extraction.Findings)
		}
	}
	if result.Normalization == nil || result.Normalization.Review == nil || len(db.records) != 1 || result.Finalization == nil || result.Finalization.Publication == nil {
		t.Fatalf("expected one grouped publication: norm=%+v records=%d fin=%+v", result.Normalization, len(db.records), result.Finalization)
	}
	for _, want := range []string{"codex review", "grok review", "2 of 2 reviewers completed."} {
		if !strings.Contains(result.Normalization.Review.OverallMarkdown, want) {
			t.Fatalf("published review lost %q: %s", want, result.Normalization.Review.OverallMarkdown)
		}
	}
	store := env.Store.(*memoryStore)
	for _, key := range []string{reviewer.Codex, reviewer.Grok} {
		m := decodeStored(t, store, "runs/abcdefghijklmnop/extraction/"+key+"/aggregatenorm000/manifest.json", manifests.DecodeExtractionAttempt)
		if m.Outcome != "success" || m.ExecutionEvidence == nil || !strings.HasPrefix(m.ExecutionEvidence.Path, "extraction/"+key+"/aggregatenorm000/evidence/") {
			t.Fatalf("%s extraction manifest=%+v", key, m)
		}
	}
	norm := decodeStored(t, store, "runs/abcdefghijklmnop/normalization/aggregatenorm000/manifest.json", manifests.DecodeNormalizationAttempt)
	if norm.Input == nil || len(norm.Input.Providers) != 2 {
		t.Fatalf("grouping input=%+v", norm.Input)
	}
	for _, p := range norm.Input.Providers {
		ext := result.Attempts[0].Extraction
		if p.Provider == reviewer.Grok {
			ext = result.Attempts[1].Extraction
		}
		if p.Extraction == nil || p.Extraction.Path != ext.ManifestPath || p.Extraction.SHA256 != ext.ManifestSHA256 {
			t.Fatalf("%s grouping did not bind the committed extraction: %+v want %s", p.Provider, p.Extraction, ext.ManifestPath)
		}
	}
}

// A failed extraction is terminal for its branch, never zero findings: the
// sibling still extracts, grouping is not called, and nothing is published.
func TestExtractionFailureBlocksPublicationAndKeepsSibling(t *testing.T) {
	for name, failure := range map[string]struct {
		extract func(containerrun.NormalizeJob) ([]int, error)
		class   reviewer.Classification
	}{
		"invalid-output": {func(job containerrun.NormalizeJob) ([]int, error) {
			return nil, os.WriteFile(filepath.Join(job.OutputDir, job.OutputFile), []byte(`{"version":"source-extraction.v4"}`), 0o600)
		}, reviewer.InvalidOutput},
		"container-launch": {func(containerrun.NormalizeJob) ([]int, error) {
			return nil, reviewerClass(reviewer.Codex, reviewer.LaunchFailed, "docker-run", "normalizer container could not start")
		}, reviewer.LaunchFailed},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			setupRepo(t, root, reviewer.Codex, reviewer.Grok)
			ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001", "grokattempt00000"}
			groupCalled := false
			env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
				return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte(job.Provider+" review\n"), 0o600)
			}, func(ctx context.Context, job containerrun.NormalizeJob) ([]int, error) {
				if job.Operation == string(normalize.OpGroup) {
					groupCalled = true
					return writeApprovedNormalized(ctx, job)
				}
				if strings.HasPrefix(job.Name, "mar-extract-codex-") {
					return failure.extract(job)
				}
				return writeApprovedNormalized(ctx, job)
			})
			var printed []string
			env.Printer = func(line string) { printed = append(printed, line) }
			result, err := Run(context.Background(), Options{
				RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
				Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex, reviewer.Grok},
			}, env)
			if result.RunDir != "" {
				t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
			}
			if err != nil || result.Failed {
				t.Fatalf("committed extraction failure was not a recorded outcome: err=%v failed=%v", err, result.Failed)
			}
			codex, grok := result.Attempts[0], result.Attempts[1]
			if codex.Manifest.Outcome != "success" || codex.ExtractionStatus != manifests.ExtractionFailed || !stage.ExtractionCommitted(codex.Extraction) {
				t.Fatalf("codex native=%s extraction=%s committed=%v", codex.Manifest.Outcome, codex.ExtractionStatus, stage.ExtractionCommitted(codex.Extraction))
			}
			if got := reviewer.Classify(codex.Extraction.Err); got != failure.class || codex.Extraction.Manifest.Classification != string(failure.class) {
				t.Fatalf("extraction class=%s manifest=%s err=%v", got, codex.Extraction.Manifest.Classification, codex.Extraction.Err)
			}
			if grok.ExtractionStatus != manifests.ExtractionRecorded {
				t.Fatalf("sibling extraction=%s err=%v", grok.ExtractionStatus, grok.Extraction.Err)
			}
			if groupCalled {
				t.Fatal("grouping ran without every successful review's extraction")
			}
			if result.Normalization == nil || result.Normalization.Manifest.Outcome != "failed" || result.Normalization.Review != nil || result.Preview != "" {
				t.Fatalf("normalization=%+v", result.Normalization)
			}
			if result.Finalization == nil || result.Finalization.Publication != nil {
				t.Fatalf("partial extraction was published: %+v", result.Finalization)
			}
			store := env.Store.(*memoryStore)
			m := decodeStored(t, store, "runs/abcdefghijklmnop/extraction/codex/aggregatenorm000/manifest.json", manifests.DecodeExtractionAttempt)
			if m.Outcome != "failed" || m.ExtractionOutput != nil {
				t.Fatalf("stored codex extraction=%+v", m)
			}
			decodeStored(t, store, "runs/abcdefghijklmnop/normalization/aggregatenorm000/manifest.json", manifests.DecodeNormalizationAttempt)
			var row []string
			for _, line := range printed {
				if fields := strings.Fields(line); len(fields) > 0 && fields[0] == reviewer.Codex {
					row = fields
				}
			}
			if len(row) < 2 || row[len(row)-2] != string(manifests.ExtractionFailed) || row[len(row)-1] != string(failure.class) {
				t.Fatalf("summary hid the extraction failure:\n%s", strings.Join(printed, "\n"))
			}
		})
	}
}

// Fidelity warnings are advisory: the selected comment publishes unchanged
// and the warning stays visible by finding identity only.
func TestFidelityWarningPublishesAndIsReported(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	reason := "The comment drops the source's condition."
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("Maybe a panic when empty.\n"), 0o600)
	}, func(ctx context.Context, job containerrun.NormalizeJob) ([]int, error) {
		if job.Operation == string(normalize.OpExtract) {
			return nil, writeFindingToolFixture(job, map[string]any{"comment": "### Panic\n\nThis always panics."})
		}
		input, err := os.ReadFile(filepath.Join(job.InputDir, job.InputFile))
		if err != nil {
			return nil, err
		}
		return nil, writeGroupingFixture(job, input, []normalize.FidelityWarning{{FindingID: "codex-entry-1", Reason: reason}})
	})
	var printed []string
	env.Printer = func(line string) { printed = append(printed, line) }
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil || result.Failed {
		t.Fatalf("advisory warning failed the run: err=%v", err)
	}
	if result.Finalization == nil || result.Finalization.Publication == nil || result.Normalization.Review == nil {
		t.Fatalf("warning blocked publication: %+v", result.Finalization)
	}
	if !strings.Contains(result.Normalization.Review.OverallMarkdown, "### Panic\n\nThis always panics.") {
		t.Fatalf("selected comment was not published unchanged: %s", result.Normalization.Review.OverallMarkdown)
	}
	if len(result.Normalization.Warnings) != 1 || result.Normalization.Warnings[0].FindingID != "codex-entry-1" || !result.Normalization.Warnings[0].Selected {
		t.Fatalf("warnings=%+v", result.Normalization.Warnings)
	}
	summary := strings.Join(printed, "\n")
	if !strings.Contains(summary, "fidelity-warnings: codex-entry-1") || strings.Contains(summary, reason) {
		t.Fatalf("summary must name the finding without the protected reason:\n%s", summary)
	}
}

func TestNormalizationClassifiesAuthFailureOnLaterCall(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	var calls []string
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, func(_ context.Context, job containerrun.NormalizeJob) ([]int, error) {
		calls = append(calls, job.Operation)
		if job.Operation == string(normalize.OpExtract) {
			return writeApprovedNormalized(context.Background(), job)
		}
		status := []byte(`{"classification":"authentication_required","phase":"auth","message":"need login"}`)
		if err := os.WriteFile(filepath.Join(job.OutputDir, "status.json"), status, 0o600); err != nil {
			return nil, err
		}
		return nil, &containerrun.ExitError{Code: 1}
	})
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil || result.Failed {
		t.Fatalf("recorded later-call auth failure failed the aggregate: err=%v failed=%v", err, result.Failed)
	}
	if len(calls) < 2 {
		t.Fatalf("later call was not attempted: %v", calls)
	}
	if result.Normalization == nil || reviewer.Classify(result.Normalization.Err) != reviewer.AuthenticationRequired {
		t.Fatalf("lost later-call auth classification: %+v", result.Normalization)
	}
}

func TestOffDiffFindingIsRoutedToOverallBody(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("Specific finding."), 0o600)
	}, func(_ context.Context, job containerrun.NormalizeJob) ([]int, error) {
		if job.Operation == string(normalize.OpExtract) {
			return nil, writeFindingToolFixture(job, map[string]any{"comment": "### Specific\n\nSpecific finding.", "path": "README", "line": 99, "side": "RIGHT"})
		}
		return writeApprovedNormalized(context.Background(), job)
	})
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil {
		t.Fatal(err)
	}
	norm := result.Normalization
	if norm == nil || norm.Review == nil {
		t.Fatal("missing canonical review")
	}
	if len(norm.Review.InlineComments) != 0 {
		t.Fatalf("off-diff finding stayed inline: %#v", norm.Review.InlineComments)
	}
	if !strings.Contains(norm.Review.OverallMarkdown, "Specific finding.") {
		t.Fatalf("overall body lost general-routed finding: %s", norm.Review.OverallMarkdown)
	}
	if !strings.Contains(result.Preview, "Specific finding.") {
		t.Fatalf("preview=%s", result.Preview)
	}
	store, ok := env.Store.(*memoryStore)
	if !ok {
		t.Fatal("store")
	}
	raw := store.objects["runs/abcdefghijklmnop/normalization/aggregatenorm000/normalized-output"]
	if bytes.Contains(raw, []byte(`"line": 99`)) {
		t.Fatalf("canonical artifact kept off-diff inline: %s", raw)
	}
	var stored normalize.Review
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if got, err := renderPreview(result.RunID, result.Prepared.HeadCommit, stored); err != nil || got != result.Preview {
		t.Fatalf("preview diverged from stored canonical result\nwant: %s\ngot: %s", got, result.Preview)
	}
	if !strings.Contains(result.Preview, finalize.MarkerLine(result.RunID)) {
		t.Fatalf("preview missing publication marker: %s", result.Preview)
	}
}

func TestNormalizationCredentialIsDiscarded(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	secret := `{"groups":[],"warnings":[{"finding_id":"token sk-ant-api03-` + strings.Repeat("A", 24) + `","reason":"x"}]}`
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, func(ctx context.Context, job containerrun.NormalizeJob) ([]int, error) {
		if job.Operation == string(normalize.OpExtract) {
			return writeApprovedNormalized(ctx, job)
		}
		return nil, os.WriteFile(filepath.Join(job.OutputDir, job.OutputFile), []byte(secret), 0o600)
	})
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil {
		t.Fatalf("recorded credential rejection failed the aggregate: %v", err)
	}
	norm := result.Normalization
	if norm == nil || norm.Manifest.NormalizedOutput != nil || norm.Manifest.DiscardedNormalizedOutput == nil {
		t.Fatalf("manifest=%+v", norm)
	}
	store, ok := env.Store.(*memoryStore)
	if !ok {
		t.Fatal("store")
	}
	prefix := "runs/abcdefghijklmnop/normalization/aggregatenorm000/"
	if _, exists := store.objects[prefix+"normalized-output"]; exists {
		t.Fatal("rejected normalized body was uploaded")
	}
	instruction, _, err := normalize.InstructionFor(normalize.OpGroup)
	if err != nil {
		t.Fatal(err)
	}
	if string(store.objects[prefix+"instruction"]) != instruction {
		t.Fatal("credential rejection dropped the retained grouping instruction")
	}
	for key, body := range store.objects {
		if strings.HasPrefix(key, prefix) && bytes.Contains(body, []byte("sk-ant-")) {
			t.Fatalf("%s leaked a credential", key)
		}
	}
	if result.Preview != "" || (result.Finalization != nil && result.Finalization.Publication != nil) {
		t.Fatal("rejected content was previewed or published")
	}
}

func TestNormalizationArtifactsLinkIdentitiesAndUploadOrder(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	inner := newMemoryStore()
	ordered := &orderStore{inner: inner}
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, writeApprovedNormalized)
	env.Store = ordered
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil {
		t.Fatal(err)
	}
	nativeKey := "runs/abcdefghijklmnop/providers/codex/review/codexattempt0001/native-output"
	if string(inner.objects[nativeKey]) != "useful review\n" {
		t.Fatalf("native output changed: %q", inner.objects[nativeKey])
	}
	extPrefix := "runs/abcdefghijklmnop/extraction/codex/aggregatenorm000/"
	normPrefix := "runs/abcdefghijklmnop/normalization/aggregatenorm000/"
	order := []string{
		nativeKey,
		"runs/abcdefghijklmnop/providers/codex/review/codexattempt0001/manifest.json",
		extPrefix + "extraction-output",
		extPrefix + "manifest.json",
		normPrefix + "normalized-output",
		normPrefix + "manifest.json",
	}
	at := -1
	for _, key := range order {
		i := ordered.index(key)
		if i <= at {
			t.Fatalf("%s uploaded out of order: %v", key, ordered.keys)
		}
		at = i
	}
	for _, key := range ordered.keys {
		if strings.HasPrefix(key, extPrefix) && key != extPrefix+"manifest.json" && ordered.index(key) > ordered.index(extPrefix+"manifest.json") {
			t.Fatalf("extraction object %s followed its manifest", key)
		}
		if strings.HasPrefix(key, normPrefix) && key != normPrefix+"manifest.json" && ordered.index(key) > ordered.index(normPrefix+"manifest.json") {
			t.Fatalf("normalization object %s followed its manifest", key)
		}
		if strings.HasPrefix(key, extPrefix) && strings.HasSuffix(key, "native-output") {
			t.Fatal("extraction copied the canonical native source")
		}
	}
	for _, obsolete := range []string{"model-input", "draft-output"} {
		if _, ok := inner.objects[normPrefix+obsolete]; ok {
			t.Fatalf("obsolete aggregate object %s was written", obsolete)
		}
	}
	ext := decodeStored(t, inner, extPrefix+"manifest.json", manifests.DecodeExtractionAttempt)
	if ext.Input == nil || ext.Input.Source.Path != "providers/codex/review/codexattempt0001/native-output" || ext.Input.ProviderAttempt.Path != "providers/codex/review/codexattempt0001/manifest.json" {
		t.Fatalf("extraction input linkage=%+v", ext.Input)
	}
	extInstruction, extVersion, err := normalize.InstructionFor(normalize.OpExtract)
	if err != nil {
		t.Fatal(err)
	}
	if ext.Instruction == nil || ext.Instruction.Version != extVersion || string(inner.objects[extPrefix+"instruction"]) != extInstruction {
		t.Fatalf("extraction instruction identity=%+v", ext.Instruction)
	}
	norm := decodeStored(t, inner, normPrefix+"manifest.json", manifests.DecodeNormalizationAttempt)
	if norm.Input == nil || norm.Input.Diff.Path != "diff.patch" || len(norm.Input.Providers) != 1 {
		t.Fatalf("input linkage=%+v", norm.Input)
	}
	link := norm.Input.Providers[0].Extraction
	if link == nil || link.Path != "extraction/codex/aggregatenorm000/manifest.json" || link.SHA256 != result.Attempts[0].Extraction.ManifestSHA256 {
		t.Fatalf("grouping extraction link=%+v", link)
	}
	if norm.NormalizedOutput == nil || norm.CallLog == nil || norm.Warnings == nil {
		t.Fatalf("output identity=%+v", norm)
	}
	groupInstruction, groupVersion, err := normalize.InstructionFor(normalize.OpGroup)
	if err != nil {
		t.Fatal(err)
	}
	if norm.Instruction == nil || norm.Instruction.Version != groupVersion || string(inner.objects[normPrefix+"instruction"]) != groupInstruction {
		t.Fatalf("instruction identity=%+v", norm.Instruction)
	}
	wantSchema, err := os.ReadFile(filepath.Join(root, "schemas", normalize.SchemaFileName))
	if err != nil {
		t.Fatal(err)
	}
	if norm.OutputSchema == nil || norm.OutputSchema.Version != normalize.SchemaVersion || !bytes.Equal(inner.objects[normPrefix+"output-schema"], wantSchema) {
		t.Fatalf("schema identity=%+v", norm.OutputSchema)
	}
}

// decodeStored strictly revalidates a stored manifest with the runtime decoder.
func decodeStored[T any](t *testing.T, store *memoryStore, key string, decode func([]byte) (T, error)) T {
	t.Helper()
	store.mu.Lock()
	raw, ok := store.objects[key]
	store.mu.Unlock()
	if !ok {
		t.Fatalf("missing %s", key)
	}
	m, err := decode(raw)
	if err != nil {
		t.Fatalf("stored %s: %v\n%s", key, err, raw)
	}
	return m
}

func TestIndependentReviewExtractionAndGroupingDeadlines(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	var reviewRemain time.Duration
	var mu sync.Mutex
	stageRemain := map[string]time.Duration{}
	env := successEnv(t, root, ids, func(ctx context.Context, job containerrun.Job) ([]int, error) {
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Error("review context has no deadline")
			return nil, nil
		}
		reviewRemain = time.Until(deadline)
		time.Sleep(150 * time.Millisecond)
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, func(ctx context.Context, job containerrun.NormalizeJob) ([]int, error) {
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Errorf("%s context has no deadline", job.Operation)
			return nil, nil
		}
		mu.Lock()
		stageRemain[job.Operation] = time.Until(deadline)
		mu.Unlock()
		return writeApprovedNormalized(ctx, job)
	})
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex},
		Timeout: 800 * time.Millisecond,
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil {
		t.Fatal(err)
	}
	if reviewRemain > time.Second {
		t.Fatalf("review budget=%s", reviewRemain)
	}
	for _, op := range []normalize.Operation{normalize.OpExtract, normalize.OpGroup} {
		if remain := stageRemain[string(op)]; remain < normalize.DefaultTimeout-time.Minute {
			t.Fatalf("%s did not get its own deadline: review=%s %s=%s", op, reviewRemain, op, remain)
		}
	}
}

// An extraction whose manifest cannot be committed has no durable outcome:
// the run fails loudly and grouping records the missing extraction.
func TestUncommittedExtractionFailsRun(t *testing.T) {
	logs := captureLogs(t)
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, writeApprovedNormalized)
	store := env.Store.(*memoryStore)
	store.failKey = "runs/abcdefghijklmnop/extraction/codex/aggregatenorm000/manifest.json"
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err == nil || !result.Failed || reviewer.Classify(err) != ClassificationArtifactTransfer {
		t.Fatalf("uncommitted extraction did not fail the run: err=%v failed=%v", err, result.Failed)
	}
	codex := result.Attempts[0]
	if codex.ExtractionStatus != manifests.ExtractionFailed || stage.ExtractionCommitted(codex.Extraction) {
		t.Fatalf("extraction=%s committed=%v", codex.ExtractionStatus, stage.ExtractionCommitted(codex.Extraction))
	}
	if result.Normalization == nil || result.Normalization.Manifest.Outcome != "failed" || !strings.Contains(result.Normalization.Manifest.Failure, "no committed extraction") {
		t.Fatalf("grouping did not record the missing extraction: %+v", result.Normalization)
	}
	if result.Finalization == nil || result.Finalization.Publication != nil {
		t.Fatalf("missing extraction was published: %+v", result.Finalization)
	}
	provider := logRecord(t, logs, "review_pr_provider_completed")
	if provider["level"] != "WARN" || provider["provider"] != reviewer.Codex || provider["extraction"] != string(manifests.ExtractionFailed) || provider["extraction_classification"] != string(ClassificationArtifactTransfer) {
		t.Fatalf("provider record=%v", provider)
	}
	completed := logRecord(t, logs, "review_pr_completed")
	if completed["level"] != "ERROR" || completed["failed"] != true || completed["run_id"] != "abcdefghijklmnop" || completed["classification"] != string(ClassificationArtifactTransfer) || completed["phase"] == "" || completed["detail"] == "" {
		t.Fatalf("completion record=%v", completed)
	}
}

func TestPreviewRendersCanonicalEventAndComments(t *testing.T) {
	runID := "abcdefghijklmnop"
	head := strings.Repeat("b", 40)
	got, err := renderPreview(runID, head, normalize.Review{
		Event:           normalize.EventRequestChanges,
		OverallMarkdown: "Please fix the widget.",
		InlineComments: []normalize.InlineComment{{
			Body: "Rename this.",
			Path: "README",
			Line: 1,
			Side: normalize.SideRight,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"multi-agent review preview", "event: COMMENT", "Please fix the widget.", `"README" RIGHT:1`, "Rename this.", "# Multi-agent review", finalize.MarkerLine(runID)} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %s", want, got)
		}
	}
}

func TestPreviewOmitsFileCommentSection(t *testing.T) {
	got, err := renderPreview("abcdefghijklmnop", strings.Repeat("b", 40), normalize.Review{
		Event:           normalize.EventRequestChanges,
		OverallMarkdown: "Check previous navigation in ReviewDetail.",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "file comments:") {
		t.Fatalf("preview still renders file comments: %s", got)
	}
	if !strings.Contains(got, "Check previous navigation in ReviewDetail.") || !strings.Contains(got, "inline comments: none") {
		t.Fatalf("preview=%s", got)
	}
}

func TestPreviewQuotesControlCharactersInPath(t *testing.T) {
	got, err := renderPreview("abcdefghijklmnop", strings.Repeat("b", 40), normalize.Review{
		Event:           normalize.EventApprove,
		OverallMarkdown: "Looks good.",
		InlineComments: []normalize.InlineComment{{
			Body: "Check this.", Path: "odd\nname.go", Line: 1, Side: normalize.SideRight,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "odd\nname.go") || !strings.Contains(got, `"odd\nname.go"`) {
		t.Fatalf("path was not escaped: %q", got)
	}
}

func TestPreviewReportsRenderFailure(t *testing.T) {
	logs := captureLogs(t)
	review := normalize.Review{Event: normalize.EventApprove, OverallMarkdown: "Looks good."}
	_, renderErr := renderPreview("abcdefghijklmnop", "not-a-commit", review)
	if renderErr == nil {
		t.Fatal("invalid head rendered")
	}
	detail := reviewer.FailureMessage(renderErr)
	if !strings.Contains(detail, "review commit is invalid") {
		t.Fatalf("render failure is not MAR-authored: %q", detail)
	}
	if got := previewOrReason("abcdefghijklmnop", normalize.Attribution{AttemptID: "aggregatenorm000"}, "not-a-commit", review); got != "preview unavailable: "+detail {
		t.Fatalf("preview=%q", got)
	}
	record := logRecord(t, logs, "preview_render_failed")
	if record["level"] != "ERROR" || record["run_id"] != "abcdefghijklmnop" || record["normalization_attempt_id"] != "aggregatenorm000" || record["detail"] != detail {
		t.Fatalf("record=%v", record)
	}
}

func TestPublicationDoesNotFetchDiffAfterNormalization(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	counted := &countingGetStore{inner: newMemoryStore()}
	var getsAtNormalize int
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, func(ctx context.Context, job containerrun.NormalizeJob) ([]int, error) {
		getsAtNormalize = counted.diffGets()
		return writeApprovedNormalized(ctx, job)
	})
	env.Store = counted
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil {
		t.Fatal(err)
	}
	if result.Finalization == nil || result.Finalization.Publication == nil {
		t.Fatalf("expected published finalization: %+v", result.Finalization)
	}
	after := counted.diffGets()
	if after != getsAtNormalize {
		t.Fatalf("orchestrator reread verified diff: at-normalize=%d after=%d keys=%v", getsAtNormalize, after, counted.keys)
	}
}

func TestNormalizerInputIsMaterializedFromS3NotProviderMemory(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	var sawInput string
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, func(_ context.Context, job containerrun.NormalizeJob) ([]int, error) {
		input, err := os.ReadFile(filepath.Join(job.InputDir, "model-input"))
		if err != nil {
			return nil, err
		}
		if job.Operation == string(normalize.OpExtract) {
			sawInput = string(input)
		}
		if job.InputDir == filepath.Join(filepath.Dir(job.OutputDir), "output") {
			t.Error("normalizer reused the provider output directory")
			return nil, nil
		}
		return writeApprovedNormalized(context.Background(), job)
	})
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sawInput, "useful review") {
		t.Fatalf("native missing from composed input=%q", sawInput)
	}
	if strings.Contains(sawInput, "diff --git") {
		t.Fatal("text extraction unnecessarily repeats the full diff")
	}
}

func successEnv(t *testing.T, root string, ids []string, run func(context.Context, containerrun.Job) ([]int, error), normalizeFn func(context.Context, containerrun.NormalizeJob) ([]int, error)) Env {
	t.Helper()
	var idMu sync.Mutex
	return Env{
		Store:  newMemoryStore(),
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
		RunContainer: run,
		RunNormalize: normalizeFn,
		Printer:      func(string) {},
		Database:     &testDatabase{},
		Publisher:    testPublisher{},
	}
}

type orderStore struct {
	inner *memoryStore
	mu    sync.Mutex
	keys  []string
}

func (o *orderStore) index(key string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	for i, k := range o.keys {
		if k == key {
			return i
		}
	}
	return -1
}

func (o *orderStore) HeadBucket(ctx context.Context, bucket string) error {
	return o.inner.HeadBucket(ctx, bucket)
}

func (o *orderStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sha256hex, contentType string) error {
	err := o.inner.PutImmutable(ctx, bucket, key, body, size, sha256hex, contentType)
	if err == nil {
		o.mu.Lock()
		o.keys = append(o.keys, key)
		o.mu.Unlock()
	}
	return err
}

func (o *orderStore) GetVerified(ctx context.Context, bucket, key string, dest io.Writer, size int64, sha256hex string) error {
	return o.inner.GetVerified(ctx, bucket, key, dest, size, sha256hex)
}

func (o *orderStore) GetExact(ctx context.Context, bucket, key string, dest io.Writer, maxBytes int64) (int64, string, error) {
	return o.inner.GetExact(ctx, bucket, key, dest, maxBytes)
}

type countingGetStore struct {
	inner *memoryStore
	mu    sync.Mutex
	keys  []string
}

func (c *countingGetStore) HeadBucket(ctx context.Context, bucket string) error {
	return c.inner.HeadBucket(ctx, bucket)
}

func (c *countingGetStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sha256hex, contentType string) error {
	return c.inner.PutImmutable(ctx, bucket, key, body, size, sha256hex, contentType)
}

func (c *countingGetStore) GetVerified(ctx context.Context, bucket, key string, dest io.Writer, size int64, sha256hex string) error {
	c.mu.Lock()
	c.keys = append(c.keys, key)
	c.mu.Unlock()
	return c.inner.GetVerified(ctx, bucket, key, dest, size, sha256hex)
}

func (c *countingGetStore) GetExact(ctx context.Context, bucket, key string, dest io.Writer, maxBytes int64) (int64, string, error) {
	return c.inner.GetExact(ctx, bucket, key, dest, maxBytes)
}

func (c *countingGetStore) diffGets() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, key := range c.keys {
		if strings.HasSuffix(key, "/diff.patch") {
			n++
		}
	}
	return n
}
