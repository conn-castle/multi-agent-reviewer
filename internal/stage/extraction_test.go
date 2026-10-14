package stage

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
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
		return 0, "", errors.New("too large")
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
	diffSize, diffSum := store.put(t, "diff.patch", []byte(testDiff))
	tarSize, tarSum := store.put(t, "checkout.tar.gz", []byte("checkout"))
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
	runSize, runSum := store.put(t, "run-manifest.json", rawRun)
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
			size, sum := store.put(t, manifests.ProviderOutputPath(n.provider, attempt), []byte(n.body))
			m.NativeOutput = &RetainedObject{Path: "native-output", SizeBytes: size, SHA256: sum}
		}
		raw, err := EncodeAttempt(m)
		if err != nil {
			t.Fatal(err)
		}
		store.put(t, manifests.ProviderAttemptPath(n.provider, attempt), raw)
		ids = append(ids, ProviderAttemptIdentity{Provider: n.provider, AttemptID: attempt})
	}
	return ids
}

// agent is the controlled model: it writes extraction documents over the
// exact native bytes and one-finding-per-group selections.
type agent struct {
	comments map[string]string // passage => normalized comment; others are context
	warn     string            // finding ID suffix to flag
	evidence string            // run-relative evidence index; defaults to the extraction prefix
	fail     error
}

func (a agent) Normalize(_ context.Context, req normalize.Request) error {
	if a.fail != nil {
		return a.fail
	}
	input, err := os.ReadFile(req.InputPath)
	if err != nil {
		return err
	}
	var out []byte
	switch req.Operation {
	case normalize.OpExtract:
		out = a.extract(input)
	case normalize.OpGroup:
		out = a.group(input)
	}
	if req.Evidence != nil {
		*req.Evidence = reviewer.EvidenceReference{Path: a.evidence, Gap: "controlled agent has no native process"}
	}
	return os.WriteFile(req.OutputPath, out, 0o600)
}

