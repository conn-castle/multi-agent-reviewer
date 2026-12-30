package cloudstage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

const (
	fixtureRunID = "abcdefghijklmnop"
	fixtureNorm  = "normalattempt001"
)

// useTaskWorkRoot retargets hosted model-call directories to a test directory.
func useTaskWorkRoot(t *testing.T) {
	t.Helper()
	previous := taskWorkRoot
	taskWorkRoot = t.TempDir()
	t.Cleanup(func() { taskWorkRoot = previous })
}

func repoSchemas() (findings.OperationSchemas, error) {
	return findings.LoadOperationSchemas(filepath.Join("..", "..", "schemas"))
}

// fixtureRun commits a prepared run whose frozen settings select every given
// provider and a Normalize and Consolidate model distinct from every review model.
func fixtureRun(t *testing.T, providers ...string) (*memStore, []ProviderWork) {
	t.Helper()
	return fixtureRunWithID(t, fixtureRunID, providers...)
}

func fixtureRunWithID(t *testing.T, runID string, providers ...string) (*memStore, []ProviderWork) {
	t.Helper()
	work := t.TempDir()
	diff := []byte("diff --git a/README b/README\nindex 1111111..2222222 100644\n--- a/README\n+++ b/README\n@@ -1 +1 @@\n-repo\n+repo fixture\n")
	if err := os.WriteFile(filepath.Join(work, "checkout.tar.gz"), []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "diff.patch"), diff, 0o600); err != nil {
		t.Fatal(err)
	}
	var selected []ProviderWork
	d := reviewsettings.Empty()
	for i := range d.Defaults.Instances {
		d.Defaults.Instances[i].Reviewer.Enabled = false
	}
	for i, provider := range providers {
		selected = append(selected, ProviderWork{Provider: provider, ReviewerID: provider, ProviderAttemptID: provider + strings.Repeat("0", 15-len(provider)) + string(rune('1'+i))})
		d.Defaults.Instances[slices.Index(reviewsettings.Providers, provider)].Reviewer.Enabled = true
	}
	d.Defaults.Normalize = &reviewsettings.AgentSelection{Agent: "codex", Selection: reviewsettings.Selection{Model: "synthesis-model", Reasoning: "medium"}}
	d.Defaults.Consolidate = &reviewsettings.AgentSelection{Agent: "codex", Selection: reviewsettings.Selection{Model: "synthesis-model", Reasoning: "medium"}}
	snapshot, err := d.Resolve(1)
	if err != nil {
		t.Fatal(err)
	}
	req := PrepareRequest{RunID: runID, PullNumber: 1, Providers: selected, Settings: &snapshot}
	result, err := fixturePrepared(req, work, "acme", "widget", strings.Repeat("a", 40), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	store := newMemStore()
	if err := stage.UploadRun(t.Context(), store, "mar-dev-bucket", result, work); err != nil {
		t.Fatal(err)
	}
	return store, selected
}

func runStage(t *testing.T, stage func(context.Context, []byte, Host) (Outcome, error), store artifacts.Store, req any) (Outcome, error) {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return stage(context.Background(), raw, Host{Store: store, Schemas: repoSchemas})
}

func reviewBranch(t *testing.T, store *memStore, p ProviderWork, productOutcome string) {
	t.Helper()
	out, err := runStage(t, Review, store, ReviewRequest{RunID: fixtureRunID, Bucket: "mar-dev-bucket", Provider: p.Provider, ReviewerID: p.ReviewerID, ProviderAttemptID: p.ProviderAttemptID, ProductOutcome: productOutcome, Fixture: true})
	if err != nil || out.Status != StatusRecorded {
		t.Fatalf("review %s: %+v %v", p.ReviewerID, out, err)
	}
}

func normalizeRequest(p ProviderWork) NormalizeRequest {
	return NormalizeRequest{Agent: "codex", RunID: fixtureRunID, Bucket: "mar-dev-bucket", ReviewerID: p.ReviewerID, Provider: p.Provider, ProviderAttemptID: p.ProviderAttemptID, ConsolidationAttemptID: fixtureNorm, Fixture: true}
}

