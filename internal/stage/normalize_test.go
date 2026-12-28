package stage

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

const (
	testBucket = "mar-test-bucket"
	testRun    = "run0000000000001"
	testNorm   = "norm000000000001"
)

// memStore is the S3 fixture: create-only objects, exact size/digest checks,
// 404-shaped misses and an optional per-role IAM policy.
type memStore struct {
	mu         sync.Mutex
	objects    map[string][]byte
	canRead    func(key string) bool
	canWrite   func(key string) bool
	readDenied []string
}

type notFound struct{}

func (notFound) Error() string       { return "NoSuchKey" }
func (notFound) HTTPStatusCode() int { return 404 }

func newMemStore() *memStore { return &memStore{objects: map[string][]byte{}} }

func (s *memStore) HeadBucket(context.Context, string) error { return nil }

func (s *memStore) PutImmutable(_ context.Context, _, key string, r io.Reader, size int64, sum, _ string) error {
	body, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.canWrite != nil && !s.canWrite(key) {
		return errors.New("AccessDenied: " + key)
	}
	gotSize, gotSum := artifacts.HashBytes(body)
	if gotSize != size || gotSum != sum {
		return errors.New("artifact identity does not match bytes")
	}
	if _, ok := s.objects[key]; ok {
		return artifacts.ErrAlreadyExists
	}
	s.objects[key] = body
	return nil
}

func (s *memStore) get(key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.canRead != nil && !s.canRead(key) {
		s.readDenied = append(s.readDenied, key)
		return nil, errors.New("AccessDenied: " + key)
	}
	body, ok := s.objects[key]
	if !ok {
		return nil, notFound{}
	}
	return body, nil
}

func (s *memStore) GetVerified(_ context.Context, _, key string, dest io.Writer, size int64, sum string) error {
	body, err := s.get(key)
	if err != nil {
		return err
	}
	gotSize, gotSum := artifacts.HashBytes(body)
	if gotSize != size || gotSum != sum {
		return errors.New("checksum mismatch")
	}
	_, err = dest.Write(body)
	return err
}

func (s *memStore) GetExact(_ context.Context, _, key string, dest io.Writer, max int64) (int64, string, error) {
	body, err := s.get(key)
	if err != nil {
		return 0, "", err
	}
	if int64(len(body)) > max {
		return 0, "", artifacts.ErrSizeLimit
	}
	size, sum := artifacts.HashBytes(body)
	_, err = dest.Write(body)
	return size, sum, err
}

func (s *memStore) key(rel string) string { return artifacts.RunPrefix(testRun) + "/" + rel }

func (s *memStore) put(t *testing.T, rel string, body []byte) (int64, string) {
	t.Helper()
	size, sum := artifacts.HashBytes(body)
	s.objects[s.key(rel)] = body
	return size, sum
}

func (s *memStore) keysUnder(prefix string) []string {
	var out []string
	for key := range s.objects {
		if strings.HasPrefix(key, s.key(prefix)) {
			out = append(out, key)
		}
	}
	return out
}

const testDiff = "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,1 +1,2 @@\n package a\n+func F() {}\n"

type nativeFixture struct {
	provider string
	body     string // empty => failed native review
}

// seedRun writes a provider-keyed run and committed provider attempts.
func seedRun(t *testing.T, store *memStore, natives ...nativeFixture) []ProviderAttemptIdentity {
	t.Helper()
	return seedRunWithSettings(t, store, nil, natives...)
}

// seedRunWithSettings is seedRun with frozen run settings.
func seedRunWithSettings(t *testing.T, store *memStore, settings *reviewsettings.Snapshot, natives ...nativeFixture) []ProviderAttemptIdentity {
	t.Helper()
	diffSize, diffSum := artifacts.HashBytes([]byte(testDiff))
	tarSize, tarSum := artifacts.HashBytes([]byte("checkout"))
	snapshot, err := artifacts.SnapshotKey(testRun, tarSum)
	if err != nil {
		t.Fatal(err)
	}
	store.objects[snapshot] = []byte("checkout")
	var providers []string
	for _, n := range natives {
		providers = append(providers, n.provider)
	}
	commit := strings.Repeat("a", 40)
	run := prepare.Manifest{
		SelectedReviewers: providers, SchemaVersion: prepare.RunManifestSchema, RunID: testRun,
		Repository: prepare.RepositoryIdentity{Owner: "octo", Name: "repo", ID: 1}, PullRequest: 7,
		BaseCommit: commit, HeadCommit: commit, MergeBaseCommit: commit, PreparedAt: "2026-09-22T12:00:00Z",
		Artifacts: []prepare.Artifact{{Path: "checkout.tar.gz", SizeBytes: tarSize, SHA256: tarSum}, {Path: "diff.patch", SizeBytes: diffSize, SHA256: diffSum}},
		Settings:  settings,
	}
	rawRun, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	runSize, runSum := artifacts.HashBytes(rawRun)
	store.put(t, artifacts.PrepareResultPath, testevidence.Preparation(t, rawRun, []byte(testDiff)))
	var ids []ProviderAttemptIdentity
	for i, n := range natives {
		attempt := "attempt00000000" + string(rune('1'+i))
		started := time.Date(2026, 9, 22, 12, 0, 0, 0, time.UTC)
		m := NewProviderManifest(testRun, n.provider, attempt, "native-model", "high", runSum, runSize, started)
		m.CompletedAt, m.CheckoutIntegrity = started.Add(time.Minute).Format(time.RFC3339), "clean"
		if n.body == "" {
			m.Outcome, m.Classification = "failed", string(reviewer.NativeFailed)
		} else {
			m.Outcome, m.Classification = "success", string(reviewer.Success)
			size, sum := artifacts.HashBytes([]byte(n.body))
			m.NativeOutput = &RetainedObject{SizeBytes: size, SHA256: sum}
		}
		var native []byte
		if n.body != "" {
			native = []byte(n.body)
		}
		raw, err := manifests.EncodeReviewResult(manifests.ReviewResult{Manifest: m, NativeOutput: native, Measurements: telemetry.UnstartedMeasurements()})
		if err != nil {
			t.Fatal(err)
		}
		store.put(t, manifests.ReviewResultPath(n.provider, n.provider, attempt), raw)
		ids = append(ids, ProviderAttemptIdentity{Provider: n.provider, AttemptID: attempt})
	}
	return ids
}

// agent is the controlled model: it writes normalization documents over the
// exact native bytes and one-finding-per-group selections.
type agent struct {
	comments   map[string]string // passage => normalized comment; others are context
	warn       string            // finding ID suffix to flag
	evidence   string            // override the call reference for mismatch tests
	capture    *reviewer.StepCapture
	fail       error
	rejectCall func()
}

func (a agent) Run(ctx context.Context, req findings.Request) error {
	if a.rejectCall != nil {
		a.rejectCall()
	}
	if a.fail != nil {
		return a.fail
	}
	input, err := os.ReadFile(req.InputPath)
	if err != nil {
		return err
	}
	var out []byte
	switch req.Operation {
	case findings.OpNormalize:
		out = a.normalize(input)
	case findings.OpConsolidate:
		out = a.group(input)
	}
	if a.capture != nil {
		cfg := reviewer.Config{Evidence: &reviewer.EvidenceConfig{Sealed: &reviewer.SealedCaptureConfig{Step: a.capture, Call: req.Sequence},
			Provider: req.Agent, Model: req.Model, Reasoning: req.Reasoning, Operation: string(req.Operation), Result: req.Evidence}}
		sequence := cfg.NewProcessSequence(ctx)
		sequence.Snapshot("fixture-output", out)
		_ = sequence.Finish(nil)
	}
	if a.evidence != "" && req.Evidence != nil {
		req.Evidence.Path = a.evidence
	}

	return os.WriteFile(req.OutputPath, out, 0o600)
}