func (a agent) extract(source []byte) []byte {
	doc := normalize.FindingDocument{Version: normalize.ExtractionSchemaVersion, SourceSHA256: sha(source), Complete: true, Selections: []normalize.FindingSelection{}}
	offset := 0
	for _, passage := range strings.SplitAfter(string(source), "\n\n") {
		trimmed := strings.TrimRight(passage, "\n")
		start, end := offset, offset+len(trimmed)
		offset += len(passage)
		if strings.TrimSpace(trimmed) == "" {
			continue
		}
		doc.NextID++
		entry := normalize.FindingSelection{ID: "entry-" + strconv.Itoa(doc.NextID), Start: start, End: end}
		if comment, ok := a.comments[trimmed]; ok {
			entry.Kind, entry.Comment = "finding", comment
			if trimmed == "An empty list causes a panic in F." {
				at := strings.Index(trimmed, "F.")
				entry.CodeSources = []normalize.CodeSource{{Start: start + at, End: start + at + 1}}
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
	out := normalize.Grouping{Groups: []normalize.FindingGroup{}, Warnings: []normalize.FidelityWarning{}}
	for _, f := range in.Findings {
		out.Groups = append(out.Groups, normalize.FindingGroup{Members: []string{f.ID}, Representative: f.ID, Rationale: "distinct concern"})
		if a.warn != "" && strings.HasSuffix(f.ID, a.warn) {
			out.Warnings = append(out.Warnings, normalize.FidelityWarning{FindingID: f.ID, Reason: "comment drops the stated condition"})
		}
	}
	raw, _ := json.Marshal(out)
	return raw
}

func sha(b []byte) string { _, sum := artifacts.HashBytes(b); return sum }

var fixedNow = func() time.Time { return time.Date(2026, 9, 22, 12, 5, 0, 0, time.UTC) }

// extract runs the branch exactly as a stage host does: prepare, extract in
// a private work directory, commit.
func extract(t *testing.T, store artifacts.Store, id ProviderAttemptIdentity, a agent) ExtractionResult {
	t.Helper()
	identity := ExtractionIdentity{RunID: testRun, ReviewerID: id.ReviewerID, Provider: id.Provider, ProviderAttemptID: id.AttemptID, NormalizationAttemptID: testNorm}
	if a.evidence == "" {
		a.evidence = identity.path("evidence/call-01/index.json")
	}
	started := fixedNow()
	work, err := PrepareExtraction(context.Background(), store, testBucket, identity)
	var piped normalize.PipelineResult
	if err == nil {
		piped, err = normalize.RunExtraction(context.Background(), a, normalize.PipelineWork{Agent: work.Agent, Model: work.Model, Reasoning: work.Reasoning, WorkDir: t.TempDir()}, work.Source)
	}
	return CommitExtraction(context.Background(), ExtractionCommit{Store: store, Now: fixedNow, Work: work, Started: started, Result: piped, RunErr: err})
}

func group(t *testing.T, store artifacts.Store, ids []ProviderAttemptIdentity, a agent) NormalizationResult {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", "schemas"))
	if err != nil {
		t.Fatal(err)
	}
	schemas, err := normalize.LoadOperationSchemas(root)
	if err != nil {
		t.Fatal(err)
	}
	return ExecuteGrouping(context.Background(), GroupingRequest{
		Store: store, Now: fixedNow, Bucket: testBucket, RunID: testRun, NormalizationAttemptID: testNorm,
		Providers: ids, Schemas: schemas, Normalizer: a, WorkDir: t.TempDir(),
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

func loadNormalization(t *testing.T, store *memStore, result NormalizationResult) manifests.NormalizationAttempt {
	t.Helper()
	if !ManifestCommittedNormalization(result) {
		t.Fatalf("normalization manifest was not committed: %v", result.Err)
	}
	raw := store.objects[store.key(manifests.NormalizationAttemptPath(testNorm))]
	m, err := manifests.DecodeNormalizationAttempt(raw)
	if err != nil {
		t.Fatalf("committed normalization manifest does not decode: %v", err)
	}
	return m
}

func TestIndependentExtractionsFeedOneGroupingPublication(t *testing.T) {
	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview}, nativeFixture{reviewer.Claude, claudeProse})
	a := reviewAgent
	a.warn = "entry-3"

	codex := extract(t, store, ids[0], a)
	if codex.Status != manifests.ExtractionRecorded || codex.Err != nil || len(codex.Findings) != 2 {
		t.Fatalf("codex extraction status=%s findings=%d err=%v", codex.Status, len(codex.Findings), codex.Err)
	}
	// Nonempty prose without a concern is a successful zero-finding review.
	claude := extract(t, store, ids[1], a)
	if claude.Status != manifests.ExtractionRecorded || claude.Err != nil || len(claude.Findings) != 0 {
		t.Fatalf("zero-finding extraction status=%s findings=%d err=%v", claude.Status, len(claude.Findings), claude.Err)
	}
	for _, key := range store.keysUnder("providers/") {
		if strings.Contains(key, "/extraction") {
			t.Fatalf("extraction wrote into the provider prefix: %s", key)
		}
	}
	model, reasoning := SynthesisSelection(prepare.Manifest{})
	for _, r := range []ExtractionResult{codex, claude} {
		m := r.Manifest
		if m.Model != model || m.Reasoning != reasoning {
			t.Fatalf("extraction did not record the frozen synthesis selection: %s/%s", m.Model, m.Reasoning)
		}
		if m.Input == nil || m.Input.Source.Path != manifests.ProviderOutputPath(m.Provider, m.ProviderAttemptID) {
			t.Fatalf("extraction is not linked to its native source: %+v", m.Input)
		}
		if _, err := manifests.DecodeExtractionAttempt(store.objects[store.key(r.ManifestPath)]); err != nil {
			t.Fatalf("stored extraction manifest does not decode: %v", err)
		}
	}

	result := group(t, store, ids, a)
	if result.Err != nil || result.Review == nil {
		t.Fatalf("grouping failed: %v", result.Err)
	}
	m := loadNormalization(t, store, result)
	if m.SchemaVersion != manifests.NormalizationAttemptSchema || m.Outcome != "success" || m.ModelInput != nil || m.DraftOutput != nil {
		t.Fatalf("unexpected manifest: %+v", m)
	}
	for i, p := range m.Input.Providers {
		want := []ExtractionResult{codex, claude}[i]
		if p.Extraction == nil || p.Extraction.Path != want.ManifestPath || p.Extraction.SHA256 != want.ManifestSHA256 {
			t.Fatalf("provider %s is not linked to its committed extraction: %+v", p.Provider, p.Extraction)
		}
	}
	published, _ := json.Marshal(result.Review)
	for _, comment := range reviewAgent.comments {
		if !strings.Contains(string(published), strings.ReplaceAll(comment, "`", "\\u0060")) && !strings.Contains(string(published), jsonString(comment)) {
			t.Fatalf("selected comment was not published unchanged: %q in %s", comment, published)
		}
	}
	// The advisory warning is retained with identities and never blocks.
	warnings, err := manifests.DecodeFidelityWarnings(store.objects[store.key(manifests.NormalizationWarningsPath(testNorm))])
	if err != nil || len(warnings.Warnings) != 1 {
		t.Fatalf("warnings=%+v err=%v", warnings, err)
	}
	w := warnings.Warnings[0]
	if w.FindingID != "codex-entry-3" || !w.Selected || w.GroupRepresentative != w.FindingID || w.Provider != reviewer.Codex || w.Extraction.Path != codex.ManifestPath {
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

func TestGroupingBlocksPublicationWithoutVerifiedExtraction(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(t *testing.T, store *memStore, ids []ProviderAttemptIdentity)
		class  reviewer.Classification
		detail string
	}{
		{"missing manifest", func(t *testing.T, store *memStore, ids []ProviderAttemptIdentity) {}, ClassificationArtifactTransfer, "no committed extraction"},
		{"failed extraction", func(t *testing.T, store *memStore, ids []ProviderAttemptIdentity) {
			if r := extract(t, store, ids[1], agent{fail: &reviewer.Error{Classification: reviewer.TimedOut, Phase: "wait", Message: "extraction deadline exceeded"}}); r.Status != manifests.ExtractionFailed || !ExtractionCommitted(r) {
				t.Fatalf("failed extraction was not durably recorded: %+v", r)
			}
		}, reviewer.TimedOut, "extraction failed (timed_out)"},
		{"corrupt manifest", func(t *testing.T, store *memStore, ids []ProviderAttemptIdentity) {
			r := extract(t, store, ids[1], reviewAgent)
			store.objects[store.key(r.ManifestPath)] = []byte("{not json")
		}, ClassificationArtifactTransfer, "failed verification"},
		{"corrupt extraction document", func(t *testing.T, store *memStore, ids []ProviderAttemptIdentity) {
			r := extract(t, store, ids[1], reviewAgent)
			store.objects[store.key(path.Join(path.Dir(r.ManifestPath), manifests.ExtractionOutputName))] = []byte(`{"version":"tampered"}`)
		}, ClassificationArtifactTransfer, "failed verification"},
		{"manifest linked to another source", func(t *testing.T, store *memStore, ids []ProviderAttemptIdentity) {
			r := extract(t, store, ids[1], reviewAgent)
			m := r.Manifest
			in := *m.Input
			in.Source.SHA256 = strings.Repeat("e", 64)
			m.Input = &in
			raw, _ := json.Marshal(m)
			store.objects[store.key(r.ManifestPath)] = raw
		}, ClassificationArtifactTransfer, "not linked to the run, provider attempt and source"},
		{"manifest from another model", func(t *testing.T, store *memStore, ids []ProviderAttemptIdentity) {
			r := extract(t, store, ids[1], reviewAgent)
			m := r.Manifest
			m.Model = "other-model"
			raw, _ := json.Marshal(m)
			store.objects[store.key(r.ManifestPath)] = raw
		}, ClassificationArtifactTransfer, "model differs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemStore()
			ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview}, nativeFixture{reviewer.Claude, codexReview})
			if r := extract(t, store, ids[0], reviewAgent); r.Status != manifests.ExtractionRecorded {
				t.Fatalf("sibling extraction: %v", r.Err)
			}
			tc.setup(t, store, ids)
			result := group(t, store, ids, reviewAgent)
			m := loadNormalization(t, store, result)
			if m.Outcome != "failed" || m.Classification != string(tc.class) || result.Review != nil {
				t.Fatalf("outcome=%s class=%s review=%v err=%v", m.Outcome, m.Classification, result.Review != nil, result.Err)
			}
			if !strings.Contains(m.Failure, "reviewer claude") || !strings.Contains(m.Failure, tc.detail) {
				t.Fatalf("failure does not explain the missing extraction: %q", m.Failure)
			}
			if len(store.keysUnder(path.Join("normalization", testNorm, normalize.OutputFileName))) != 0 {
				t.Fatal("a review was published despite a missing extraction")
			}
			if m.Input.Providers[0].Extraction == nil || m.Input.Providers[1].Extraction != nil {
				t.Fatalf("failed grouping must link exactly the verified extractions: %+v", m.Input.Providers)
			}
		})
	}
}

// PR 31 run 944ab1533cf68c80 had five failed extractions, but the aggregate
// named only the first and last: nested errors.Join values hid the rest.
func TestGroupingNamesEveryFailedExtraction(t *testing.T) {
	store := newMemStore()
	natives := []nativeFixture{{reviewer.Codex, codexReview}, {reviewer.Claude, codexReview}, {reviewer.Grok, codexReview}, {reviewer.Antigravity, codexReview}}
	ids := seedRun(t, store, natives...)
	limited := agent{fail: &reviewer.Error{Provider: "normalizer", Classification: reviewer.UsageLimit, Phase: "dispatch", Message: "Codex subscription usage limit was reached"}}
	for _, id := range ids {
		if r := extract(t, store, id, limited); r.Status != manifests.ExtractionFailed || !ExtractionCommitted(r) {
			t.Fatalf("failed extraction was not durably recorded: %+v", r)
		}
	}
	m := loadNormalization(t, store, group(t, store, ids, reviewAgent))
	if m.Outcome != "failed" || m.Classification != string(reviewer.UsageLimit) {
		t.Fatalf("outcome=%s class=%s", m.Outcome, m.Classification)
	}
	for _, n := range natives {
		if !strings.Contains(m.Failure, "reviewer "+n.provider+" extraction failed (usage_limit)") {
			t.Fatalf("aggregate failure omits %s: %q", n.provider, m.Failure)
		}
	}
}

func TestInvalidNativeSourceIsNotAZeroFindingReview(t *testing.T) {
	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview})
	delete(store.objects, store.key(manifests.ProviderOutputPath(reviewer.Codex, ids[0].AttemptID)))
	r := extract(t, store, ids[0], reviewAgent)
	if r.Status != manifests.ExtractionFailed || !ExtractionCommitted(r) || reviewer.Classify(r.Err) != ClassificationArtifactTransfer || r.Manifest.Input != nil || r.Findings != nil {
		t.Fatalf("missing native source did not fail explicitly: status=%s err=%v manifest=%+v", r.Status, r.Err, r.Manifest)
	}
	if _, err := manifests.DecodeExtractionAttempt(store.objects[store.key(r.ManifestPath)]); err != nil {
		t.Fatalf("failure manifest is not durable evidence: %v", err)
	}
}