func normalizationManifest(t *testing.T, store *memStore, key string) (manifests.NormalizationAttempt, bool) {
	t.Helper()
	raw, ok := store.Objects["runs/"+fixtureRunID+"/"+manifests.NormalizeResultPath(key, fixtureNorm)]
	if !ok {
		return manifests.NormalizationAttempt{Agent: "codex"}, false
	}
	result, err := manifests.ReadNormalizeResult(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("Normalize manifest is invalid: %v", err)
	}
	return result.Manifest, true
}

func consolidationManifest(t *testing.T, store *memStore) manifests.ConsolidationAttempt {
	t.Helper()
	return storedConsolidate(t, store).Manifest
}

func storedConsolidate(t *testing.T, store *memStore) manifests.ConsolidateResult {
	t.Helper()
	m, err := testevidence.ReadGzip[manifests.ConsolidateResult](store.Objects["runs/"+fixtureRunID+"/"+manifests.ConsolidateResultPath(fixtureNorm)])
	if err != nil {
		t.Fatalf("normalization manifest is invalid: %v", err)
	}
	return m
}

func TestFixtureBranchNormalizesBeforeSiblingReviewsAndConsolidatePublishesOnce(t *testing.T) {
	store, providers := fixtureRun(t, "codex", "claude")
	codex, claude := providers[0], providers[1]
	reviewBranch(t, store, codex, "")
	// Codex normalizes while Claude has not reviewed yet: no all-reviewer barrier.
	var mu sync.Mutex
	reads := map[string]int{}
	var failFirstRead string
	store.OnGetExact = func(_ context.Context, key string) error {
		mu.Lock()
		defer mu.Unlock()
		reads[key]++
		if key == failFirstRead && reads[key] == 1 {
			return errors.New("read interrupted")
		}
		return nil
	}
	req := normalizeRequest(codex)
	req.ReviewerID = "" // Resolve the provider alias from the verified result.
	out, err := runStage(t, Normalize, store, req)
	if err != nil || out.Status != StatusRecorded || out.Classification != string(reviewer.Success) {
		t.Fatalf("normalize: %+v %v", out, err)
	}
	m, ok := normalizationManifest(t, store, "codex")
	if !ok || m.ReviewerID != codex.ReviewerID || m.Outcome != "success" || m.Model != "synthesis-model" || m.Reasoning != "medium" || m.ExecutionEvidence == nil {
		t.Fatalf("Normalize manifest: %+v", m)
	}
	if reads := reads["runs/"+fixtureRunID+"/"+m.Input.ProviderAttempt.Path]; reads != 1 {
		t.Fatalf("native result reads = %d, want 1", reads)
	}
	native := storedReviewResult(t, store, fixtureRunID, codex.Provider, codex.ProviderAttemptID, codex.ReviewerKey()).NativeOutput
	if string(native) != fixtureNativeReview {
		t.Fatalf("native fixture: %q", native)
	}
	reviewBranch(t, store, claude, "")
	failFirstRead = "runs/" + fixtureRunID + "/" + manifests.ReviewResultPath(claude.Provider, claude.ReviewerKey(), claude.ProviderAttemptID)
	out, err = runStage(t, Normalize, store, normalizeRequest(claude))
	if err != nil || out.Status != StatusRecorded || out.Classification != string(reviewer.Success) || reads[failFirstRead] != 2 {
		t.Fatalf("normalize claude: %+v %v, reads=%v", out, err, reads)
	}
	store.OnGetExact = nil
	records := logctxtest.Capture(t, "cloudstage")
	out, err = runStage(t, Consolidate, store, ConsolidateRequest{RunID: fixtureRunID, Bucket: "mar-dev-bucket", ConsolidationAttemptID: fixtureNorm, Providers: providers, Fixture: true})
	if err != nil || out.Status != StatusRecorded || out.Classification != string(reviewer.Success) {
		t.Fatalf("normalize: %+v %v", out, err)
	}
	for _, record := range logctxtest.Lines(t, records.Bytes()) {
		if record["msg"] == "consolidate_completion" || record["msg"] == "stage_timing" {
			t.Fatalf("healthy Consolidate summary: %v", record)
		}
	}
	norm := consolidationManifest(t, store)
	if norm.Outcome != "success" || norm.Model != "synthesis-model" || norm.ConsolidatedOutput == nil {
		t.Fatalf("normalization manifest: %+v", norm)
	}
	for _, p := range norm.Input.Providers {
		if p.Normalization == nil {
			t.Fatalf("Consolidate did not link Normalize for %s", p.ReviewerKey())
		}
	}
	published, err := findings.RevalidateAttempt(storedConsolidate(t, store).Output, findings.Attribution{})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(published)
	if published.Event != findings.EventComment || strings.Count(string(body), "Fixture finding") != 1 || !strings.Contains(published.OverallMarkdown, "2 of 2 reviewers completed") {
		t.Fatalf("duplicate findings were not published once: %s", body)
	}
	if !strings.Contains(published.OverallMarkdown, "Codex") || !strings.Contains(published.OverallMarkdown, "Also found by Claude") {
		t.Fatalf("attribution lost a reviewer: %s", body)
	}
	if strings.Contains(string(body), "no other issues were found") {
		t.Fatalf("context passage was published as a finding: %s", body)
	}
}

