package reviewpr

import (
	"bytes"
	"compress/gzip"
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

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

func TestRunNormalizationDeadlineNamesFrozenAgent(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex, reviewer.Claude)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0600)
	}, func(context.Context, containerrun.FindingsAgentJob) ([]int, error) {
		return nil, context.DeadlineExceeded
	})
	env.Prepare = func(_ context.Context, req prepare.Request, _ prepare.Deps) (prepare.Result, error) {
		prepared, err := writePrepared(t, req)
		if err != nil {
			return prepared, err
		}
		settings := reviewsettings.Defaults()
		settings.Normalize = &reviewsettings.AgentSelection{Agent: reviewer.Claude, Selection: reviewsettings.Selection{Model: "haiku", Reasoning: "medium"}}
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
		t.Fatalf("run did not retain the failed Normalize: %+v %v", result, err)
	}
	var failure *reviewer.Error
	if !errors.As(result.Attempts[0].Normalization.Err, &failure) || failure.Provider != reviewer.Claude || failure.Classification != reviewer.TimedOut {
		t.Fatalf("deadline lost the frozen stage agent: %v", result.Attempts[0].Normalization.Err)
	}
}

func TestDockerFindingsAgentRejectsInvalidAttemptIdentity(t *testing.T) {
	d := &dockerFindingsAgent{
		runID:   "bad",
		capture: &reviewer.StepCapture{Identity: agentoutput.Invocation{Local: "localcapture0001"}, Path: manifests.ConsolidateResultPath("normalize0000001")},
		run: func(context.Context, containerrun.FindingsAgentJob) ([]int, error) {
			t.Fatal("container must not start with invalid evidence prefix")
			return nil, nil
		},
	}
	err := d.Run(context.Background(), findings.Request{Agent: "codex"})
	if reviewer.Classify(err) != reviewer.InvalidRequest {
		t.Fatalf("class=%s err=%v", reviewer.Classify(err), err)
	}
	if err == nil || !strings.Contains(err.Error(), "invalid attempt identity") {
		t.Fatalf("err=%v", err)
	}
}

func TestDockerFindingsAgentNamesEvidenceMirrorCause(t *testing.T) {
	logs := captureLogs(t)
	store := newMemoryStore()

	d := &dockerFindingsAgent{
		store:   store,
		bucket:  "mar-dev-bucket",
		runID:   "abcdefghijklmnop",
		capture: &reviewer.StepCapture{Identity: agentoutput.Invocation{Local: "localcapture0001"}, Path: manifests.ConsolidateResultPath("normalize0000001")},
		name:    "pr",
		run: func(_ context.Context, job containerrun.FindingsAgentJob) ([]int, error) {
			if err := os.MkdirAll(filepath.Join(job.OutputDir, "evidence"), 0o700); err != nil {
				return nil, err
			}
			return nil, os.WriteFile(filepath.Join(job.OutputDir, "evidence", reviewer.LocalCaptureFile), []byte(`{"invalid":true}`), 0o600)
		},
	}
	callDir := t.TempDir()
	evidence := &reviewer.EvidenceReference{}
	// The caller's correlation names the consolidation attempt the call serves.
	ctx := logctx.With(context.Background(), "normalization_attempt_id", "normalize0000001")
	if err := d.Run(ctx, findings.Request{Agent: "codex", Sequence: 1, Operation: findings.OpConsolidate,
		Evidence:   evidence,
		InputPath:  filepath.Join(callDir, "input", "model-input"),
		SchemaPath: filepath.Join(callDir, "schema", "schema.json"),
		OutputPath: filepath.Join(callDir, "output", "normalized-output"),
	}); err != nil {
		t.Fatalf("evidence mirror failure replaced a successful normalizer: %v", err)
	}
	defer d.capture.Finish(nil)
	if evidence.Complete || evidence.Gap != "local findings capture could not be verified" {
		t.Fatalf("evidence=%+v", evidence)
	}
	record := logRecord(t, logs, "evidence_mirror_failed")
	if record["level"] != "WARN" || record["detail"] != "invalid local capture handoff" || record["run_id"] != "abcdefghijklmnop" || record["container"] == "" || record["normalization_attempt_id"] != "normalize0000001" {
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
			}, func(context.Context, containerrun.FindingsAgentJob) ([]int, error) {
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
					settings.Normalize = &reviewsettings.AgentSelection{Agent: reviewer.Claude, Selection: reviewsettings.Selection{Model: "haiku", Reasoning: "medium"}}
					settings.Consolidate = &reviewsettings.AgentSelection{Agent: reviewer.Muse, Selection: reviewsettings.Selection{Model: "muse-spark-1.3", Reasoning: "high"}}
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

func TestRunBuildsCodexImageForFindingsAgent(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Grok)
	var built []string
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "grokattempt00000"}
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, writeApprovedConsolidated)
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
		consolidation string
		setupToken    bool
	}{{reviewer.Muse, false}, {reviewer.Claude, false}, {reviewer.Claude, true}} {
		t.Run(tc.consolidation+"/setup-token="+strconv.FormatBool(tc.setupToken), func(t *testing.T) {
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
			if tc.consolidation != reviewer.Claude {
				wantBuilt = append(wantBuilt, tc.consolidation)
			}
			ids := []string{"abcdefghijklmnop", "aggregatenorm000", "grokattempt00000"}
			var built []string
			seen := map[string]string{}
			env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
				return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0600)
			}, func(ctx context.Context, job containerrun.FindingsAgentJob) ([]int, error) {
				seen[job.Operation] = job.Provider
				if job.Provider == reviewer.Claude && job.ClaudeSetupTokenFile != tokenFile {
					t.Errorf("Claude stage lost setup-token source: %+v", job)
				}
				if job.Image != containerrun.ImageName(job.Provider) || job.Auth != containerrun.AuthPath(root, job.Provider) || !slices.Contains(built, job.Provider) {
					t.Errorf("stage ran without its configured image/auth: %+v; built=%v", job, built)
				}
				return writeApprovedConsolidated(ctx, job)
			})
			env.Prepare = func(_ context.Context, req prepare.Request, _ prepare.Deps) (prepare.Result, error) {
				prepared, err := writePrepared(t, req)
				if err != nil {
					return prepared, err
				}
				settings := reviewsettings.Defaults()
				settings.Normalize = &reviewsettings.AgentSelection{Agent: reviewer.Claude, Selection: reviewsettings.Selection{Model: "haiku", Reasoning: "medium"}}
				settings.Consolidate = &reviewsettings.AgentSelection{Agent: tc.consolidation, Selection: reviewsettings.Selection{Model: "fixture-model", Reasoning: "high"}}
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
			if err != nil || result.Failed || !slices.Equal(built, wantBuilt) || seen[string(findings.OpNormalize)] != reviewer.Claude || seen[string(findings.OpConsolidate)] != tc.consolidation {
				t.Fatalf("configured stages did not complete with their own images: built=%v stages=%v result=%+v err=%v", built, seen, result, err)
			}

		})
	}
}