func TestNativeFailureSkipsExtractionWithoutBlockingSiblings(t *testing.T) {
	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview}, nativeFixture{reviewer.Claude, ""})
	if r := extract(t, store, ids[0], reviewAgent); r.Status != manifests.ExtractionRecorded {
		t.Fatal(r.Err)
	}
	result := group(t, store, ids, reviewAgent)
	m := loadNormalization(t, store, result)
	if m.Outcome != "success" || m.Input.Providers[1].Extraction != nil || result.Review == nil {
		t.Fatalf("native failure changed sibling publication: %+v err=%v", m, result.Err)
	}

	all := newMemStore()
	failedIDs := seedRun(t, all, nativeFixture{reviewer.Codex, ""}, nativeFixture{reviewer.Claude, ""})
	skipped := group(t, all, failedIDs, reviewAgent)
	if !skipped.Skipped || ManifestCommittedNormalization(skipped) {
		t.Fatalf("all-native-failure policy changed: %+v", skipped)
	}
	// A request to extract a failed native review records an explicit failure.
	r := extract(t, all, failedIDs[0], reviewAgent)
	if r.Status != manifests.ExtractionFailed || reviewer.Classify(r.Err) != reviewer.InvalidRequest {
		t.Fatalf("extraction of failed native review: %+v", r)
	}
}