func (a agent) normalize(source []byte) []byte {
	doc := findings.FindingDocument{Version: findings.NormalizationSchemaVersion, SourceSHA256: sha(source), Complete: true, Selections: []findings.FindingSelection{}}
	offset := 0
	for _, passage := range strings.SplitAfter(string(source), "\n\n") {
		trimmed := strings.TrimRight(passage, "\n")
		start, end := offset, offset+len(trimmed)
		offset += len(passage)
		if strings.TrimSpace(trimmed) == "" {
			continue
		}
		doc.NextID++
		entry := findings.FindingSelection{ID: "entry-" + strconv.Itoa(doc.NextID), Start: start, End: end}
		if comment, ok := a.comments[trimmed]; ok {
			entry.Kind, entry.Comment = "finding", comment
			if trimmed == "An empty list causes a panic in F." {
				at := strings.Index(trimmed, "F.")
				entry.CodeSources = []findings.CodeSource{{Start: start + at, End: start + at + 1}}
			}
		} else {
			entry.Kind, entry.Reason = "context", "summary without a concern"
		}
		doc.Selections = append(doc.Selections, entry)
	}
	doc.NextID++
	raw, _ := json.Marshal(doc)
	return raw
}

func (a agent) group(input []byte) []byte {
	var in struct {
		Findings []struct {
			ID string `json:"id"`
		} `json:"findings"`
	}
	_ = json.Unmarshal(input, &in)
	out := findings.Consolidation{Groups: []findings.FindingGroup{}, Warnings: []findings.FidelityWarning{}}
	for _, f := range in.Findings {
		out.Groups = append(out.Groups, findings.FindingGroup{Members: []string{f.ID}, Representative: f.ID, Rationale: "distinct concern"})
		if a.warn != "" && strings.HasSuffix(f.ID, a.warn) {
			out.Warnings = append(out.Warnings, findings.FidelityWarning{FindingID: f.ID, Reason: "comment drops the stated condition"})
		}
	}
	raw, _ := json.Marshal(out)
	return raw
}

func sha(b []byte) string { _, sum := artifacts.HashBytes(b); return sum }

var fixedNow = func() time.Time { return time.Date(2026, 9, 22, 12, 5, 0, 0, time.UTC) }

// normalize runs the branch exactly as a stage host does: prepare, normalize in
// a private work directory, commit.
func normalize(t *testing.T, store artifacts.Store, id ProviderAttemptIdentity, a agent) NormalizationResult {
	t.Helper()
	identity := NormalizationIdentity{RunID: testRun, ReviewerID: id.ReviewerID, Provider: id.Provider, ProviderAttemptID: id.AttemptID, ConsolidationAttemptID: testNorm}
	a.capture = fixtureFindingsCapture(manifests.NormalizeResultPath(identity.ReviewerKey(), testNorm))
	started := fixedNow()
	work, err := PrepareNormalization(context.Background(), store, testBucket, identity)
	var piped findings.PipelineResult
	if err == nil {
		piped, err = findings.RunNormalize(context.Background(), a, findings.PipelineWork{Agent: work.Agent, Model: work.Model, Reasoning: work.Reasoning, WorkDir: t.TempDir()}, work.Source)
	}
	return CommitNormalization(context.Background(), NormalizationCommit{Store: store, Now: fixedNow, Work: work, Started: started, Result: piped, Capture: a.capture.Finish(err), RunErr: err})
}

func fixtureFindingsCapture(path string) *reviewer.StepCapture {
	return &reviewer.StepCapture{Identity: agentoutput.Invocation{Local: "localcapture0001"}, Path: path}
}

func storedNormalizeResult(t *testing.T, store *memStore, path string) manifests.NormalizeResult {
	t.Helper()
	r, err := manifests.DecodeNormalizeResult(store.objects[store.key(path)])
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func storedConsolidateResult(t *testing.T, store *memStore) manifests.ConsolidateResult {
	t.Helper()
	r, err := manifests.DecodeConsolidateResult(store.objects[store.key(manifests.ConsolidateResultPath(testNorm))])
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func group(t *testing.T, store artifacts.Store, ids []ProviderAttemptIdentity, a agent) ConsolidateResult {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", "schemas"))
	if err != nil {
		t.Fatal(err)
	}
	schemas, err := findings.LoadOperationSchemas(root)
	if err != nil {
		t.Fatal(err)
	}
	a.capture = fixtureFindingsCapture(manifests.ConsolidateResultPath(testNorm))
	return ExecuteConsolidate(context.Background(), ConsolidateRequest{
		Store: store, Now: fixedNow, Bucket: testBucket, RunID: testRun, ConsolidationAttemptID: testNorm,
		Providers: ids, Schemas: schemas, FindingsAgent: a, WorkDir: t.TempDir(), Capture: a.capture,
	})
}

const (
	codexReview = "Overall the change is small.\n\nAn empty list causes a panic in F.\n\nThe retry loop never stops when the context is cancelled."
	claudeProse = "I reviewed the diff carefully and found nothing that needs to change."
)

var reviewAgent = agent{comments: map[string]string{
	"An empty list causes a panic in F.":                        "### Guard empty lists\n\nAn empty list causes a panic in `F`.",
	"The retry loop never stops when the context is cancelled.": "### Stop retrying after cancellation\n\nThe retry loop never stops when the context is cancelled.",
}}

func loadConsolidation(t *testing.T, store *memStore, result ConsolidateResult) manifests.ConsolidationAttempt {
	t.Helper()
	if !ManifestCommittedConsolidation(result) {
		t.Fatalf("normalization manifest was not committed: %v", result.Err)
	}
	return storedConsolidateResult(t, store).Manifest
}

func TestIndependentNormalizationsFeedOneConsolidationPublication(t *testing.T) {
	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview}, nativeFixture{reviewer.Claude, claudeProse})
	a := reviewAgent
	a.warn = "entry-3"

	codex := normalize(t, store, ids[0], a)
	if codex.Status != manifests.NormalizationRecorded || codex.Err != nil || len(codex.Findings) != 2 {
		t.Fatalf("codex Normalize status=%s findings=%d err=%v", codex.Status, len(codex.Findings), codex.Err)
	}
	// Nonempty prose without a concern is a successful zero-finding review.
	claude := normalize(t, store, ids[1], a)
	if claude.Status != manifests.NormalizationRecorded || claude.Err != nil || len(claude.Findings) != 0 {
		t.Fatalf("zero-finding Normalize status=%s findings=%d err=%v", claude.Status, len(claude.Findings), claude.Err)
	}
	model, reasoning := normalizeModelSelection(prepare.Manifest{})
	for _, r := range []NormalizationResult{codex, claude} {
		m := r.Manifest
		if m.Model != model || m.Reasoning != reasoning {
			t.Fatalf("Normalize did not record the frozen Normalize selection: %s/%s", m.Model, m.Reasoning)
		}
		if m.Input == nil || m.Input.Source.Path != manifests.ReviewResultPath(m.Provider, m.ReviewerKey(), m.ProviderAttemptID) {
			t.Fatalf("Normalize is not linked to its native source: %+v", m.Input)
		}
		if _, err := manifests.DecodeNormalizeResult(store.objects[store.key(r.ManifestPath)]); err != nil {
			t.Fatalf("stored Normalize manifest does not decode: %v", err)
		}
	}

	store.canWrite = func(string) bool { return false }
	failed := group(t, store, ids, a)
	if reviewer.Classify(failed.Err) != ClassificationArtifactTransfer || failed.Manifest.ConsolidatedOutput != nil || failed.Manifest.Warnings != nil {
		t.Fatalf("failed commit left output=%v warnings=%v err=%v", failed.Manifest.ConsolidatedOutput, failed.Manifest.Warnings, failed.Err)
	}
	store.canWrite = nil
	result := group(t, store, ids, a)
	if result.Err != nil || result.Review == nil {
		t.Fatalf("Consolidate failed: %v", result.Err)
	}
	m := loadConsolidation(t, store, result)
	if m.SchemaVersion != manifests.ConsolidationAttemptSchema || m.Outcome != "success" {
		t.Fatalf("unexpected manifest: %+v", m)
	}
	for i, p := range m.Input.Providers {
		want := []NormalizationResult{codex, claude}[i]
		if p.Normalization == nil || p.Normalization.Path != want.ManifestPath || p.Normalization.SHA256 != want.ManifestSHA256 {
			t.Fatalf("provider %s is not linked to its committed Normalize: %+v", p.Provider, p.Normalization)
		}
	}
	published, _ := json.Marshal(result.Review)
	for _, comment := range reviewAgent.comments {
		if !strings.Contains(string(published), strings.ReplaceAll(comment, "`", "\\u0060")) && !strings.Contains(string(published), jsonString(comment)) {
			t.Fatalf("selected comment was not published unchanged: %q in %s", comment, published)
		}
	}
	// The advisory warning is retained with identities and never blocks.
	warnings, err := manifests.DecodeFidelityWarnings(storedConsolidateResult(t, store).Warnings)
	if err != nil || len(warnings.Warnings) != 1 {
		t.Fatalf("warnings=%+v err=%v", warnings, err)
	}
	w := warnings.Warnings[0]
	if w.FindingID != "codex-entry-3" || !w.Selected || w.GroupRepresentative != w.FindingID || w.Provider != reviewer.Codex || w.Normalization.Path != codex.ManifestPath {
		t.Fatalf("warning lost identity: %+v", w)
	}
	if len(result.Warnings) != 1 {
		t.Fatalf("result warnings=%d", len(result.Warnings))
	}
}