func TestAllFailedProvidersSkipConsolidationAndStillPublish(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex, reviewer.Grok)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001", "grokattempt00000"}
	findingsAgentCalled := false
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, &containerrun.ExitError{Code: 1}
	}, func(_ context.Context, job containerrun.FindingsAgentJob) ([]int, error) {
		findingsAgentCalled = true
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
	if findingsAgentCalled {
		t.Fatal("normalizer ran after every committed provider failed")
	}
	if result.Consolidation != nil {
		t.Fatalf("skipped normalization was retained: %+v", result.Consolidation)
	}
	if result.Preview != "" {
		t.Fatal("skipped normalization produced a preview")
	}
	if result.Publish == nil || result.Publish.Publication != nil {
		t.Fatalf("all-failed run was published: %+v", result.Publish)
	}
	if result.Publish.Outcome != "failed" || result.Publish.Classification != "" {
		t.Fatalf("all-failed classification=%q outcome=%q", result.Publish.Classification, result.Publish.Outcome)
	}
	store := env.Store.(*memoryStore)
	for _, key := range []string{
		"runs/abcdefghijklmnop/consolidate/aggregatenorm000/result.json.gz",
		"runs/abcdefghijklmnop/normalization/aggregatenorm000/model-input",
	} {
		if _, ok := store.objects[key]; ok {
			t.Fatalf("skipped normalization uploaded %s", key)
		}
	}
}

func TestConsolidationFailureIsRecordedWithoutPublication(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex, reviewer.Grok)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001", "grokattempt00000"}
	var printed []string
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, func(ctx context.Context, job containerrun.FindingsAgentJob) ([]int, error) {
		if job.Operation == string(findings.OpNormalize) {
			return writeApprovedConsolidated(ctx, job)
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
		t.Fatalf("recorded Consolidate failure failed the aggregate: err=%v failed=%v", err, result.Failed)
	}
	for _, attempt := range result.Attempts {
		if attempt.NormalizationStatus != manifests.NormalizationRecorded {
			t.Fatalf("%s Normalize=%s err=%v", attempt.Provider, attempt.NormalizationStatus, attempt.Normalization.Err)
		}
	}
	if result.Consolidation == nil || reviewer.Classify(result.Consolidation.Err) != reviewer.InvalidOutput {
		t.Fatalf("consolidation=%+v", result.Consolidation)
	}
	_, wantRaw := artifacts.HashBytes([]byte("{"))
	if result.Consolidation.Manifest.RawModelOutputSHA256 != wantRaw {
		t.Fatalf("invalid JSON dropped raw digest: %s", result.Consolidation.Manifest.RawModelOutputSHA256)
	}
	if result.Preview != "" {
		t.Fatal("failed normalization produced a preview")
	}
	if result.Consolidation.Manifest.Instruction == nil || result.Consolidation.Manifest.OutputSchema == nil {
		t.Fatal("invalid JSON attempt did not retain instruction and schema identities")
	}
	if result.Publish == nil || result.Publish.Publication != nil {
		t.Fatalf("failed normalization was published: %+v", result.Publish)
	}
	store := env.Store.(*memoryStore)
	decodeStored(t, store, "runs/abcdefghijklmnop/consolidate/aggregatenorm000/result.json.gz", manifests.DecodeConsolidateResult)
	summary := strings.Join(printed, "\n")
	if !strings.Contains(summary, "codex") || !strings.Contains(summary, "native-output") || !strings.Contains(summary, "recorded") {
		t.Fatalf("successful artifacts missing from summary:\n%s", summary)
	}
}