func TestExtractionLaunchFailureRetainsOrchestrationEvidence(t *testing.T) {
	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview})
	id := ExtractionIdentity{RunID: testRun, Provider: reviewer.Codex, ProviderAttemptID: ids[0].AttemptID, NormalizationAttemptID: testNorm}
	failure := ExtractionLaunchFailure{
		Identity: id, Bucket: testBucket, Error: "States.TaskFailed",
		ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:review:run",
		TaskARN:      "arn:aws:ecs:us-east-1:123456789012:task/cluster/abc",
		Cause:        `{"StopCode":"TaskFailedToStart","StoppedReason":"CannotPullContainerError"}`,
	}
	r, err := RecordExtractionLaunchFailure(context.Background(), store, fixedNow, failure)
	if err != nil || r.Status != manifests.ExtractionFailed || !ExtractionCommitted(r) || reviewer.Classify(r.Err) != reviewer.LaunchFailed {
		t.Fatalf("launch failure not recorded: %+v err=%v", r, err)
	}
	if r.Manifest.RecordedBy != "orchestration" || r.Manifest.Input == nil || r.Manifest.Model == "" {
		t.Fatalf("launch failure lacks orchestration identity: %+v", r.Manifest)
	}
	raw := store.objects[store.key(r.Manifest.LaunchEvidence.Path)]
	if err := manifests.VerifyExtractionLaunchEvidence(raw, r.Manifest); err != nil {
		t.Fatal(err)
	}
	var evidence manifests.ExtractionLaunchEvidence
	_ = json.Unmarshal(raw, &evidence)
	if evidence.TaskARN != failure.TaskARN || evidence.Cause != failure.Cause || evidence.CauseWithheld {
		t.Fatalf("launch cause was not retained: %+v", evidence)
	}
	again, err := RecordExtractionLaunchFailure(context.Background(), store, fixedNow, failure)
	if err != nil || again.ManifestSHA256 != r.ManifestSHA256 {
		t.Fatalf("repeated report replaced canonical evidence: %v", err)
	}
	result := group(t, store, ids, reviewAgent)
	m := loadNormalization(t, store, result)
	if m.Outcome != "failed" || m.Classification != string(reviewer.LaunchFailed) {
		t.Fatalf("launch failure did not block publication: %s/%s", m.Outcome, m.Classification)
	}

	// Unsafe causes are withheld explicitly rather than retained or dropped silently.
	other := newMemStore()
	otherIDs := seedRun(t, other, nativeFixture{reviewer.Codex, codexReview})
	unsafe := failure
	unsafe.Identity.ProviderAttemptID = otherIDs[0].AttemptID
	unsafe.Cause = "token=" + "ghp_" + strings.Repeat("A", 36)
	r, err = RecordExtractionLaunchFailure(context.Background(), other, fixedNow, unsafe)
	if err != nil {
		t.Fatal(err)
	}
	var withheld manifests.ExtractionLaunchEvidence
	_ = json.Unmarshal(other.objects[other.key(r.Manifest.LaunchEvidence.Path)], &withheld)
	if !withheld.CauseWithheld || withheld.Cause != "" {
		t.Fatalf("unsafe cause retained: %+v", withheld)
	}
}

func TestExtractionOrchestrationTimeoutRetainsItsClassification(t *testing.T) {
	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview})
	failure := ExtractionLaunchFailure{
		Identity: ExtractionIdentity{RunID: testRun, Provider: reviewer.Codex, ProviderAttemptID: ids[0].AttemptID, NormalizationAttemptID: testNorm},
		Bucket:   testBucket, Error: "States.Timeout", Cause: "Task exceeded its orchestration deadline",
		ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:review:run",
	}
	result, err := RecordExtractionLaunchFailure(context.Background(), store, fixedNow, failure)
	if err != nil || !ExtractionCommitted(result) || reviewer.Classify(result.Err) != reviewer.TimedOut {
		t.Fatalf("timeout classification lost: %+v / %v", result, err)
	}
	evidence := store.objects[store.key(result.Manifest.LaunchEvidence.Path)]
	if err := manifests.VerifyExtractionLaunchEvidence(evidence, result.Manifest); err != nil {
		t.Fatal(err)
	}
	aggregate := loadNormalization(t, store, group(t, store, ids, reviewAgent))
	if aggregate.Outcome != "failed" || aggregate.Classification != string(reviewer.TimedOut) {
		t.Fatalf("aggregate lost timeout: %s/%s", aggregate.Outcome, aggregate.Classification)
	}
}