func jsonString(s string) string {
	raw, _ := json.Marshal(s)
	return strings.Trim(string(raw), `"`)
}

func TestConsolidationBlocksPublicationWithoutVerifiedNormalization(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(t *testing.T, store *memStore, ids []ProviderAttemptIdentity)
		class  reviewer.Classification
		detail string
	}{
		{"missing manifest", func(t *testing.T, store *memStore, ids []ProviderAttemptIdentity) {}, ClassificationArtifactTransfer, "Normalize did not save a result"},
		{"failed normalization", func(t *testing.T, store *memStore, ids []ProviderAttemptIdentity) {
			if r := normalize(t, store, ids[1], agent{fail: &reviewer.Error{Classification: reviewer.TimedOut, Phase: "wait", Message: "normalization deadline exceeded"}}); r.Status != manifests.NormalizationFailed || !NormalizationCommitted(r) {
				t.Fatalf("failed Normalize was not durably recorded: %+v", r)
			}
		}, reviewer.TimedOut, "Normalize failed (ran out of time before finishing)"},
		{"unreadable result", func(t *testing.T, store *memStore, ids []ProviderAttemptIdentity) {
			path := normalize(t, store, ids[1], reviewAgent).ManifestPath
			store.canRead = func(key string) bool { return !strings.HasSuffix(key, path) }
		}, ClassificationArtifactTransfer, "MAR could not read the Normalize result from S3"},
		{"corrupt manifest", func(t *testing.T, store *memStore, ids []ProviderAttemptIdentity) {
			r := normalize(t, store, ids[1], reviewAgent)
			store.objects[store.key(r.ManifestPath)] = []byte("{not json")
		}, ClassificationArtifactTransfer, "could not be verified"},
		{"corrupt normalization document", func(t *testing.T, store *memStore, ids []ProviderAttemptIdentity) {
			r := normalize(t, store, ids[1], reviewAgent)
			doc := storedNormalizeResult(t, store, r.ManifestPath)
			doc.Findings = []byte(`{"version":"tampered"}`)
			store.objects[store.key(r.ManifestPath)] = testevidence.Gzip(t, doc)
		}, ClassificationArtifactTransfer, "could not be verified"},
		{"manifest linked to another source", func(t *testing.T, store *memStore, ids []ProviderAttemptIdentity) {
			r := normalize(t, store, ids[1], reviewAgent)
			doc := storedNormalizeResult(t, store, r.ManifestPath)
			doc.Manifest.Input.Source.SHA256 = strings.Repeat("e", 64)
			raw, err := manifests.EncodeNormalizeResult(doc)
			if err != nil {
				t.Fatal(err)
			}
			store.objects[store.key(r.ManifestPath)] = raw
		}, ClassificationArtifactTransfer, "does not match this run and review"},
		{"manifest from another model", func(t *testing.T, store *memStore, ids []ProviderAttemptIdentity) {
			r := normalize(t, store, ids[1], reviewAgent)
			doc := storedNormalizeResult(t, store, r.ManifestPath)
			doc.Manifest.Model = "other-model"
			doc.Capture.Metadata.Model = "other-model"
			for i := range doc.Capture.Calls {
				doc.Capture.Calls[i].Metadata.Model = "other-model"
			}
			store.objects[store.key(r.ManifestPath)] = testevidence.Gzip(t, doc)
		}, ClassificationArtifactTransfer, "did not use the model in this run's settings"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemStore()
			ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview}, nativeFixture{reviewer.Claude, codexReview})
			if r := normalize(t, store, ids[0], reviewAgent); r.Status != manifests.NormalizationRecorded {
				t.Fatalf("sibling Normalize: %v", r.Err)
			}
			tc.setup(t, store, ids)
			result := group(t, store, ids, reviewAgent)
			m := loadConsolidation(t, store, result)
			if m.Outcome != "failed" || m.Classification != string(tc.class) || result.Review != nil {
				t.Fatalf("outcome=%s class=%s review=%v err=%v", m.Outcome, m.Classification, result.Review != nil, result.Err)
			}
			if !strings.Contains(m.Failure, "reviewer claude") || !strings.Contains(m.Failure, tc.detail) {
				t.Fatalf("failure does not explain the missing Normalize: %q", m.Failure)
			}
			advice := "resolve the Normalize failure first"
			if tc.class == ClassificationArtifactTransfer {
				advice = "check S3 access"
			}
			if agent, text := ConsolidateOutcome(m); agent != "" || !strings.Contains(text, advice) {
				t.Fatalf("wrong guidance: %s: %s", agent, text)
			}
			if storedConsolidateResult(t, store).Output != nil {
				t.Fatal("a review was published despite a missing Normalize")
			}
			if m.Input.Providers[0].Normalization == nil || m.Input.Providers[1].Normalization != nil {
				t.Fatalf("failed Consolidate must link exactly the verified Normalize results: %+v", m.Input.Providers)
			}
		})
	}
}

// PR 31 run 944ab1533cf68c80 had five failed normalization results, but the aggregate
// named only the first and last: nested errors.Join values hid the rest.
func TestConsolidationNamesEveryFailedNormalization(t *testing.T) {
	store := newMemStore()
	natives := []nativeFixture{{reviewer.Codex, codexReview}, {reviewer.Claude, codexReview}, {reviewer.Grok, codexReview}, {reviewer.Antigravity, codexReview}}
	ids := seedRun(t, store, natives...)
	limited := agent{fail: &reviewer.Error{Provider: "normalizer", Classification: reviewer.UsageLimit, Phase: "dispatch", Message: "Codex subscription usage limit was reached"}}
	for _, id := range ids {
		if r := normalize(t, store, id, limited); r.Status != manifests.NormalizationFailed || !NormalizationCommitted(r) {
			t.Fatalf("failed Normalize was not durably recorded: %+v", r)
		}
	}
	m := loadConsolidation(t, store, group(t, store, ids, reviewAgent))
	if m.Outcome != "failed" || m.Classification != string(reviewer.UsageLimit) {
		t.Fatalf("outcome=%s class=%s", m.Outcome, m.Classification)
	}
	for _, n := range natives {
		if !strings.Contains(m.Failure, "reviewer "+n.provider+": Normalize failed (subscription usage limit reached)") {
			t.Fatalf("aggregate failure omits %s: %q", n.provider, m.Failure)
		}
	}
}

func TestVerifyNormalizationSourceRejectsUnusableReviews(t *testing.T) {
	store := newMemStore()
	settings := reviewsettings.Defaults()
	ids := seedRunWithSettings(t, store, &reviewsettings.Snapshot{Revision: 1, RepositoryID: 1, Settings: settings}, nativeFixture{reviewer.Codex, codexReview})
	for want, change := range map[string]func(*LoadedRun, *LoadedProviderAttempt){
		"":             func(_ *LoadedRun, p *LoadedProviderAttempt) { p.Manifest.ReviewerID = "" }, // provider-name alias
		"not selected": func(r *LoadedRun, _ *LoadedProviderAttempt) { r.Manifest.SelectedReviewers = nil },
		"does not match the settings saved for this run": func(r *LoadedRun, _ *LoadedProviderAttempt) { r.Manifest.Settings.Settings.Instances = nil },
		"did not finish successfully":                    func(_ *LoadedRun, p *LoadedProviderAttempt) { p.NativeBody = nil },
		"does not match this run":                        func(r *LoadedRun, _ *LoadedProviderAttempt) { r.Size++ },
	} {
		run, err := LoadRunManifest(t.Context(), store, testBucket, testRun)
		if err != nil {
			t.Fatal(err)
		}
		loaded, err := LoadProviderAttempts(t.Context(), store, testBucket, testRun, ids)
		if err != nil {
			t.Fatal(err)
		}
		change(&run, &loaded[0])
		err = VerifyNormalizationSource(run, loaded[0])
		if want == "" && err != nil || want != "" && (reviewer.Classify(err) != reviewer.InvalidRequest || !strings.Contains(err.Error(), want)) {
			t.Fatalf("want %q, got %v", want, err)
		}
	}
}