// TestNormalizationStartsBeforeSlowSiblingFinishes starts as soon as a branch's native manifest commits. The slow
// sibling is held until the fast branch's normalization container has started,
// so a hidden all-reviewers barrier deadlocks into this test's timeout.
func TestNormalizationStartsBeforeSlowSiblingFinishes(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex, reviewer.Grok)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001", "grokattempt00000"}
	fastNormalizeing := make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	var normalizeJobs []containerrun.FindingsAgentJob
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
			case <-fastNormalizeing:
			case <-time.After(10 * time.Second):
				t.Error("slow sibling review finished before the fast branch was normalized")
			}
		}
		record("review-done:" + job.Provider)
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte(job.Provider+" review\n"), 0o600)
	}, func(ctx context.Context, job containerrun.FindingsAgentJob) ([]int, error) {
		if job.Operation == string(findings.OpConsolidate) {
			mu.Lock()
			groupCalls++
			mu.Unlock()
			record("group")
			return writeApprovedConsolidated(ctx, job)
		}
		input, err := os.ReadFile(filepath.Join(job.InputDir, job.InputFile))
		if err != nil {
			return nil, err
		}
		provider := strings.TrimSuffix(strings.TrimSuffix(string(input), "\n"), " review")
		mu.Lock()
		normalizeJobs = append(normalizeJobs, job)
		mu.Unlock()
		record("normalize:" + provider)
		if provider == reviewer.Codex {
			once.Do(func() { close(fastNormalizeing) })
		}
		return writeApprovedConsolidated(ctx, job)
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
	if !strings.Contains(order, "normalize:grok") || strings.Index(order, "normalize:codex") > strings.Index(order, "review-done:grok") {
		t.Fatalf("fast branch waited for the slow sibling: %s", order)
	}
	if !strings.HasSuffix(order, ",group") || groupCalls != 1 {
		t.Fatalf("Consolidate must run once after every branch: %s", order)
	}
	if len(normalizeJobs) != 2 {
		t.Fatalf("normalize jobs=%d", len(normalizeJobs))
	}
	a, b := normalizeJobs[0], normalizeJobs[1]
	if a.Name == b.Name || a.InputDir == b.InputDir || a.OutputDir == b.OutputDir || a.SchemaDir == b.SchemaDir {
		t.Fatalf("Normalize results shared private state:\n%+v\n%+v", a, b)
	}
	for _, attempt := range result.Attempts {
		if attempt.NormalizationStatus != manifests.NormalizationRecorded || !stage.NormalizationCommitted(attempt.Normalization) {
			t.Fatalf("%s Normalize=%s err=%v", attempt.Provider, attempt.NormalizationStatus, attempt.Normalization.Err)
		}
		if len(attempt.Normalization.Findings) != 1 || !strings.Contains(attempt.Normalization.Findings[0].Text, attempt.Provider+" review") {
			t.Fatalf("%s Normalize findings=%+v", attempt.Provider, attempt.Normalization.Findings)
		}
	}
	if result.Consolidation == nil || result.Consolidation.Review == nil || len(db.records) != 1 || result.Publish == nil || result.Publish.Publication == nil {
		t.Fatalf("expected one grouped publication: norm=%+v records=%d fin=%+v", result.Consolidation, len(db.records), result.Publish)
	}
	for _, want := range []string{"codex review", "grok review", "2 of 2 reviewers completed."} {
		if !strings.Contains(result.Consolidation.Review.OverallMarkdown, want) {
			t.Fatalf("published review lost %q: %s", want, result.Consolidation.Review.OverallMarkdown)
		}
	}
	store := env.Store.(*memoryStore)
	for _, key := range []string{reviewer.Codex, reviewer.Grok} {
		m := decodeStored(t, store, "runs/abcdefghijklmnop/normalize/"+key+"/aggregatenorm000/result.json.gz", manifests.DecodeNormalizeResult).Manifest
		if m.Outcome != "success" || m.ExecutionEvidence == nil || !strings.HasPrefix(m.ExecutionEvidence.Path, "normalize/"+key+"/aggregatenorm000/result.json.gz") {
			t.Fatalf("%s Normalize manifest=%+v", key, m)
		}
	}
	norm := decodeStored(t, store, "runs/abcdefghijklmnop/consolidate/aggregatenorm000/result.json.gz", manifests.DecodeConsolidateResult).Manifest
	if norm.Input == nil || len(norm.Input.Providers) != 2 {
		t.Fatalf("Consolidate input=%+v", norm.Input)
	}
	for _, p := range norm.Input.Providers {
		ext := result.Attempts[0].Normalization
		if p.Provider == reviewer.Grok {
			ext = result.Attempts[1].Normalization
		}
		if p.Normalization == nil || p.Normalization.Path != ext.ManifestPath || p.Normalization.SHA256 != ext.ManifestSHA256 {
			t.Fatalf("%s Consolidate did not bind the committed Normalize: %+v want %s", p.Provider, p.Normalization, ext.ManifestPath)
		}
	}
}