func TestExtractionEvidenceMustStayInExtractionPrefix(t *testing.T) {
	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview})
	a := reviewAgent
	a.evidence = manifests.ProviderAttemptPath(reviewer.Codex, ids[0].AttemptID)
	r := extract(t, store, ids[0], a)
	if r.Status != manifests.ExtractionFailed || reviewer.Classify(r.Err) != ClassificationArtifactTransfer || r.Manifest.ExtractionOutput != nil {
		t.Fatalf("foreign evidence reference accepted: %+v", r)
	}
}

// Role policies mirror the IAM contract in stage-contract.md: extraction
// reads its run snapshot, provider completion and native source and writes
// only its extraction prefix; grouping reads those plus extractions and the
// diff and writes only its normalization prefix.
func TestStageRolesNeedOnlyTheirDeclaredObjects(t *testing.T) {
	runKey := func(rel string) string { return artifacts.RunPrefix(testRun) + "/" + rel }
	providerObject := func(key string) bool {
		ok, _ := path.Match(runKey("providers/*/review/*/manifest.json"), key)
		native, _ := path.Match(runKey("providers/*/review/*/native-output"), key)
		return ok || native
	}
	extractionRead := func(key string) bool { return key == runKey("run-manifest.json") || providerObject(key) }
	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview}, nativeFixture{reviewer.Claude, claudeProse})
	for _, id := range ids {
		store.canRead = extractionRead
		store.canWrite = func(key string) bool {
			return strings.HasPrefix(key, runKey("extraction/"+id.Provider+"/"+testNorm+"/"))
		}
		if r := extract(t, store, id, reviewAgent); r.Status != manifests.ExtractionRecorded {
			t.Fatalf("extraction role is missing a dependency: %v (denied reads %v)", r.Err, store.readDenied)
		}
	}
	store.canRead = func(key string) bool {
		return extractionRead(key) || key == runKey("diff.patch") || strings.HasPrefix(key, runKey("extraction/"))
	}
	store.canWrite = func(key string) bool { return strings.HasPrefix(key, runKey("normalization/"+testNorm+"/")) }
	if result := group(t, store, ids, reviewAgent); result.Err != nil || result.Review == nil {
		t.Fatalf("grouping role is missing a dependency: %v (denied reads %v)", result.Err, store.readDenied)
	}
	if len(store.readDenied) != 0 {
		t.Fatalf("stages read undeclared objects: %v", store.readDenied)
	}
	// Grouping cannot publish without reading extraction results.
	fresh := newMemStore()
	ids = seedRun(t, fresh, nativeFixture{reviewer.Codex, codexReview})
	extract(t, fresh, ids[0], reviewAgent)
	fresh.canRead = func(key string) bool { return !strings.HasPrefix(key, runKey("extraction/")) }
	result := group(t, fresh, ids, reviewAgent)
	if result.Review != nil || result.Err == nil {
		t.Fatal("grouping published without verifying the extraction")
	}
}

var _ artifacts.Store = (*memStore)(nil)

// Provider-keyed runs record provider attempts without a reviewer ID, while
// the workflow names the branch by its provider (item-selector fallback). The
// committed extraction must carry the provider manifest's canonical identity
// so literal downstream linkage (LoadExtraction, grouping, finalizer) holds.
func TestProviderNameAliasCommitsCanonicalReviewerIdentity(t *testing.T) {
	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview}, nativeFixture{reviewer.Claude, claudeProse})
	aliased := make([]ProviderAttemptIdentity, len(ids))
	for i, id := range ids {
		aliased[i] = id
		aliased[i].ReviewerID = id.Provider
	}
	var committed []ExtractionResult
	for _, id := range aliased {
		r := extract(t, store, id, reviewAgent)
		if r.Status != manifests.ExtractionRecorded || r.Identity.ReviewerID != "" || r.Manifest.ReviewerID != "" {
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
		got, err := LoadExtraction(context.Background(), store, testBucket, run, provider, testNorm)
		if err != nil {
			t.Fatalf("canonical extraction did not load: %v", err)
		}
		// The finalizer's literal rule: extraction reviewer ID equals the provider attempt's.
		if got.Manifest.ReviewerID != provider.Manifest.ReviewerID || got.ManifestSHA256 != committed[i].ManifestSHA256 {
			t.Fatalf("extraction identity %q differs from provider %q", got.Manifest.ReviewerID, provider.Manifest.ReviewerID)
		}
	}
	for _, request := range [][]ProviderAttemptIdentity{ids, aliased} {
		fresh := newMemStore()
		for k, v := range store.objects {
			fresh.objects[k] = v
		}
		result := group(t, fresh, request, reviewAgent)
		m := loadNormalization(t, fresh, result)
		if m.Outcome != "success" || result.Review == nil {
			t.Fatalf("grouping of canonical extractions failed: %v", result.Err)
		}
		for i, p := range m.Input.Providers {
			if p.ReviewerID != "" || p.Extraction == nil || p.Extraction.Path != committed[i].ManifestPath || p.Extraction.SHA256 != committed[i].ManifestSHA256 {
				t.Fatalf("grouping linkage is not canonical: %+v", p)
			}
		}
	}

	// A bound manifest that kept the alias is rejected, not silently accepted.
	m := committed[0].Manifest
	m.ReviewerID = reviewer.Codex
	raw, _ := json.Marshal(m)
	store.objects[store.key(committed[0].ManifestPath)] = raw
	if _, err := LoadExtraction(context.Background(), store, testBucket, run, loaded[0], testNorm); err == nil {
		t.Fatal("non-canonical bound extraction identity accepted")
	}
	// Cross-instance requests remain rejected.
	cross := ids[0]
	cross.ReviewerID = reviewer.Claude
	if r := extract(t, newMemStoreFrom(store), cross, reviewAgent); r.Status == manifests.ExtractionRecorded {
		t.Fatal("extraction accepted another reviewer's identity")
	}
}