func TestInvalidNativeSourceIsNotAZeroFindingReview(t *testing.T) {
	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview})
	delete(store.objects, store.key(manifests.ReviewResultPath(reviewer.Codex, reviewer.Codex, ids[0].AttemptID)))
	r := normalize(t, store, ids[0], reviewAgent)
	if r.Status != manifests.NormalizationFailed || !NormalizationCommitted(r) || reviewer.Classify(r.Err) != ClassificationArtifactTransfer || r.Manifest.Input != nil || r.Findings != nil {
		t.Fatalf("missing native source did not fail explicitly: status=%s err=%v manifest=%+v", r.Status, r.Err, r.Manifest)
	}
	if _, err := manifests.DecodeNormalizeResult(store.objects[store.key(r.ManifestPath)]); err != nil {
		t.Fatalf("failure manifest is not durable evidence: %v", err)
	}
}

func TestNativeFailureSkipsNormalizationWithoutBlockingSiblings(t *testing.T) {
	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview}, nativeFixture{reviewer.Claude, ""})
	if r := normalize(t, store, ids[0], reviewAgent); r.Status != manifests.NormalizationRecorded {
		t.Fatal(r.Err)
	}
	result := group(t, store, ids, reviewAgent)
	m := loadConsolidation(t, store, result)
	if m.Outcome != "success" || m.Input.Providers[1].Normalization != nil || result.Review == nil {
		t.Fatalf("native failure changed sibling publication: %+v err=%v", m, result.Err)
	}

	all := newMemStore()
	failedIDs := seedRun(t, all, nativeFixture{reviewer.Codex, ""}, nativeFixture{reviewer.Claude, ""})
	skipped := group(t, all, failedIDs, reviewAgent)
	if !skipped.Skipped || ManifestCommittedConsolidation(skipped) {
		t.Fatalf("all-native-failure policy changed: %+v", skipped)
	}
	// A request to normalize a failed native review records an explicit failure.
	r := normalize(t, all, failedIDs[0], reviewAgent)
	if r.Status != manifests.NormalizationFailed || reviewer.Classify(r.Err) != reviewer.InvalidRequest {
		t.Fatalf("Normalize of failed native review: %+v", r)
	}
}

func TestNormalizationLaunchFailureRetainsOrchestrationEvidence(t *testing.T) {
	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview})
	id := NormalizationIdentity{RunID: testRun, Provider: reviewer.Codex, ProviderAttemptID: ids[0].AttemptID, ConsolidationAttemptID: testNorm}
	failure := NormalizationLaunchFailure{
		Identity: id, Bucket: testBucket, Error: "States.TaskFailed",
		ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:review:run",
		TaskARN:      "arn:aws:ecs:us-east-1:123456789012:task/cluster/abc",
		Cause:        `{"StopCode":"TaskFailedToStart","StoppedReason":"CannotPullContainerError"}`,
	}
	r, err := RecordNormalizationLaunchFailure(context.Background(), store, fixedNow, failure)
	if err != nil || r.Status != manifests.NormalizationFailed || !NormalizationCommitted(r) || reviewer.Classify(r.Err) != reviewer.LaunchFailed {
		t.Fatalf("launch failure not recorded: %+v err=%v", r, err)
	}
	if r.Manifest.RecordedBy != "orchestration" || r.Manifest.Input == nil || r.Manifest.Model == "" {
		t.Fatalf("launch failure lacks orchestration identity: %+v", r.Manifest)
	}
	prefix := manifests.NormalizePrefix(id.ReviewerKey(), id.ConsolidationAttemptID) + "/"
	keys := store.keysUnder(prefix)
	if len(keys) != 2 || r.ManifestPath != prefix+"result.json.gz" || r.Manifest.LaunchEvidence.Path != prefix+"launch-evidence" {
		t.Fatalf("Normalize launch failure wrote %v; result=%s launch=%s", keys, r.ManifestPath, r.Manifest.LaunchEvidence.Path)
	}
	raw := store.objects[store.key(r.Manifest.LaunchEvidence.Path)]
	if err := manifests.VerifyNormalizationLaunchEvidence(raw, r.Manifest); err != nil {
		t.Fatal(err)
	}
	var evidence manifests.NormalizationLaunchEvidence
	_ = json.Unmarshal(raw, &evidence)
	if evidence.TaskARN != failure.TaskARN || evidence.Cause != failure.Cause || evidence.CauseWithheld {
		t.Fatalf("launch cause was not retained: %+v", evidence)
	}
	again, err := RecordNormalizationLaunchFailure(context.Background(), store, fixedNow, failure)
	if err != nil || again.ManifestSHA256 != r.ManifestSHA256 {
		t.Fatalf("repeated report replaced canonical evidence: %v", err)
	}
	result := group(t, store, ids, reviewAgent)
	m := loadConsolidation(t, store, result)
	if m.Outcome != "failed" || m.Classification != string(reviewer.LaunchFailed) || !strings.Contains(m.Failure, "Normalize failed (stopped without saving a result)") {
		t.Fatalf("launch failure did not block publication: %s/%s %s", m.Outcome, m.Classification, m.Failure)
	}
	if agent, text := ConsolidateOutcome(m); agent != "" || !strings.Contains(text, "resolve the Normalize failure first") {
		t.Fatalf("blocked Consolidate attributed to %q: %s", agent, text)
	}

	// Unsafe causes are withheld explicitly rather than retained or dropped silently.
	other := newMemStore()
	otherIDs := seedRun(t, other, nativeFixture{reviewer.Codex, codexReview})
	unsafe := failure
	unsafe.Identity.ProviderAttemptID = otherIDs[0].AttemptID
	unsafe.Cause = "token=" + "ghp_" + strings.Repeat("A", 36)
	r, err = RecordNormalizationLaunchFailure(context.Background(), other, fixedNow, unsafe)
	if err != nil {
		t.Fatal(err)
	}
	var withheld manifests.NormalizationLaunchEvidence
	_ = json.Unmarshal(other.objects[other.key(r.Manifest.LaunchEvidence.Path)], &withheld)
	if !withheld.CauseWithheld || withheld.Cause != "" {
		t.Fatalf("unsafe cause retained: %+v", withheld)
	}
}

func TestNormalizationOrchestrationTimeoutRetainsItsClassification(t *testing.T) {
	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview})
	failure := NormalizationLaunchFailure{
		Identity: NormalizationIdentity{RunID: testRun, Provider: reviewer.Codex, ProviderAttemptID: ids[0].AttemptID, ConsolidationAttemptID: testNorm},
		Bucket:   testBucket, Error: "States.Timeout", Cause: "Task exceeded its orchestration deadline",
		ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:review:run",
	}
	result, err := RecordNormalizationLaunchFailure(context.Background(), store, fixedNow, failure)
	if err != nil || !NormalizationCommitted(result) || reviewer.Classify(result.Err) != reviewer.TimedOut {
		t.Fatalf("timeout classification lost: %+v / %v", result, err)
	}
	evidence := store.objects[store.key(result.Manifest.LaunchEvidence.Path)]
	if err := manifests.VerifyNormalizationLaunchEvidence(evidence, result.Manifest); err != nil {
		t.Fatal(err)
	}
	aggregate := loadConsolidation(t, store, group(t, store, ids, reviewAgent))
	if aggregate.Outcome != "failed" || aggregate.Classification != string(reviewer.TimedOut) {
		t.Fatalf("aggregate lost timeout: %s/%s", aggregate.Outcome, aggregate.Classification)
	}
}

func TestNormalizationEvidenceMustStayInNormalizationPrefix(t *testing.T) {
	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview})
	a := reviewAgent
	a.evidence = manifests.ReviewResultPath(reviewer.Codex, reviewer.Codex, "otherattempt0001")
	r := normalize(t, store, ids[0], a)
	if r.Status != manifests.NormalizationFailed || reviewer.Classify(r.Err) != ClassificationArtifactTransfer || r.Manifest.NormalizationOutput != nil {
		t.Fatalf("foreign evidence reference accepted: %+v", r)
	}
}