// A failed normalization is terminal for its branch, never zero findings: the
// sibling still normalizes, consolidation is not called, and nothing is published.
func TestNormalizationFailureBlocksPublicationAndKeepsSibling(t *testing.T) {
	for name, failure := range map[string]struct {
		normalize func(containerrun.FindingsAgentJob) ([]int, error)
		class     reviewer.Classification
	}{
		"invalid-output": {func(job containerrun.FindingsAgentJob) ([]int, error) {
			return nil, os.WriteFile(filepath.Join(job.OutputDir, job.OutputFile), []byte(`{"version":"source-extraction.v4"}`), 0o600)
		}, reviewer.InvalidOutput},
		"container-launch": {func(containerrun.FindingsAgentJob) ([]int, error) {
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
			}, func(ctx context.Context, job containerrun.FindingsAgentJob) ([]int, error) {
				if job.Operation == string(findings.OpConsolidate) {
					groupCalled = true
					return writeApprovedConsolidated(ctx, job)
				}
				if strings.HasPrefix(job.Name, "mar-normalize-codex-") {
					return failure.normalize(job)
				}
				return writeApprovedConsolidated(ctx, job)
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
				t.Fatalf("committed Normalize failure was not a recorded outcome: err=%v failed=%v", err, result.Failed)
			}
			codex, grok := result.Attempts[0], result.Attempts[1]
			if codex.Manifest.Outcome != "success" || codex.NormalizationStatus != manifests.NormalizationFailed || !stage.NormalizationCommitted(codex.Normalization) {
				t.Fatalf("codex native=%s Normalize=%s committed=%v", codex.Manifest.Outcome, codex.NormalizationStatus, stage.NormalizationCommitted(codex.Normalization))
			}
			if got := reviewer.Classify(codex.Normalization.Err); got != failure.class || codex.Normalization.Manifest.Classification != string(failure.class) {
				t.Fatalf("Normalize class=%s manifest=%s err=%v", got, codex.Normalization.Manifest.Classification, codex.Normalization.Err)
			}
			if grok.NormalizationStatus != manifests.NormalizationRecorded {
				t.Fatalf("sibling Normalize=%s err=%v", grok.NormalizationStatus, grok.Normalization.Err)
			}
			if groupCalled {
				t.Fatal("Consolidate ran without every successful review's Normalize")
			}
			if result.Consolidation == nil || result.Consolidation.Manifest.Outcome != "failed" || result.Consolidation.Review != nil || result.Preview != "" {
				t.Fatalf("consolidation=%+v", result.Consolidation)
			}
			if result.Publish == nil || result.Publish.Publication != nil {
				t.Fatalf("partial Normalize was published: %+v", result.Publish)
			}
			store := env.Store.(*memoryStore)
			m := decodeStored(t, store, "runs/abcdefghijklmnop/normalize/codex/aggregatenorm000/result.json.gz", manifests.DecodeNormalizeResult).Manifest
			if m.Outcome != "failed" || m.NormalizationOutput != nil {
				t.Fatalf("stored codex Normalize=%+v", m)
			}
			decodeStored(t, store, "runs/abcdefghijklmnop/consolidate/aggregatenorm000/result.json.gz", manifests.DecodeConsolidateResult)
			var row []string
			for _, line := range printed {
				if fields := strings.Fields(line); len(fields) > 0 && fields[0] == reviewer.Codex {
					row = fields
				}
			}
			if len(row) < 2 || row[len(row)-2] != string(manifests.NormalizationFailed) || row[len(row)-1] != string(failure.class) {
				t.Fatalf("summary hid the Normalize failure:\n%s", strings.Join(printed, "\n"))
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
	}, func(ctx context.Context, job containerrun.FindingsAgentJob) ([]int, error) {
		if job.Operation == string(findings.OpNormalize) {
			return nil, writeFindingToolFixture(job, map[string]any{"comment": "### Panic\n\nThis always panics."})
		}
		input, err := os.ReadFile(filepath.Join(job.InputDir, job.InputFile))
		if err != nil {
			return nil, err
		}
		return nil, writeConsolidationFixture(job, input, []findings.FidelityWarning{{FindingID: "codex-entry-1", Reason: reason}})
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
	if result.Publish == nil || result.Publish.Publication == nil || result.Consolidation.Review == nil {
		t.Fatalf("warning blocked publication: %+v", result.Publish)
	}
	if !strings.Contains(result.Consolidation.Review.OverallMarkdown, "### Panic\n\nThis always panics.") {
		t.Fatalf("selected comment was not published unchanged: %s", result.Consolidation.Review.OverallMarkdown)
	}
	if len(result.Consolidation.Warnings) != 1 || result.Consolidation.Warnings[0].FindingID != "codex-entry-1" || !result.Consolidation.Warnings[0].Selected {
		t.Fatalf("warnings=%+v", result.Consolidation.Warnings)
	}
	summary := strings.Join(printed, "\n")
	if !strings.Contains(summary, "fidelity-warnings: codex-entry-1") || strings.Contains(summary, reason) {
		t.Fatalf("summary must name the finding without the protected reason:\n%s", summary)
	}
}

func TestConsolidationClassifiesAuthFailureOnLaterCall(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	var calls []string
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, func(_ context.Context, job containerrun.FindingsAgentJob) ([]int, error) {
		calls = append(calls, job.Operation)
		if job.Operation == string(findings.OpNormalize) {
			return writeApprovedConsolidated(context.Background(), job)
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
	if result.Consolidation == nil || reviewer.Classify(result.Consolidation.Err) != reviewer.AuthenticationRequired {
		t.Fatalf("lost later-call auth classification: %+v", result.Consolidation)
	}
}

func TestOffDiffFindingIsRoutedToOverallBody(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("Specific finding."), 0o600)
	}, func(_ context.Context, job containerrun.FindingsAgentJob) ([]int, error) {
		if job.Operation == string(findings.OpNormalize) {
			return nil, writeFindingToolFixture(job, map[string]any{"comment": "### Specific\n\nSpecific finding.", "path": "README", "line": 99, "side": "RIGHT"})
		}
		return writeApprovedConsolidated(context.Background(), job)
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
	norm := result.Consolidation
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
	doc := decodeStored(t, store, "runs/abcdefghijklmnop/consolidate/aggregatenorm000/result.json.gz", manifests.DecodeConsolidateResult)
	raw := doc.Output
	if bytes.Contains(raw, []byte(`"line": 99`)) {
		t.Fatalf("canonical artifact kept off-diff inline: %s", raw)
	}
	var stored findings.Review
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if got, err := renderPreview(result.RunID, result.Prepared.HeadCommit, stored); err != nil || got != result.Preview {
		t.Fatalf("preview diverged from stored canonical result\nwant: %s\ngot: %s", got, result.Preview)
	}
	if !strings.Contains(result.Preview, publish.MarkerLine(result.RunID)) {
		t.Fatalf("preview missing publication marker: %s", result.Preview)
	}
}

func TestConsolidationCredentialIsDiscarded(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	secret := `{"groups":[],"warnings":[{"finding_id":"token sk-ant-api03-` + strings.Repeat("A", 24) + `","reason":"x"}]}`
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, func(ctx context.Context, job containerrun.FindingsAgentJob) ([]int, error) {
		if job.Operation == string(findings.OpNormalize) {
			return writeApprovedConsolidated(ctx, job)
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
	norm := result.Consolidation
	if norm == nil || norm.Manifest.ConsolidatedOutput != nil || norm.Manifest.DiscardedConsolidatedOutput == nil {
		t.Fatalf("manifest=%+v", norm)
	}
	store, ok := env.Store.(*memoryStore)
	if !ok {
		t.Fatal("store")
	}
	doc := decodeStored(t, store, "runs/abcdefghijklmnop/consolidate/aggregatenorm000/result.json.gz", manifests.DecodeConsolidateResult)
	if doc.Output != nil {
		t.Fatal("credential-rejected output was retained")
	}
	instruction, _, err := findings.InstructionFor(findings.OpConsolidate)
	if err != nil {
		t.Fatal(err)
	}
	if string(doc.Instruction) != instruction {
		t.Fatal("credential rejection dropped the retained Consolidate instruction")
	}
	if bytes.Contains(doc.CallLog, []byte("sk-ant-")) {
		t.Fatal("Consolidate call log retained a credential")
	}
	if result.Preview != "" || (result.Publish != nil && result.Publish.Publication != nil) {
		t.Fatal("rejected content was previewed or published")
	}
}

func TestConsolidationArtifactsLinkIdentitiesAndUploadOrder(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	inner := newMemoryStore()
	ordered := &orderStore{inner: inner}
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, writeApprovedConsolidated)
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
	const reviewPath = "review/codex/codex/codexattempt0001/result.json.gz"
	reviewKey := "runs/abcdefghijklmnop/" + reviewPath
	review := decodeStored(t, inner, reviewKey, manifests.DecodeReviewResult)
	if string(review.NativeOutput) != "useful review\n" {
		t.Fatalf("native output changed: %q", review.NativeOutput)
	}
	const extPath = "normalize/codex/aggregatenorm000/result.json.gz"
	const normPath = "consolidate/aggregatenorm000/result.json.gz"
	const prefix = "runs/abcdefghijklmnop/"
	extKey, normKey := prefix+extPath, prefix+normPath
	var got []string
	for _, key := range ordered.keys {
		if key == reviewKey || strings.HasPrefix(key, prefix+"normalize/") || strings.HasPrefix(key, prefix+"consolidate/") ||
			strings.HasPrefix(key, prefix+"extraction/") || strings.HasPrefix(key, prefix+"normalization/") {
			got = append(got, key)
		}
	}
	if want := []string{reviewKey, extKey, normKey}; !slices.Equal(got, want) {
		t.Fatalf("stage writes=%v, want %v", got, want)
	}
	extDoc := decodeStored(t, inner, extKey, manifests.DecodeNormalizeResult)
	ext := extDoc.Manifest
	if ext.Input == nil || ext.Input.Source.Path != reviewPath || ext.Input.ProviderAttempt.Path != reviewPath {
		t.Fatalf("Normalize input linkage=%+v", ext.Input)
	}
	extInstruction, extVersion, err := findings.InstructionFor(findings.OpNormalize)
	if err != nil {
		t.Fatal(err)
	}
	if ext.Instruction == nil || ext.Instruction.Version != extVersion || string(extDoc.Instruction) != extInstruction {
		t.Fatalf("Normalize instruction identity=%+v", ext.Instruction)
	}
	normDoc := decodeStored(t, inner, normKey, manifests.DecodeConsolidateResult)
	norm := normDoc.Manifest
	if norm.Input == nil || norm.Input.Diff.Path != "diff.patch" || len(norm.Input.Providers) != 1 {
		t.Fatalf("input linkage=%+v", norm.Input)
	}
	link := norm.Input.Providers[0].Normalization
	if link == nil || link.Path != extPath || link.SHA256 != result.Attempts[0].Normalization.ManifestSHA256 {
		t.Fatalf("Consolidate Normalize link=%+v", link)
	}
	if norm.ConsolidatedOutput == nil || norm.CallLog == nil || norm.Warnings == nil {
		t.Fatalf("output identity=%+v", norm)
	}
	groupInstruction, groupVersion, err := findings.InstructionFor(findings.OpConsolidate)
	if err != nil {
		t.Fatal(err)
	}
	if norm.Instruction == nil || norm.Instruction.Version != groupVersion || string(normDoc.Instruction) != groupInstruction {
		t.Fatalf("instruction identity=%+v", norm.Instruction)
	}
	wantSchema, err := os.ReadFile(filepath.Join(root, "schemas", findings.SchemaFileName))
	if err != nil {
		t.Fatal(err)
	}
	if norm.OutputSchema == nil || norm.OutputSchema.Version != findings.SchemaVersion || !bytes.Equal(normDoc.OutputSchema, wantSchema) {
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

func TestIndependentReviewNormalizationAndConsolidationDeadlines(t *testing.T) {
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
	}, func(ctx context.Context, job containerrun.FindingsAgentJob) ([]int, error) {
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Errorf("%s context has no deadline", job.Operation)
			return nil, nil
		}
		mu.Lock()
		stageRemain[job.Operation] = time.Until(deadline)
		mu.Unlock()
		return writeApprovedConsolidated(ctx, job)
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
	for _, op := range []findings.Operation{findings.OpNormalize, findings.OpConsolidate} {
		if remain := stageRemain[string(op)]; remain < findings.DefaultTimeout-time.Minute {
			t.Fatalf("%s did not get its own deadline: review=%s %s=%s", op, reviewRemain, op, remain)
		}
	}
}

// A normalization whose manifest cannot be committed has no durable outcome:
// the run fails loudly and consolidation records the missing extraction.
func TestUncommittedNormalizationFailsRun(t *testing.T) {
	logs := captureLogs(t)
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, writeApprovedConsolidated)
	store := env.Store.(*memoryStore)
	store.failKey = "runs/abcdefghijklmnop/normalize/codex/aggregatenorm000/result.json.gz"
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err == nil || !result.Failed || reviewer.Classify(err) != ClassificationArtifactTransfer {
		t.Fatalf("uncommitted Normalize did not fail the run: err=%v failed=%v", err, result.Failed)
	}
	codex := result.Attempts[0]
	if codex.NormalizationStatus != manifests.NormalizationFailed || stage.NormalizationCommitted(codex.Normalization) {
		t.Fatalf("Normalize=%s committed=%v", codex.NormalizationStatus, stage.NormalizationCommitted(codex.Normalization))
	}
	if result.Consolidation == nil || result.Consolidation.Manifest.Outcome != "failed" || !strings.Contains(result.Consolidation.Manifest.Failure, "no committed Normalize result") {
		t.Fatalf("Consolidate did not record the missing Normalize: %+v", result.Consolidation)
	}
	if result.Publish == nil || result.Publish.Publication != nil {
		t.Fatalf("missing Normalize was published: %+v", result.Publish)
	}
	provider := logRecord(t, logs, "review_pr_provider_completed")
	if provider["level"] != "WARN" || provider["provider"] != reviewer.Codex || provider["extraction"] != string(manifests.NormalizationFailed) || provider["extraction_classification"] != string(ClassificationArtifactTransfer) {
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
	got, err := renderPreview(runID, head, findings.Review{
		Event:           findings.EventRequestChanges,
		OverallMarkdown: "Please fix the widget.",
		InlineComments: []findings.InlineComment{{
			Body: "Rename this.",
			Path: "README",
			Line: 1,
			Side: findings.SideRight,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"multi-agent review preview", "event: COMMENT", "Please fix the widget.", `"README" RIGHT:1`, "Rename this.", "# Multi-agent review", publish.MarkerLine(runID)} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %s", want, got)
		}
	}
}

func TestPreviewOmitsFileCommentSection(t *testing.T) {
	got, err := renderPreview("abcdefghijklmnop", strings.Repeat("b", 40), findings.Review{
		Event:           findings.EventRequestChanges,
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
	got, err := renderPreview("abcdefghijklmnop", strings.Repeat("b", 40), findings.Review{
		Event:           findings.EventApprove,
		OverallMarkdown: "Looks good.",
		InlineComments: []findings.InlineComment{{
			Body: "Check this.", Path: "odd\nname.go", Line: 1, Side: findings.SideRight,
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
	review := findings.Review{Event: findings.EventApprove, OverallMarkdown: "Looks good."}
	_, renderErr := renderPreview("abcdefghijklmnop", "not-a-commit", review)
	if renderErr == nil {
		t.Fatal("invalid head rendered")
	}
	detail := reviewer.FailureMessage(renderErr)
	if !strings.Contains(detail, "review commit is invalid") {
		t.Fatalf("render failure is not MAR-authored: %q", detail)
	}
	if got := previewOrReason("abcdefghijklmnop", findings.Attribution{AttemptID: "aggregatenorm000"}, "not-a-commit", review); got != "preview unavailable: "+detail {
		t.Fatalf("preview=%q", got)
	}
	record := logRecord(t, logs, "preview_render_failed")
	if record["level"] != "ERROR" || record["run_id"] != "abcdefghijklmnop" || record["normalization_attempt_id"] != "aggregatenorm000" || record["detail"] != detail {
		t.Fatalf("record=%v", record)
	}
}

func TestPublicationVerifiesFullPrepareResult(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "invalid")
	for _, tc := range []struct {
		name    string
		change  func(*testing.T, []byte) []byte
		message string
	}{
		{name: "valid"},
		{name: "truncated trailer", change: func(_ *testing.T, raw []byte) []byte {
			return raw[:len(raw)-1]
		}, message: "Prepare result gzip could not be verified"},
		{name: "bad CRC", change: func(_ *testing.T, raw []byte) []byte {
			raw[len(raw)-8] ^= 1
			return raw
		}, message: "Prepare result gzip could not be verified"},
		{name: "trailing data", change: func(_ *testing.T, raw []byte) []byte {
			return append(raw, 1)
		}, message: "Prepare result gzip contains trailing data"},
		{name: "embedded diff mismatch", change: changePreparedDiff,
			message: "Prepare result diff failed checksum or size verification"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			setupRepo(t, root, reviewer.Codex)
			ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
			store := &publishResultStore{memoryStore: newMemoryStore(), modify: tc.change, t: t}
			env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
				return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
			}, writeApprovedConsolidated)
			env.Store = store
			result, err := Run(t.Context(), Options{
				RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
				Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex},
			}, env)
			if !store.consolidated {
				t.Fatalf("review did not reach publication: %v", err)
			}
			if store.standaloneDiffReads != 0 {
				t.Fatalf("publication read the standalone diff %d times", store.standaloneDiffReads)
			}
			if tc.change == nil {
				if err != nil || result.Publish == nil || result.Publish.Publication == nil {
					t.Fatalf("valid Prepare result was not published: %+v %v", result.Publish, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.message) ||
				result.Publish != nil && result.Publish.Publication != nil {
				t.Fatalf("corrupt Prepare result: publication=%+v err=%v", result.Publish, err)
			}
		})
	}
}

func changePreparedDiff(t *testing.T, raw []byte) []byte {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		Schema       string          `json:"schema_version"`
		RunManifest  []byte          `json:"run_manifest"`
		Measurements json.RawMessage `json:"measurements"`
		Diff         []byte          `json:"diff"`
	}
	if err := errors.Join(json.NewDecoder(reader).Decode(&record), reader.Close()); err != nil {
		t.Fatal(err)
	}
	record.Diff[len(record.Diff)-1] ^= 1
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if err := errors.Join(json.NewEncoder(writer).Encode(record), writer.Close()); err != nil {
		t.Fatal(err)
	}
	return compressed.Bytes()
}

func TestFindingsAgentInputIsMaterializedFromS3NotProviderMemory(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	var sawInput string
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, func(_ context.Context, job containerrun.FindingsAgentJob) ([]int, error) {
		input, err := os.ReadFile(filepath.Join(job.InputDir, "model-input"))
		if err != nil {
			return nil, err
		}
		if job.Operation == string(findings.OpNormalize) {
			sawInput = string(input)
		}
		if job.InputDir == filepath.Join(filepath.Dir(job.OutputDir), "output") {
			t.Error("normalizer reused the provider output directory")
			return nil, nil
		}
		return writeApprovedConsolidated(context.Background(), job)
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
		t.Fatal("text Normalize unnecessarily repeats the full diff")
	}
}

func successEnv(t *testing.T, root string, ids []string, run func(context.Context, containerrun.Job) ([]int, error), runFindings func(context.Context, containerrun.FindingsAgentJob) ([]int, error)) Env {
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
		RunFindingsAgent: func(ctx context.Context, job containerrun.FindingsAgentJob) ([]int, error) {
			codes, err := runFindings(ctx, job)
			if err == nil {
				cfg := reviewer.Config{Evidence: &reviewer.EvidenceConfig{Directory: filepath.Join(job.OutputDir, "evidence"), Prefix: "output",
					Sealed:   &reviewer.SealedCaptureConfig{Identity: agentoutput.Invocation{Local: job.CaptureInvocation}},
					Provider: job.Provider, Model: job.Model, Reasoning: job.Reasoning, Operation: job.Operation}}
				sequence := cfg.NewProcessSequence(ctx)
				_ = sequence.Finish(nil)
			}
			return codes, err
		},
		Printer:   func(string) {},
		Database:  &testDatabase{},
		Publisher: testPublisher{},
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

// Publish sees the result after consolidation has already verified the original.
type publishResultStore struct {
	*memoryStore
	t                   *testing.T
	modify              func(*testing.T, []byte) []byte
	consolidated        bool
	standaloneDiffReads int
}

func (s *publishResultStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sha256hex, contentType string) error {
	err := s.memoryStore.PutImmutable(ctx, bucket, key, body, size, sha256hex, contentType)
	if err == nil && strings.HasSuffix(key, "/"+manifests.ConsolidateResultPath("aggregatenorm000")) {
		s.consolidated = true
		if s.modify != nil {
			resultKey := "runs/abcdefghijklmnop/" + artifacts.PrepareResultPath
			s.mu.Lock()
			s.objects[resultKey] = s.modify(s.t, bytes.Clone(s.objects[resultKey]))
			s.mu.Unlock()
		}
	}
	return err
}

func (s *publishResultStore) GetVerified(ctx context.Context, bucket, key string, dest io.Writer, size int64, sum string) error {
	s.countStandaloneDiffRead(key)
	return s.memoryStore.GetVerified(ctx, bucket, key, dest, size, sum)
}

func (s *publishResultStore) GetExact(ctx context.Context, bucket, key string, dest io.Writer, maxBytes int64) (int64, string, error) {
	s.countStandaloneDiffRead(key)
	return s.memoryStore.GetExact(ctx, bucket, key, dest, maxBytes)
}

func (s *publishResultStore) countStandaloneDiffRead(key string) {
	if s.consolidated && strings.HasSuffix(key, "/diff.patch") {
		s.standaloneDiffReads++
	}
}

func (s *publishResultStore) OpenObject(_ context.Context, _, key string, _ int64) (io.ReadCloser, error) {
	s.countStandaloneDiffRead(key)
	s.mu.Lock()
	raw, ok := s.objects[key]
	s.mu.Unlock()
	if !ok {
		return nil, missingObject(key)
	}
	return io.NopCloser(bytes.NewReader(raw)), nil
}