func newMemStoreFrom(src *memStore) *memStore {
	dst := newMemStore()
	for k, v := range src.objects {
		if !strings.Contains(k, "/extraction/") {
			dst.objects[k] = v
		}
	}
	return dst
}

func TestLoadExtractionBindsRetainedDocumentToInstructionVersion(t *testing.T) {
	base := newMemStore()
	ids := seedRun(t, base, nativeFixture{reviewer.Codex, codexReview})
	committed := extract(t, base, ids[0], reviewAgent)
	if committed.Status != manifests.ExtractionRecorded {
		t.Fatalf("fixture extraction: %v", committed.Err)
	}
	run, err := LoadRunManifest(context.Background(), base, testBucket, testRun)
	if err != nil {
		t.Fatal(err)
	}
	providers, err := LoadProviderAttempts(context.Background(), base, testBucket, testRun, ids)
	if err != nil {
		t.Fatal(err)
	}
	docPath := manifests.ExtractionPath(reviewer.Codex, testNorm, manifests.ExtractionOutputName)
	var current normalize.FindingDocument
	if err := json.Unmarshal(base.objects[base.key(docPath)], &current); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, instruction, document string
		valid                       bool
	}{
		{"retained v6/v4", normalize.LegacyExtractionInstructionVersion, "source-extraction.v4", true},
		{"retained v7/v5", "source-extraction.v7", normalize.ExtractionSchemaVersion, true},
		{"retained v8/v5", normalize.PreviousExtractionInstructionVersion, normalize.ExtractionSchemaVersion, true},
		{"current v9/v5", normalize.ExtractionInstructionVersion, normalize.ExtractionSchemaVersion, true},
		{"current instruction with legacy document", normalize.ExtractionInstructionVersion, "source-extraction.v4", false},
		{"legacy instruction with current document", normalize.LegacyExtractionInstructionVersion, normalize.ExtractionSchemaVersion, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemStore()
			for k, v := range base.objects {
				store.objects[k] = v
			}
			m := committed.Manifest
			instruction := *m.Instruction
			output := *m.ExtractionOutput
			m.Instruction, m.ExtractionOutput = &instruction, &output
			m.Instruction.Version = tc.instruction
			if tc.instruction != normalize.ExtractionInstructionVersion {
				body := []byte("retained extraction " + tc.instruction + " instruction fixture")
				m.Instruction.SizeBytes, m.Instruction.SHA256 = store.put(t, manifests.ExtractionPath(reviewer.Codex, testNorm, manifests.ExtractionInstructionName), body)
			}
			doc := current
			doc.Version = tc.document
			doc.Selections = append([]normalize.FindingSelection(nil), current.Selections...)
			if tc.document == "source-extraction.v4" {
				for i := range doc.Selections {
					doc.Selections[i].CodeSources = nil
				}
			}
			raw, _ := json.Marshal(doc)
			m.ExtractionOutput.SizeBytes, m.ExtractionOutput.SHA256 = store.put(t, docPath, raw)
			manifest, _ := json.Marshal(m)
			store.put(t, committed.ManifestPath, manifest)
			loaded, err := LoadExtraction(context.Background(), store, testBucket, run, providers[0], testNorm)
			if tc.valid {
				if err != nil || len(loaded.Findings) != 2 {
					t.Fatalf("verified retained extraction rejected: %+v %v", loaded, err)
				}
			} else {
				var loadErr *ExtractionLoadError
				if !errors.As(err, &loadErr) || loadErr.Reason != ExtractionInvalid {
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
			report := func(reviewerID string) ExtractionResult {
				t.Helper()
				r, err := RecordExtractionLaunchFailure(context.Background(), store, fixedNow, ExtractionLaunchFailure{
					Identity: ExtractionIdentity{RunID: testRun, ReviewerID: reviewerID, Provider: reviewer.Codex, ProviderAttemptID: ids[0].AttemptID, NormalizationAttemptID: testNorm},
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
			if second.ManifestSHA256 != first.ManifestSHA256 || second.Status != manifests.ExtractionFailed {
				t.Fatalf("repeated report with alias replaced or rejected canonical evidence: %+v", second)
			}
			raw := store.objects[store.key(first.Manifest.LaunchEvidence.Path)]
			if err := manifests.VerifyExtractionLaunchEvidence(raw, first.Manifest); err != nil {
				t.Fatal(err)
			}
			run, _ := LoadRunManifest(context.Background(), store, testBucket, testRun)
			loaded, _ := LoadProviderAttempts(context.Background(), store, testBucket, testRun, ids)
			_, err := LoadExtraction(context.Background(), store, testBucket, run, loaded[0], testNorm)
			var loadErr *ExtractionLoadError
			if !errors.As(err, &loadErr) || loadErr.Reason != ExtractionNotOK || loadErr.Classification != reviewer.LaunchFailed {
				t.Fatalf("launch failure did not read back as a failed extraction: %v", err)
			}
		})
	}
}

func TestExtractionLaunchFailuresKeepBranchIdentity(t *testing.T) {
	store := newMemStore()
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, codexReview}, nativeFixture{reviewer.Claude, codexReview})
	record := func(id ProviderAttemptIdentity) ExtractionResult {
		t.Helper()
		r, err := RecordExtractionLaunchFailure(context.Background(), store, fixedNow, ExtractionLaunchFailure{
			Identity: ExtractionIdentity{RunID: testRun, Provider: id.Provider, ProviderAttemptID: id.AttemptID, NormalizationAttemptID: testNorm},
			Bucket:   testBucket, ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:review:run", Error: "States.TaskFailed", Cause: "CannotPullContainerError",
		})
		if err != nil || !ExtractionCommitted(r) {
			t.Fatalf("%s launch failure was not recorded: %+v %v", id.Provider, r, err)
		}
		return r
	}
	codex := record(ids[0])
	claude := record(ids[1])
	if codex.ManifestPath == claude.ManifestPath || codex.Manifest.LaunchEvidence.Path == claude.Manifest.LaunchEvidence.Path {
		t.Fatal("independent branches shared extraction artifacts")
	}
	if again := record(ids[0]); again.ManifestSHA256 != codex.ManifestSHA256 {
		t.Fatal("same-identity retry changed the committed result")
	}
	committed := string(store.objects[store.key(codex.ManifestPath)])
	conflicting := ExtractionLaunchFailure{
		Identity: ExtractionIdentity{RunID: testRun, Provider: ids[0].Provider, ProviderAttemptID: "otherattempt0001", NormalizationAttemptID: testNorm},
		Bucket:   testBucket, ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:review:run", Error: "States.TaskFailed",
	}
	_, err := RecordExtractionLaunchFailure(context.Background(), store, fixedNow, conflicting)
	if reviewer.Classify(err) != reviewer.InvalidOutput {
		t.Fatalf("conflicting attempt was accepted: %v", err)
	}
	if raw := store.objects[store.key(codex.ManifestPath)]; string(raw) != committed {
		t.Fatal("conflict changed the committed branch")
	}
}

// A missing provider manifest or native source is named in the committed
// failed extraction, distinct from a denied or unreadable one.
func TestExtractionNamesMissingProviderInputs(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		remove     func(*memStore, ProviderAttemptIdentity) string
		deny       bool
	}{
		{name: "provider manifest", want: "provider completion manifest is missing", remove: func(s *memStore, id ProviderAttemptIdentity) string {
			return s.key(manifests.ProviderAttemptPath(id.Provider, id.AttemptID))
		}},
		{name: "native source", want: "native source is missing", remove: func(s *memStore, id ProviderAttemptIdentity) string {
			return s.key(manifests.ProviderOutputPath(id.Provider, id.AttemptID))
		}},
		{name: "denied native source", want: "provider completion or native source could not be verified", deny: true, remove: func(s *memStore, id ProviderAttemptIdentity) string {
			return s.key(manifests.ProviderOutputPath(id.Provider, id.AttemptID))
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
			r := extract(t, store, ids[0], reviewAgent)
			if r.Status != manifests.ExtractionFailed || !ExtractionCommitted(r) || reviewer.Classify(r.Err) != ClassificationArtifactTransfer {
				t.Fatalf("status=%s err=%v", r.Status, r.Err)
			}
			if !strings.HasSuffix(r.Manifest.Failure, ": "+tc.want) {
				t.Fatalf("failure=%q want %q", r.Manifest.Failure, tc.want)
			}
		})
	}
}