// Normalize reads Prepare and Review results. Consolidate also reads
// Normalize results. Each stage writes only its own result.
func TestStageRolesNeedOnlyTheirDeclaredObjects(t *testing.T) {
	runKey := func(rel string) string { return artifacts.RunPrefix(testRun) + "/" + rel }
	providerObject := func(key string) bool {
		ok, _ := path.Match(runKey("review/*/*/*/result.json.gz"), key)
		return ok
	}
	normalizationRead := func(key string) bool {
		return key == runKey(artifacts.PrepareResultPath) || providerObject(key)
	}
	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview}, nativeFixture{reviewer.Claude, claudeProse})
	for _, id := range ids {
		store.canRead = normalizationRead
		store.canWrite = func(key string) bool {
			return key == runKey(manifests.NormalizeResultPath(id.Provider, testNorm))
		}
		if r := normalize(t, store, id, reviewAgent); r.Status != manifests.NormalizationRecorded {
			t.Fatalf("Normalize role is missing a dependency: %v (denied reads %v)", r.Err, store.readDenied)
		}
	}
	store.canRead = func(key string) bool {
		return normalizationRead(key) || key == runKey(manifests.ConsolidateResultPath(testNorm)) || strings.HasPrefix(key, runKey("normalize/"))
	}
	store.canWrite = func(key string) bool { return key == runKey(manifests.ConsolidateResultPath(testNorm)) }
	if result := group(t, store, ids, reviewAgent); result.Err != nil || result.Review == nil {
		t.Fatalf("Consolidate role is missing a dependency: %v (denied reads %v)", result.Err, store.readDenied)
	}
	if len(store.readDenied) != 0 {
		t.Fatalf("stages read undeclared objects: %v", store.readDenied)
	}
	// Consolidation cannot publish without reading normalization results.
	fresh := newMemStore()
	ids = seedRun(t, fresh, nativeFixture{reviewer.Codex, codexReview})
	normalize(t, fresh, ids[0], reviewAgent)
	fresh.canRead = func(key string) bool { return !strings.HasPrefix(key, runKey("normalize/")) }
	result := group(t, fresh, ids, reviewAgent)
	if result.Review != nil || result.Err == nil {
		t.Fatal("Consolidate published without verifying the Normalize")
	}
}

var _ artifacts.Store = (*memStore)(nil)

// Provider-keyed runs record provider attempts without a reviewer ID, while
// the workflow names the branch by its provider (item-selector fallback). The
// committed normalization must carry the provider manifest's canonical identity
// so literal downstream linkage (LoadNormalization, consolidation, Publish task) holds.
func TestProviderNameAliasCommitsCanonicalReviewerIdentity(t *testing.T) {
	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview}, nativeFixture{reviewer.Claude, claudeProse})
	aliased := make([]ProviderAttemptIdentity, len(ids))
	for i, id := range ids {
		aliased[i] = id
		aliased[i].ReviewerID = id.Provider
	}
	var committed []NormalizationResult
	for _, id := range aliased {
		r := normalize(t, store, id, reviewAgent)
		if r.Status != manifests.NormalizationRecorded || r.Identity.ReviewerID != "" || r.Manifest.ReviewerID != "" {
			t.Fatalf("alias request was not canonicalized: status=%s identity=%+v manifest reviewer=%q err=%v", r.Status, r.Identity, r.Manifest.ReviewerID, r.Err)
		}
		committed = append(committed, r)
	}
	run, err := LoadRunManifest(context.Background(), store, testBucket, testRun)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadProviderAttempts(context.Background(), store, testBucket, testRun, ids)
	if err != nil {
		t.Fatal(err)
	}
	for i, provider := range loaded {
		got, err := LoadNormalization(context.Background(), store, testBucket, run, provider, testNorm)
		if err != nil {
			t.Fatalf("canonical Normalize did not load: %v", err)
		}
		// The Publish task's literal rule: normalization reviewer ID equals the provider attempt's.
		if got.Manifest.ReviewerID != provider.Manifest.ReviewerID || got.ManifestSHA256 != committed[i].ManifestSHA256 {
			t.Fatalf("Normalize identity %q differs from provider %q", got.Manifest.ReviewerID, provider.Manifest.ReviewerID)
		}
	}
	for _, request := range [][]ProviderAttemptIdentity{ids, aliased} {
		fresh := newMemStore()
		for k, v := range store.objects {
			fresh.objects[k] = v
		}
		result := group(t, fresh, request, reviewAgent)
		m := loadConsolidation(t, fresh, result)
		if m.Outcome != "success" || result.Review == nil {
			t.Fatalf("Consolidate of canonical Normalize results failed: %v", result.Err)
		}
		for i, p := range m.Input.Providers {
			if p.ReviewerID != "" || p.Normalization == nil || p.Normalization.Path != committed[i].ManifestPath || p.Normalization.SHA256 != committed[i].ManifestSHA256 {
				t.Fatalf("Consolidate linkage is not canonical: %+v", p)
			}
		}
	}

	// A bound manifest that kept the alias is rejected, not silently accepted.
	m := committed[0].Manifest
	m.ReviewerID = reviewer.Codex
	raw, _ := json.Marshal(m)
	store.objects[store.key(committed[0].ManifestPath)] = raw
	if _, err := LoadNormalization(context.Background(), store, testBucket, run, loaded[0], testNorm); err == nil {
		t.Fatal("non-canonical bound Normalize identity accepted")
	}
	// Cross-instance requests remain rejected.
	cross := ids[0]
	cross.ReviewerID = reviewer.Claude
	if r := normalize(t, newMemStoreFrom(store), cross, reviewAgent); r.Status == manifests.NormalizationRecorded {
		t.Fatal("Normalize accepted another reviewer's identity")
	}
}

func newMemStoreFrom(src *memStore) *memStore {
	dst := newMemStore()
	for k, v := range src.objects {
		if !strings.Contains(k, "/normalize/") {
			dst.objects[k] = v
		}
	}
	return dst
}

func TestLoadNormalizationBindsRetainedDocumentToInstructionVersion(t *testing.T) {
	base := newMemStore()
	ids := seedRun(t, base, nativeFixture{reviewer.Codex, codexReview})
	committed := normalize(t, base, ids[0], reviewAgent)
	if committed.Status != manifests.NormalizationRecorded {
		t.Fatalf("fixture Normalize: %v", committed.Err)
	}
	run, err := LoadRunManifest(context.Background(), base, testBucket, testRun)
	if err != nil {
		t.Fatal(err)
	}
	providers, err := LoadProviderAttempts(context.Background(), base, testBucket, testRun, ids)
	if err != nil {
		t.Fatal(err)
	}
	result := storedNormalizeResult(t, base, committed.ManifestPath)
	var current findings.FindingDocument
	if err := json.Unmarshal(result.Findings, &current); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, instruction, document string
		valid                       bool
	}{
		{"current v9/v5", findings.NormalizationInstructionVersion, findings.NormalizationSchemaVersion, true},
		{"current instruction with unsupported document schema", findings.NormalizationInstructionVersion, "source-extraction.v4", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemStore()
			for k, v := range base.objects {
				store.objects[k] = v
			}
			commit := result
			m := &commit.Manifest
			instruction := *m.Instruction
			output := *m.NormalizationOutput
			m.Instruction, m.NormalizationOutput = &instruction, &output
			m.Instruction.Version = tc.instruction
			doc := current
			doc.Version = tc.document
			doc.Selections = append([]findings.FindingSelection(nil), current.Selections...)
			if tc.document == "source-extraction.v4" {
				for i := range doc.Selections {
					doc.Selections[i].CodeSources = nil
				}
			}
			raw, _ := json.Marshal(doc)
			commit.Findings = raw
			m.NormalizationOutput.SizeBytes, m.NormalizationOutput.SHA256 = artifacts.HashBytes(raw)
			body, err := manifests.EncodeNormalizeResult(commit)
			if err != nil {
				t.Fatal(err)
			}
			store.put(t, committed.ManifestPath, body)
			loaded, err := LoadNormalization(context.Background(), store, testBucket, run, providers[0], testNorm)
			if tc.valid {
				if err != nil || len(loaded.Findings) != 2 {
					t.Fatalf("verified retained Normalize rejected: %+v %v", loaded, err)
				}
			} else {
				var loadErr *NormalizationLoadError
				if !errors.As(err, &loadErr) || loadErr.Reason != NormalizationInvalid {
					t.Fatalf("mismatched document accepted: %+v %v", loaded, err)
				}
			}
		})
	}
}