func TestRecordedReviewerFailureWarnsAndSiblingGroups(t *testing.T) {
	store, providers := fixtureRun(t, "codex", "claude")
	records := logctxtest.Capture(t, "cloudstage")
	reviewBranch(t, store, providers[0], "")
	reviewBranch(t, store, providers[1], "native_failed")
	warning := logctxtest.OnlyRecord(t, records.Bytes(), "review_completion")
	if warning["level"] != "WARN" || warning["reviewer_id"] != providers[1].ReviewerID ||
		warning["provider_attempt_id"] != providers[1].ProviderAttemptID || warning["run_id"] != fixtureRunID ||
		!strings.Contains(warning["diagnostic"].(string), "fixture native failure") {
		t.Fatalf("reviewer failure: %v", warning)
	}
	if out, err := runStage(t, Normalize, store, normalizeRequest(providers[0])); err != nil || out.Status != StatusRecorded {
		t.Fatalf("sibling Normalize: %+v %v", out, err)
	}
	const bucket = "mar-dev-bucket"
	if out, err := runStage(t, Consolidate, store, ConsolidateRequest{
		RunID: fixtureRunID, Bucket: bucket, ConsolidationAttemptID: fixtureNorm, Providers: providers, Fixture: true,
	}); err != nil || out.Classification != string(reviewer.Success) {
		t.Fatalf("Consolidate: %+v %v", out, err)
	}
	for _, row := range logctxtest.Lines(t, records.Bytes()) {
		if row["level"] == "ERROR" || row["msg"] == "finalization_completed" || row["msg"] == "stage_timing" {
			t.Fatalf("unexpected record after isolated reviewer failure: %v", row)
		}
	}
}