// A credential-bearing native source is withheld before any model call and
// the committed manifest keeps credential_detected, identifying the withheld
// source by its hash.
func TestCredentialBearingSourceCommitsCredentialDetected(t *testing.T) {
	store := newMemStore()
	body := "The fixture leaks ghp_" + strings.Repeat("A", 36) + " in its config.\n\nAn empty list causes a panic in F."
	if !reviewer.ContainsCredential([]byte(body)) {
		t.Fatal("test source does not contain a detectable credential")
	}
	ids := seedRun(t, store, nativeFixture{reviewer.Codex, body})
	r := extract(t, store, ids[0], agent{fail: errors.New("model must not be called")})
	if !ExtractionCommitted(r) || r.Manifest.Classification != string(reviewer.CredentialDetected) || r.Manifest.Outcome != "failed" {
		t.Fatalf("manifest=%+v err=%v", r.Manifest, r.Err)
	}
	if d := r.Manifest.DiscardedExtraction; d == nil || d.SHA256 != sha([]byte(body)) || d.Reason != string(reviewer.CredentialDetected) {
		t.Fatalf("discarded extraction=%+v", r.Manifest.DiscardedExtraction)
	}
	if _, err := manifests.DecodeExtractionAttempt(store.objects[store.key(r.ManifestPath)]); err != nil {
		t.Fatalf("committed manifest is invalid: %v", err)
	}
}