func TestLaunchFailureIsIdempotentAcrossProviderNameAlias(t *testing.T) {
	for _, order := range [][]string{{"", reviewer.Codex}, {reviewer.Codex, ""}} {
		t.Run("first="+order[0], func(t *testing.T) {
			store := newMemStore()
			ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview})
			report := func(reviewerID string) NormalizationResult {
				t.Helper()
				r, err := RecordNormalizationLaunchFailure(context.Background(), store, fixedNow, NormalizationLaunchFailure{
					Identity: NormalizationIdentity{RunID: testRun, ReviewerID: reviewerID, Provider: reviewer.Codex, ProviderAttemptID: ids[0].AttemptID, ConsolidationAttemptID: testNorm},
					Bucket:   testBucket, ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:review:run", Error: "States.TaskFailed", Cause: "CannotPullContainerError",
				})
				if err != nil {
					t.Fatal(err)
				}
				if r.Identity.ReviewerID != "" || r.Manifest.ReviewerID != "" {
					t.Fatalf("launch failure recorded non-canonical identity: %+v", r.Identity)
				}
				return r
			}
			first, second := report(order[0]), report(order[1])
			if second.ManifestSHA256 != first.ManifestSHA256 || second.Status != manifests.NormalizationFailed {
				t.Fatalf("repeated report with alias replaced or rejected canonical evidence: %+v", second)
			}
			raw := store.objects[store.key(first.Manifest.LaunchEvidence.Path)]
			if err := manifests.VerifyNormalizationLaunchEvidence(raw, first.Manifest); err != nil {
				t.Fatal(err)
			}
			run, _ := LoadRunManifest(context.Background(), store, testBucket, testRun)
			loaded, _ := LoadProviderAttempts(context.Background(), store, testBucket, testRun, ids)
			_, err := LoadNormalization(context.Background(), store, testBucket, run, loaded[0], testNorm)
			var loadErr *NormalizationLoadError
			if !errors.As(err, &loadErr) || loadErr.Reason != NormalizationNotOK || loadErr.Classification != reviewer.LaunchFailed {
				t.Fatalf("launch failure did not read back as a failed Normalize: %v", err)
			}
		})
	}
}

func TestNormalizationLaunchFailuresKeepBranchIdentity(t *testing.T) {
	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview}, nativeFixture{reviewer.Claude, codexReview})
	record := func(id ProviderAttemptIdentity) NormalizationResult {
		t.Helper()
		r, err := RecordNormalizationLaunchFailure(context.Background(), store, fixedNow, NormalizationLaunchFailure{
			Identity: NormalizationIdentity{RunID: testRun, Provider: id.Provider, ProviderAttemptID: id.AttemptID, ConsolidationAttemptID: testNorm},
			Bucket:   testBucket, ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:review:run", Error: "States.TaskFailed", Cause: "CannotPullContainerError",
		})
		if err != nil || !NormalizationCommitted(r) {
			t.Fatalf("%s launch failure was not recorded: %+v %v", id.Provider, r, err)
		}
		return r
	}
	codex := record(ids[0])
	claude := record(ids[1])
	if codex.ManifestPath == claude.ManifestPath || codex.Manifest.LaunchEvidence.Path == claude.Manifest.LaunchEvidence.Path {
		t.Fatal("independent branches shared Normalize artifacts")
	}
	if again := record(ids[0]); again.ManifestSHA256 != codex.ManifestSHA256 {
		t.Fatal("same-identity retry changed the committed result")
	}
	committed := string(store.objects[store.key(codex.ManifestPath)])
	conflicting := NormalizationLaunchFailure{
		Identity: NormalizationIdentity{RunID: testRun, Provider: ids[0].Provider, ProviderAttemptID: "otherattempt0001", ConsolidationAttemptID: testNorm},
		Bucket:   testBucket, ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:review:run", Error: "States.TaskFailed",
	}
	_, err := RecordNormalizationLaunchFailure(context.Background(), store, fixedNow, conflicting)
	if reviewer.Classify(err) != reviewer.InvalidOutput {
		t.Fatalf("conflicting attempt was accepted: %v", err)
	}
	if raw := store.objects[store.key(codex.ManifestPath)]; string(raw) != committed {
		t.Fatal("conflict changed the committed branch")
	}
}

// A missing provider manifest or native source is named in the committed
// failed normalization, distinct from a denied or unreadable one.
func TestNormalizationNamesMissingProviderInputs(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		remove     func(*memStore, ProviderAttemptIdentity) string
		deny       bool
	}{
		{name: "provider manifest", want: "a reviewer's saved result is missing", remove: func(s *memStore, id ProviderAttemptIdentity) string {
			return s.key(manifests.ReviewResultPath(id.Provider, id.Provider, id.AttemptID))
		}},
		{name: "denied native source", want: "MAR could not verify this reviewer's saved review", deny: true, remove: func(s *memStore, id ProviderAttemptIdentity) string {
			return s.key(manifests.ReviewResultPath(id.Provider, id.Provider, id.AttemptID))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemStore()
			ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview})
			key := tc.remove(store, ids[0])
			if tc.deny {
				store.canRead = func(k string) bool { return k != key }
			} else {
				delete(store.objects, key)
			}
			r := normalize(t, store, ids[0], reviewAgent)
			if r.Status != manifests.NormalizationFailed || !NormalizationCommitted(r) || reviewer.Classify(r.Err) != ClassificationArtifactTransfer {
				t.Fatalf("status=%s err=%v", r.Status, r.Err)
			}
			if !strings.HasSuffix(r.Manifest.Failure, ": "+tc.want) {
				t.Fatalf("failure=%q want %q", r.Manifest.Failure, tc.want)
			}
		})
	}
}

// The stage boundary must deliver the frozen tuple for each operation, even
// when the raw reviewer, Normalize agent and Consolidate agent are different providers.
type selectedStageAgent struct {
	capture *reviewer.StepCapture
	t       *testing.T
	want    map[findings.Operation]reviewsettings.AgentSelection
	calls   map[findings.Operation]int
}