func TestNormalizeSkipsFailedNativeWithoutWriting(t *testing.T) {
	store, providers := fixtureRun(t, "codex", "claude")
	reviewBranch(t, store, providers[0], "native_failed")
	records := logctxtest.Capture(t, "cloudstage")
	out, err := runStage(t, Normalize, store, normalizeRequest(providers[0]))
	if err != nil || out.Status != StatusNoop || out.Classification != string(manifests.NormalizationSkippedNativeFailure) {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	if _, ok := normalizationManifest(t, store, "codex"); ok {
		t.Fatal("skipped Normalize wrote a manifest")
	}
	lines := logctxtest.Lines(t, records.Bytes())
	record := logctxtest.OnlyRecord(t, records.Bytes(), "normalize_completion")
	for key, want := range map[string]any{"level": "INFO", "run_id": fixtureRunID, "reviewer_id": providers[0].ReviewerID,
		"provider": providers[0].Provider, "provider_attempt_id": providers[0].ProviderAttemptID, "normalization_attempt_id": fixtureNorm,
		"status": "skipped", "skip_reason": string(manifests.NormalizationSkippedNativeFailure)} {
		if record[key] != want {
			t.Fatalf("%s=%v want %v in %v", key, record[key], want, record)
		}
	}
	// committed=false means a failed commit; a skip says it with status.
	if _, ok := record["committed"]; ok {
		t.Fatalf("skipped Normalize reported a commit result: %v", record)
	}
	for _, line := range lines {
		if line["msg"] == "extraction_skipped" {
			t.Fatalf("duplicated skipped Normalize: %v", line)
		}
	}
	// The sibling's successful review still publishes; the failed native is
	// reported unavailable rather than silently counted as zero findings.
	reviewBranch(t, store, providers[1], "")
	if out, err := runStage(t, Normalize, store, normalizeRequest(providers[1])); err != nil || out.Status != StatusRecorded {
		t.Fatalf("normalize: %+v %v", out, err)
	}
	out, err = runStage(t, Consolidate, store, ConsolidateRequest{RunID: fixtureRunID, Bucket: "mar-dev-bucket", ConsolidationAttemptID: fixtureNorm, Providers: providers, Fixture: true})
	if err != nil || out.Classification != string(reviewer.Success) {
		t.Fatalf("normalize: %+v %v", out, err)
	}
	published, err := findings.RevalidateAttempt(storedConsolidate(t, store).Output, findings.Attribution{})
	if err != nil || !strings.Contains(published.OverallMarkdown, "1 of 2 reviewers completed") || !strings.Contains(published.OverallMarkdown, "unavailable") {
		t.Fatalf("published=%+v err=%v", published, err)
	}
}

func TestConsolidateFailsWhenSuccessfulNativeLacksNormalization(t *testing.T) {
	store, providers := fixtureRun(t, "codex", "claude")
	for _, p := range providers {
		reviewBranch(t, store, p, "")
	}
	if out, err := runStage(t, Normalize, store, normalizeRequest(providers[0])); err != nil || out.Status != StatusRecorded {
		t.Fatalf("normalize: %+v %v", out, err)
	}
	records := logctxtest.Capture(t, "cloudstage")
	out, err := runStage(t, Consolidate, store, ConsolidateRequest{RunID: fixtureRunID, Bucket: "mar-dev-bucket", ConsolidationAttemptID: fixtureNorm, Providers: providers, Fixture: true})
	if err != nil || out.Status != StatusRecorded || out.Classification == string(reviewer.Success) {
		t.Fatalf("missing Normalize did not fail the aggregate: %+v %v", out, err)
	}
	norm := consolidationManifest(t, store)
	if norm.Outcome != "failed" || norm.ConsolidatedOutput != nil || !strings.Contains(norm.Failure, "claude") {
		t.Fatalf("normalization manifest: %+v", norm)
	}
	// A committed FAILED aggregate outside the model call is an ERROR
	// completion that names the normalization problem.
	record := logctxtest.OnlyRecord(t, records.Bytes(), "consolidate_completion")
	for key, want := range map[string]any{"level": "ERROR", "run_id": fixtureRunID, "normalization_attempt_id": fixtureNorm, "committed": true, "outcome": "failed", "classification": norm.Classification, "phase": "normalize", "provider_count": float64(2)} {
		if record[key] != want {
			t.Fatalf("%s=%v want %v in %v", key, record[key], want, record)
		}
	}
	if diagnostic, _ := record["diagnostic"].(string); !strings.Contains(diagnostic, "reviewer claude") {
		t.Fatalf("diagnostic=%q", diagnostic)
	}
}

func TestNormalizeCommitsFailedManifestForUnverifiableSource(t *testing.T) {
	for name, corrupt := range map[string]func(*memStore, ProviderWork){
		"corrupt embedded native source": func(store *memStore, p ProviderWork) {
			store.Objects["runs/"+fixtureRunID+"/"+manifests.ReviewResultPath(p.Provider, p.ReviewerKey(), p.ProviderAttemptID)] = []byte("replaced native review\n")
		},
		"missing provider completion": func(store *memStore, p ProviderWork) {
			delete(store.Objects, "runs/"+fixtureRunID+"/"+manifests.ReviewResultPath(p.Provider, p.ReviewerKey(), p.ProviderAttemptID))
		},
	} {
		t.Run(name, func(t *testing.T) {
			store, providers := fixtureRun(t, "codex")
			reviewBranch(t, store, providers[0], "")
			corrupt(store, providers[0])
			out, err := runStage(t, Normalize, store, normalizeRequest(providers[0]))
			if err != nil || out.Status != StatusRecorded || out.Classification != string(stage.ClassificationArtifactTransfer) {
				t.Fatalf("outcome=%+v err=%v", out, err)
			}
			m, ok := normalizationManifest(t, store, "codex")
			if !ok || m.Outcome != "failed" || m.NormalizationOutput != nil || m.Failure == "" {
				t.Fatalf("failed Normalize evidence: %+v", m)
			}
		})
	}
}

func TestNormalizeWithoutDurableStorageFailsLoudly(t *testing.T) {
	logs := logbudgettest.Capture(t, "extract", logctx.TaskARN, logbudget.TaskARN)
	store := newMemStore()
	store.OnPut = func(context.Context, string) error { return errors.New("PRIVATE_STORAGE_ERROR") }
	raw, _ := json.Marshal(normalizeRequest(ProviderWork{Provider: "codex", ReviewerID: "codex", ProviderAttemptID: "codexattempt0001"}))
	out, err := Normalize(context.Background(), raw, Host{Store: store})
	if err == nil || out.Status != "extract_failed" || out.Stage != "extract" || out.RunID != fixtureRunID {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	if strings.Contains(string(EncodeOutcome(out)), "PRIVATE_") {
		t.Fatalf("unsafe outcome: %s", EncodeOutcome(out))
	}
	logbudgettest.Check(t, logbudget.NormalizeFailed, logs.Bytes())
}

func TestDecodeNormalizeAcceptsIdentitiesOnly(t *testing.T) {
	valid := `{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","reviewer_id":"claude-medium","provider":"claude","provider_attempt_id":"a000000000000001","normalization_attempt_id":"n000000000000001"}`
	req, err := DecodeNormalize([]byte(valid))
	if err != nil || req.Identity().ReviewerKey() != "claude-medium" || req.Fixture {
		t.Fatalf("req=%+v err=%v", req, err)
	}
	for name, raw := range map[string]string{
		"source body":           strings.TrimSuffix(valid, "}") + `,"body":"native review"}`,
		"model override":        strings.TrimSuffix(valid, "}") + `,"model":"other"}`,
		"missing normalization": strings.Replace(valid, `,"normalization_attempt_id":"n000000000000001"`, "", 1),
		"invalid reviewer":      strings.Replace(valid, `claude-medium`, `Claude Medium`, 1),
		"unknown provider":      strings.Replace(valid, `"provider":"claude"`, `"provider":"other"`, 1),
		"invalid bucket":        strings.Replace(valid, `mar-dev-bucket`, `Invalid_Bucket`, 1),
	} {
		if _, err := DecodeNormalize([]byte(raw)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestCanceledNormalizationCommitsFailureAndNamesEndingDeadline(t *testing.T) {
	store, providers := fixtureRun(t, "codex")
	reviewBranch(t, store, providers[0], "")
	logs := logctxtest.Capture(t, "cloudstage")
	// Orchestration stopping the task cancels the stage context (SIGTERM).
	ctx, cancel := context.WithCancel(context.Background())
	raw, _ := json.Marshal(normalizeRequest(providers[0]))
	out, err := Normalize(ctx, raw, Host{Store: cancelAfterSourceRead{store, cancel}})
	if err != nil || out.Status != StatusRecorded || out.Classification == string(reviewer.Success) {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	if m, ok := normalizationManifest(t, store, "codex"); !ok || m.Outcome != "failed" || m.Input == nil {
		t.Fatalf("canceled Normalize lost evidence: %+v", m)
	}
	if !strings.Contains(logs.String(), `"msg":"stage_deadline_ended_work"`) || !strings.Contains(logs.String(), `"deadline":"task_canceled"`) {
		t.Fatalf("ending deadline was not logged: %s", logs.String())
	}
	if !strings.Contains(logs.String(), `"evidence_status":"not_started"`) {
		t.Fatalf("Normalize completion missing the capture status string: %s", logs.String())
	}
}

// cancelAfterSourceRead cancels the stage once the native source is read,
// as orchestration stopping the task would.
type cancelAfterSourceRead struct {
	*memStore
	cancel context.CancelFunc
}

func (s cancelAfterSourceRead) GetExact(ctx context.Context, bucket, key string, dest io.Writer, max int64) (int64, string, error) {
	size, sum, err := s.memStore.GetExact(ctx, bucket, key, dest, max)
	if strings.HasSuffix(key, "/"+manifests.ReviewResultFile) {
		s.cancel()
	}
	return size, sum, err
}

func TestStageDeadlineIsDistinguishedFromTaskCancellation(t *testing.T) {
	logs := logctxtest.Capture(t, "cloudstage")
	ctx, cancel := withStageTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	<-ctx.Done()
	logEndedDeadline(ctx, slog.LevelError)
	if !strings.Contains(logs.String(), `"deadline":"stage_deadline"`) {
		t.Fatalf("stage deadline was not identified: %s", logs.String())
	}
}

func TestNormalizationAndConsolidationLogBudget(t *testing.T) {
	// logbudgettest measures work_dir at the deployed work root.
	if logbudget.WorkRoot != WorkRoot {
		t.Fatalf("budget work root %q, stage containers use %q", logbudget.WorkRoot, WorkRoot)
	}
	useTaskWorkRoot(t)
	var enabled []string
	for _, instance := range reviewsettings.Defaults().ReviewerInstances() {
		if instance.Reviewer.Enabled {
			enabled = append(enabled, instance.Provider)
		}
	}
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "four completed Normalize results", true: "missing normalization"}[fail], func(t *testing.T) {
			store, providers := fixtureRun(t, enabled...)
			for _, p := range providers {
				reviewBranch(t, store, p, "")
			}
			logs := logbudgettest.Capture(t, "extract", logctx.TaskARN, logbudget.TaskARN)
			normalizations := providers
			if fail {
				normalizations = providers[:len(providers)-1]
			}
			for _, p := range normalizations {
				logs.Reset()
				out, err := runStage(t, Normalize, store, normalizeRequest(p))
				m, ok := normalizationManifest(t, store, p.ReviewerID)
				if err != nil || out.Status != StatusRecorded || out.Classification != string(reviewer.Success) || !ok || m.Outcome != "success" {
					t.Fatalf("normalize %s: %+v, %v, manifest %+v", p.ReviewerID, out, err, m)
				}
				logbudgettest.Check(t, logbudget.Normalize, logs.Bytes())
			}
			group := logbudgettest.Capture(t, "normalize", logctx.TaskARN, logbudget.TaskARN)
			out, err := runStage(t, Consolidate, store, ConsolidateRequest{
				RunID: fixtureRunID, Bucket: "mar-dev-bucket", ConsolidationAttemptID: fixtureNorm, Providers: providers, Fixture: true,
			})
			if err != nil || out.Status != StatusRecorded {
				t.Fatalf("normalize: %+v, %v", out, err)
			}
			m := consolidationManifest(t, store)
			if fail {
				if m.Outcome != "failed" || m.ConsolidatedOutput != nil || !strings.Contains(m.Failure, providers[len(providers)-1].ReviewerID) {
					t.Fatalf("missing Normalize did not fail Consolidate: %+v", m)
				}
				logbudgettest.Check(t, logbudget.Consolidate, group.Bytes())
				return
			}
			if m.Outcome != "success" || m.ConsolidatedOutput == nil || len(m.Input.Providers) != len(providers) {
				t.Fatalf("Consolidate lost Normalize outcomes: %+v", m)
			}
			for _, p := range m.Input.Providers {
				if p.Normalization == nil {
					t.Fatalf("missing linked Normalize for %s", p.ReviewerKey())
				}
			}
			logbudgettest.Check(t, logbudget.Consolidate, group.Bytes())
		})
	}
}

func TestConsolidationDeadlineLogBudget(t *testing.T) {
	var lifetime time.Duration
	for _, workload := range logbudget.Workloads(1) {
		for _, task := range workload.Tasks {
			if task.Stage == logbudget.ConsolidateFailed {
				lifetime = task.Duration
			}
		}
	}
	if want := 4*time.Minute + 41*time.Second; lifetime != want {
		t.Fatalf("modeled Consolidate lifetime = %s, want %s for one minute of native work plus the reserve", lifetime, want)
	}
	for _, overrun := range []bool{false, true} {
		name := "native_cutoff"
		if overrun {
			name = "hard_deadline"
		}
		t.Run(name, func(t *testing.T) { measureConsolidationDeadline(t, lifetime, overrun) })
	}
}

func measureConsolidationDeadline(t *testing.T, lifetime time.Duration, overrun bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		// Stored timing events carry the clock with nanoseconds, as on a host.
		time.Sleep(123456789 * time.Nanosecond)
		useTaskWorkRoot(t)
		store, providers := fixtureRun(t, "codex")
		reviewBranch(t, store, providers[0], "")
		if out, err := runStage(t, Normalize, store, normalizeRequest(providers[0])); err != nil || out.Status != StatusRecorded || out.Classification != "success" {
			t.Fatalf("Normalize: %+v, %v", out, err)
		}
		// Reproduce the deadlines installed by Begin in the unprivileged suite.
		// Delay entry to the consolidation pipeline until its cutoff or the hard
		// deadline. The latter keeps the worst case for diagnostic log bytes.
		deadline := time.Now().Add(lifetime)
		cutoff := deadline.Add(-logbudget.CompletionReserve)
		ctx, cancel, err := ExecutionContext(context.Background(), deadline.Format(time.RFC3339Nano))
		if err != nil {
			t.Fatal(err)
		}
		defer cancel()
		ctx = WithNativeDeadline(ctx, cutoff)
		// The fixture runs no agent, so only the hard deadline ends it; the
		// cutoff is measured on hosted consolidation, which it stops before an agent.
		req := ConsolidateRequest{RunID: fixtureRunID, Bucket: "mar-dev-bucket", ConsolidationAttemptID: fixtureNorm, Providers: providers, Fixture: true}
		if !overrun {
			req.Fixture, req.Agent = false, "codex"
			// A fixture-shaped root lets the measurement give work_dir its
			// deployed width.
			root, err := os.MkdirTemp("", "mar-fixture-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(root)
			taskWorkRoot = root
		}
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		logs := logbudgettest.Capture(t, "normalize", logctx.TaskARN, logbudget.TaskARN)
		out, err := Consolidate(ctx, raw, Host{Store: store, Schemas: func() (findings.OperationSchemas, error) {
			schemas, err := repoSchemas()
			if overrun {
				<-ctx.Done()
			} else {
				<-time.After(time.Until(cutoff))
			}
			return schemas, err
		}})
		// Only the hard deadline ends the stage context; the cutoff ends native work.
		if out.Classification == "success" || strings.Contains(logs.String(), `"msg":"stage_deadline_ended_work"`) != overrun ||
			overrun && !strings.Contains(logs.String(), `"deadline":"execution_deadline"`) {
			t.Fatalf("deadline did not end Consolidate: %+v, %v\n%s", out, err, logs)
		}
		// cmd/reviewer's Consolidate deadline budget case writes the overrun outcome.
		want := Outcome{RunID: fixtureRunID, Stage: "normalize", Status: StatusRecorded, Classification: "timed_out", Phase: "native_work", Message: "the provider did not finish within the time allowed"}
		if overrun {
			want.Phase, want.Message = "", "this step ran out of time"
		}
		if out != want || err != nil {
			t.Fatalf("deadline outcome = %+v, %v, want %+v", out, err, want)
		}
		logbudgettest.Check(t, logbudget.ConsolidateFailed, logs.Bytes())
	})
}