// The stage boundary must deliver the frozen tuple for each operation, even
// when the raw reviewer, normalizer and combiner are different providers.
type selectedStageAgent struct {
	t     *testing.T
	want  map[normalize.Operation]reviewsettings.AgentSelection
	calls map[normalize.Operation]int
}

func (a selectedStageAgent) Normalize(ctx context.Context, req normalize.Request) error {
	a.t.Helper()
	want := a.want[req.Operation]
	if req.Agent != want.Agent || req.Model != want.Model || req.Reasoning != want.Reasoning {
		a.t.Fatalf("%s got %s/%s/%s; want %+v", req.Operation, req.Agent, req.Model, req.Reasoning, want)
	}
	a.calls[req.Operation]++
	fixture := reviewAgent
	if req.Operation == normalize.OpExtract {
		fixture.evidence = manifests.ExtractionPath(reviewer.Grok, testNorm, "evidence/call-01/index.json")
	}
	return fixture.Normalize(ctx, req)
}
func TestIndependentStageSelectionsReachNativeBoundaryAndRetainedHistory(t *testing.T) {
	store := newMemStore()
	settings := reviewsettings.Defaults()
	n := reviewsettings.AgentSelection{Agent: "claude", Selection: reviewsettings.Selection{Model: "haiku", Reasoning: "medium"}}
	c := reviewsettings.AgentSelection{Agent: "codex", Selection: reviewsettings.Selection{Model: "luna", Reasoning: "high"}}
	settings.Normalization, settings.Combination = &n, &c
	ids := seedRunWithSettings(t, store, &reviewsettings.Snapshot{Revision: 1, RepositoryID: 1, Settings: settings}, nativeFixture{reviewer.Grok, codexReview})
	a := selectedStageAgent{t: t, want: map[normalize.Operation]reviewsettings.AgentSelection{normalize.OpExtract: n, normalize.OpGroup: c}, calls: map[normalize.Operation]int{}}
	work, err := PrepareExtraction(context.Background(), store, testBucket, ExtractionIdentity{RunID: testRun, Provider: ids[0].Provider, ProviderAttemptID: ids[0].AttemptID, NormalizationAttemptID: testNorm})
	if err != nil {
		t.Fatal(err)
	}
	piped, runErr := normalize.RunExtraction(context.Background(), a, normalize.PipelineWork{Agent: work.Agent, Model: work.Model, Reasoning: work.Reasoning, WorkDir: t.TempDir()}, work.Source)
	ext := CommitExtraction(context.Background(), ExtractionCommit{Store: store, Now: fixedNow, Work: work, Started: fixedNow(), Result: piped, RunErr: runErr})
	if ext.Status != manifests.ExtractionRecorded || ext.Manifest.Agent != n.Agent || ext.Manifest.Model != n.Model || ext.Manifest.Reasoning != n.Reasoning || ext.Manifest.Provider != reviewer.Grok {
		t.Fatalf("extraction history: %+v %v", ext.Manifest, ext.Err)
	}
	root, _ := filepath.Abs(filepath.Join("..", "..", "schemas"))
	schemas, err := normalize.LoadOperationSchemas(root)
	if err != nil {
		t.Fatal(err)
	}
	req := GroupingRequest{Store: store, Now: fixedNow, Bucket: testBucket, RunID: testRun, NormalizationAttemptID: testNorm, Providers: ids, Schemas: schemas, Normalizer: a, WorkDir: t.TempDir(), Agent: c.Agent}
	wrong := req
	wrong.Agent, wrong.NormalizationAttemptID = "muse", "norm000000000002"
	rejected := ExecuteGrouping(context.Background(), wrong)
	if rejected.Manifest.Outcome != "failed" || rejected.Manifest.Classification != string(reviewer.InvalidRequest) || a.calls[normalize.OpGroup] != 0 {
		t.Fatalf("routing mismatch reached native work: %+v %v", rejected.Manifest, rejected.Err)
	}
	grouped := ExecuteGrouping(context.Background(), req)
	m := loadNormalization(t, store, grouped)
	if m.Outcome != "success" || m.Agent != c.Agent || m.Model != c.Model || m.Reasoning != c.Reasoning || a.calls[normalize.OpExtract] != 1 || a.calls[normalize.OpGroup] != 1 {
		t.Fatalf("combination history: %+v calls=%v error=%v", m, a.calls, grouped.Err)
	}
}