func (a selectedStageAgent) Run(ctx context.Context, req findings.Request) error {
	a.t.Helper()
	want := a.want[req.Operation]
	if req.Agent != want.Agent || req.Model != want.Model || req.Reasoning != want.Reasoning {
		a.t.Fatalf("%s got %s/%s/%s; want %+v", req.Operation, req.Agent, req.Model, req.Reasoning, want)
	}
	a.calls[req.Operation]++
	fixture := reviewAgent
	if req.Operation == findings.OpNormalize {
		fixture.evidence = manifests.NormalizeResultPath(reviewer.Grok, testNorm)
	}
	fixture.evidence = ""
	fixture.capture = a.capture
	return fixture.Run(ctx, req)
}
func TestIndependentStageSelectionsReachNativeBoundaryAndRetainedHistory(t *testing.T) {
	store := newMemStore()
	settings := reviewsettings.Defaults()
	n := reviewsettings.AgentSelection{Agent: "claude", Selection: reviewsettings.Selection{Model: "haiku", Reasoning: "medium"}}
	c := reviewsettings.AgentSelection{Agent: "codex", Selection: reviewsettings.Selection{Model: "luna", Reasoning: "high"}}
	settings.Normalize, settings.Consolidate = &n, &c
	ids := seedRunWithSettings(t, store, &reviewsettings.Snapshot{Revision: 1, RepositoryID: 1, Settings: settings}, nativeFixture{reviewer.Grok, codexReview})
	a := selectedStageAgent{t: t, want: map[findings.Operation]reviewsettings.AgentSelection{findings.OpNormalize: n, findings.OpConsolidate: c}, calls: map[findings.Operation]int{}}
	work, err := PrepareNormalization(context.Background(), store, testBucket, NormalizationIdentity{RunID: testRun, Provider: ids[0].Provider, ProviderAttemptID: ids[0].AttemptID, ConsolidationAttemptID: testNorm})
	if err != nil {
		t.Fatal(err)
	}
	a.capture = fixtureFindingsCapture(manifests.NormalizeResultPath(work.Identity.ReviewerKey(), testNorm))
	piped, runErr := findings.RunNormalize(context.Background(), a, findings.PipelineWork{Agent: work.Agent, Model: work.Model, Reasoning: work.Reasoning, WorkDir: t.TempDir()}, work.Source)
	ext := CommitNormalization(context.Background(), NormalizationCommit{Store: store, Now: fixedNow, Work: work, Started: fixedNow(), Result: piped, Capture: a.capture.Finish(runErr), RunErr: runErr})
	if ext.Status != manifests.NormalizationRecorded || ext.Manifest.Agent != n.Agent || ext.Manifest.Model != n.Model || ext.Manifest.Reasoning != n.Reasoning || ext.Manifest.Provider != reviewer.Grok {
		t.Fatalf("Normalize history: %+v %v", ext.Manifest, ext.Err)
	}
	root, _ := filepath.Abs(filepath.Join("..", "..", "schemas"))
	schemas, err := findings.LoadOperationSchemas(root)
	if err != nil {
		t.Fatal(err)
	}
	req := ConsolidateRequest{Store: store, Now: fixedNow, Bucket: testBucket, RunID: testRun, ConsolidationAttemptID: testNorm, Providers: ids, Schemas: schemas, FindingsAgent: a, WorkDir: t.TempDir(), Agent: c.Agent}
	wrong := req
	wrong.Agent, wrong.ConsolidationAttemptID = "muse", "norm000000000002"
	rejected := ExecuteConsolidate(context.Background(), wrong)
	if rejected.Manifest.Outcome != "failed" || rejected.Manifest.Classification != string(reviewer.InvalidRequest) || a.calls[findings.OpConsolidate] != 0 {
		t.Fatalf("routing mismatch reached native work: %+v %v", rejected.Manifest, rejected.Err)
	}
	a.capture = fixtureFindingsCapture(manifests.ConsolidateResultPath(testNorm))
	req.FindingsAgent, req.Capture = a, a.capture
	grouped := ExecuteConsolidate(context.Background(), req)
	m := loadConsolidation(t, store, grouped)
	if m.Outcome != "success" || m.Agent != c.Agent || m.Model != c.Model || m.Reasoning != c.Reasoning || a.calls[findings.OpNormalize] != 1 || a.calls[findings.OpConsolidate] != 1 {
		t.Fatalf("Consolidate history: %+v calls=%v error=%v", m, a.calls, grouped.Err)
	}
}

type launchResultRaceStore struct {
	*memStore
	resultKey string
	beforePut func()
}

func (s launchResultRaceStore) PutImmutable(ctx context.Context, bucket, key string, r io.Reader, size int64, sum, contentType string) error {
	if key == s.resultKey {
		s.beforePut()
	}
	return s.memStore.PutImmutable(ctx, bucket, key, r, size, sum, contentType)
}

type launchManifestStore struct {
	*memStore
	prefixReads int
}

func (s *launchManifestStore) ReadObjectPrefix(_ context.Context, _, key string, _ int64, parse func(io.Reader) error) (int64, string, error) {
	raw, err := s.get(key)
	if err != nil {
		return 0, "", err
	}
	s.prefixReads++
	end := bytes.Index(raw, []byte{0, 0, 255, 255}) + 4
	if end <= 4 {
		return 0, "", errors.New("fixture has no manifest boundary")
	}
	size, sum := artifacts.HashBytes(raw)
	return size, sum, parse(bytes.NewReader(raw[:end]))
}

func TestLaunchFailureRetryReusesImmutableEvidence(t *testing.T) {
	for _, mismatch := range []bool{false, true} {
		t.Run(fmt.Sprintf("mismatched identity=%t", mismatch), func(t *testing.T) {
			store := newMemStore()
			ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview})
			id := NormalizationIdentity{RunID: testRun, Provider: reviewer.Codex, ProviderAttemptID: ids[0].AttemptID, ConsolidationAttemptID: testNorm}
			f := NormalizationLaunchFailure{Identity: id, Bucket: testBucket, Error: "States.Timeout", ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:review:run"}
			resultKey := store.key(manifests.NormalizeResultPath(id.ReviewerKey(), testNorm))
			evidenceKey := store.key(manifests.NormalizePrefix(id.ReviewerKey(), testNorm) + "/launch-evidence")
			store.canWrite = func(key string) bool { return key != resultKey }
			if result, err := RecordNormalizationLaunchFailure(t.Context(), store, fixedNow, f); err == nil || NormalizationCommitted(result) {
				t.Fatalf("first write should fail after retaining evidence: %v", err)
			}
			retained, err := store.get(evidenceKey)
			if err != nil {
				t.Fatal(err)
			}
			if mismatch {
				retained = bytes.Replace(retained, []byte(id.ProviderAttemptID), []byte("otherattempt0001"), 1)
				store.objects[evidenceKey] = retained
			}
			store.canWrite = nil
			f.Error = "States.TaskFailed"
			got, err := RecordNormalizationLaunchFailure(t.Context(), store, func() time.Time { return fixedNow().Add(time.Hour) }, f)
			if mismatch {
				if reviewer.Classify(err) != reviewer.InvalidOutput || NormalizationCommitted(got) {
					t.Fatalf("mismatched evidence was linked: %+v, %v", got.Manifest, err)
				}
				return
			}
			if err != nil || !NormalizationCommitted(got) || got.Manifest.Classification != string(reviewer.TimedOut) ||
				got.Manifest.StartedAt != fixedNow().Format(time.RFC3339) {
				t.Fatalf("retry did not use the first evidence: %+v, %v", got.Manifest, err)
			}
			size, sum := artifacts.HashBytes(retained)
			if pin := got.Manifest.LaunchEvidence; pin == nil || pin.SizeBytes != size || pin.SHA256 != sum ||
				!bytes.Equal(retained, store.objects[evidenceKey]) {
				t.Fatalf("retry changed the retained evidence: %+v", got.Manifest.LaunchEvidence)
			}
		})
	}
}

func TestLaunchFailureReturnsWorkerCommitOnPutConflict(t *testing.T) {
	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview})
	id := NormalizationIdentity{RunID: testRun, Provider: reviewer.Codex, ProviderAttemptID: ids[0].AttemptID, ConsolidationAttemptID: testNorm}
	worker := normalize(t, store, ids[0], reviewAgent)
	resultKey := store.key(manifests.NormalizeResultPath(id.ReviewerKey(), testNorm))
	winner := store.objects[resultKey]
	delete(store.objects, resultKey)
	racing := launchResultRaceStore{memStore: store, resultKey: resultKey, beforePut: func() {
		store.objects[resultKey] = winner
	}}
	f := NormalizationLaunchFailure{Identity: id, Bucket: testBucket, Error: "States.TaskFailed", ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:review:run"}
	got, err := RecordNormalizationLaunchFailure(t.Context(), racing, fixedNow, f)
	if err != nil || got.Status != manifests.NormalizationRecorded || !NormalizationCommitted(got) || got.ManifestSHA256 != worker.ManifestSHA256 {
		t.Fatalf("worker result did not win: %+v, %v", got.Manifest, err)
	}
}

func TestLaunchFailureChecksOnlyExistingManifest(t *testing.T) {
	store := &launchManifestStore{memStore: newMemStore()}
	ids := seedRun(t, store.memStore, nativeFixture{reviewer.Codex, codexReview})
	id := NormalizationIdentity{RunID: testRun, Provider: reviewer.Codex, ProviderAttemptID: ids[0].AttemptID, ConsolidationAttemptID: testNorm}
	worker := normalize(t, store.memStore, ids[0], reviewAgent)
	f := NormalizationLaunchFailure{Identity: id, Bucket: testBucket, Error: "States.TaskFailed", ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:review:run"}
	key := store.key(worker.ManifestPath)
	// The status writer can recognize the commit even without its gzip trailer.
	raw := store.objects[key]
	store.objects[key] = raw[:len(raw)-8]
	got, err := RecordNormalizationLaunchFailure(t.Context(), store, fixedNow, f)
	if err != nil || got.Status != manifests.NormalizationRecorded || store.prefixReads != 1 {
		t.Fatalf("existing result status=%q prefix reads=%d error=%v", got.Status, store.prefixReads, err)
	}
}

const fixtureCredential = "synthetic-test-password"

func credentialSourceVariants() []struct{ name, source, safe string } {
	escaped := `"url": "postgres:\/\/admin:` + fixtureCredential + `@db"`
	return []struct{ name, source, safe string }{
		{"escaped", "Finding.\n\n" + escaped, "Finding.\n\n" + strings.Repeat("x", len(escaped))},
		{"credential first", escaped + "\n\nFinding.", strings.Repeat("x", len(escaped)) + "\n\nFinding."},
	}
}

func captureCredentialTestLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prior) })
	return &logs
}

func assertCredentialNotRetained(t *testing.T, logs *bytes.Buffer, store *memStore, sourceKey string) {
	t.Helper()
	if strings.Contains(logs.String(), fixtureCredential) {
		t.Error("credential found in stage logs")
	}
	// The deliberately seeded Review is the input under test.
	for key, raw := range store.objects {
		if key == sourceKey {
			continue
		}
		if bytes.HasPrefix(raw, []byte{0x1f, 0x8b}) {
			z, err := gzip.NewReader(bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			raw, err = io.ReadAll(z)
			if err := errors.Join(err, z.Close()); err != nil {
				t.Fatal(err)
			}
		}
		if bytes.Contains(raw, []byte(fixtureCredential)) {
			t.Errorf("credential found in stored object %s", key)
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) == nil {
			for field, encoded := range fields {
				var member []byte
				if json.Unmarshal(encoded, &member) == nil && bytes.Contains(member, []byte(fixtureCredential)) {
					t.Errorf("credential found in stored object %s member %s", key, field)
				}
			}
		}
	}
}

func TestFindingsStagesRejectReviewResultContainingPlainCredential(t *testing.T) {
	logs := captureCredentialTestLogs(t)
	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, "Finding."})
	id := ids[0]
	key := store.key(manifests.ReviewResultPath(id.Provider, manifests.ReviewerKey(id.Provider, id.ReviewerID), id.AttemptID))
	review, err := manifests.DecodeReviewResult(store.objects[key])
	if err != nil {
		t.Fatal(err)
	}
	review.NativeOutput = []byte("Finding.\n\npostgres://admin:" + fixtureCredential + "@db")
	review.Manifest.NativeOutput.SizeBytes, review.Manifest.NativeOutput.SHA256 = artifacts.HashBytes(review.NativeOutput)
	// Build a stored object with an exact pin to exercise the reader's
	// credential screening. The Review writer refuses these bytes.
	if _, err := manifests.EncodeReviewResult(review); err == nil {
		t.Fatal("Review writer accepted the plain credential")
	}
	var raw bytes.Buffer
	z := gzip.NewWriter(&raw)
	if err := errors.Join(json.NewEncoder(z).Encode(review), z.Close()); err != nil {
		t.Fatal(err)
	}
	store.objects[key] = raw.Bytes()
	model := agent{rejectCall: func() { t.Fatal("model must not be called") }}

	normalized := normalize(t, store, id, model)
	doc := storedNormalizeResult(t, store, normalized.ManifestPath)
	if doc.Manifest.Outcome != "failed" || doc.Manifest.Classification != string(ClassificationArtifactTransfer) ||
		doc.Findings != nil || doc.Capture != nil {
		t.Fatalf("Normalize did not refuse the invalid Review result: %+v", doc.Manifest)
	}
	consolidated := group(t, store, ids, model)
	var rejected *reviewer.Error
	if !errors.As(consolidated.Err, &rejected) || rejected.Classification != ClassificationArtifactTransfer ||
		consolidated.ManifestSHA256 != "" || consolidated.Review != nil {
		t.Fatalf("Consolidate did not refuse the invalid Review result: %v", consolidated.Err)
	}
	assertCredentialNotRetained(t, logs, store, key)
}

func TestNormalizeCommitsHashForWithheldCredentialSource(t *testing.T) {
	for _, variant := range credentialSourceVariants() {
		t.Run(variant.name, func(t *testing.T) {
			body := variant.source

			logs := captureCredentialTestLogs(t)
			store := newMemStore()
			ids := seedRun(t, store, nativeFixture{reviewer.Codex, body})
			result := normalize(t, store, ids[0], agent{rejectCall: func() { t.Fatal("model must not be called") }})
			if !NormalizationCommitted(result) {
				t.Fatalf("manifest=%+v err=%v", result.Manifest, result.Err)
			}
			committed, err := manifests.DecodeNormalizeResult(store.objects[store.key(result.ManifestPath)])
			if err != nil {
				t.Fatal(err)
			}
			manifest := committed.Manifest
			discarded := manifest.DiscardedNormalization
			if manifest.Outcome != "failed" || manifest.Classification != string(reviewer.CredentialDetected) ||
				discarded == nil || discarded.SHA256 != sha([]byte(body)) || discarded.Reason != string(reviewer.CredentialDetected) ||
				len(committed.Findings) != 0 || committed.Capture != nil {
				t.Fatalf("credential source was not withheld: manifest=%+v, findings=%d, capture=%v", manifest, len(committed.Findings), committed.Capture != nil)
			}
			sourceKey := store.key(manifests.ReviewResultPath(ids[0].Provider, manifests.ReviewerKey(ids[0].Provider, ids[0].ReviewerID), ids[0].AttemptID))
			assertCredentialNotRetained(t, logs, store, sourceKey)
		})
	}
}

func TestConsolidateWithholdsCredentialFoundWhenRecheckingSource(t *testing.T) {
	for _, variant := range credentialSourceVariants() {
		t.Run(variant.name, func(t *testing.T) {
			safe, withheld := variant.safe, variant.source
			logs := captureCredentialTestLogs(t)
			store := newMemStore()
			ids := seedRun(t, store, nativeFixture{reviewer.Codex, safe})
			result := normalize(t, store, ids[0], agent{comments: map[string]string{"Finding.": "### Finding\n\nA concern."}})
			norm := storedNormalizeResult(t, store, result.ManifestPath)

			path := manifests.ReviewResultPath(ids[0].Provider, manifests.ReviewerKey(ids[0].Provider, ids[0].ReviewerID), ids[0].AttemptID)
			key := store.key(path)
			review, err := manifests.DecodeReviewResult(store.objects[key])
			if err != nil {
				t.Fatal(err)
			}
			review.NativeOutput = []byte(withheld)
			size, hash := artifacts.HashBytes(review.NativeOutput)
			review.Manifest.NativeOutput = &manifests.RetainedObject{SizeBytes: size, SHA256: hash}
			raw, err := manifests.EncodeReviewResult(review)
			if err != nil {
				t.Fatal(err)
			}
			store.objects[key] = raw
			norm.Manifest.Input.ProviderAttempt.SizeBytes, norm.Manifest.Input.ProviderAttempt.SHA256 = artifacts.HashBytes(raw)
			norm.Manifest.Input.Source.SizeBytes, norm.Manifest.Input.Source.SHA256 = size, hash
			raw, err = manifests.EncodeNormalizeResult(norm)
			if err != nil {
				t.Fatal(err)
			}
			store.objects[store.key(result.ManifestPath)] = raw

			consolidated := group(t, store, ids, agent{rejectCall: func() { t.Fatal("model must not be called") }})
			var rejected *reviewer.Error
			if !errors.As(consolidated.Err, &rejected) || rejected.Classification != reviewer.CredentialDetected ||
				rejected.Phase != "consolidate" || rejected.DiscardedSHA256 != hash {
				t.Fatalf("source recheck did not refuse credential: %v", consolidated.Err)
			}
			commit := storedConsolidateResult(t, store)
			discarded := commit.Manifest.DiscardedConsolidatedOutput
			if discarded == nil || discarded.SHA256 != hash || discarded.Reason != string(reviewer.CredentialDetected) ||
				commit.Output != nil || consolidated.Review != nil {
				t.Fatalf("consolidation did not commit withholding: %+v", commit.Manifest)
			}
			if agent, text := ConsolidateOutcome(commit.Manifest); agent != "" || !strings.Contains(text, "check for an exposed secret") {
				t.Fatalf("credential advice lost: %q: %s", agent, text)
			}
			assertCredentialNotRetained(t, logs, store, key)
		})
	}
}
