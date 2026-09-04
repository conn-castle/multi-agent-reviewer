package finalize

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestDecodeRequestRejectsBodiesAndUnknownFields(t *testing.T) {
	if _, err := DecodeRequest([]byte(`{"bucket":"mar-dev-bucket","run_id":"abcdefghijklmnop","provider":"codex","run_manifest":{"path":"run-manifest.json","size_bytes":1,"sha256":"` + strings.Repeat("a", 64) + `"},"provider_attempt":{"path":"providers/codex/review/codexattempt0001/manifest.json","size_bytes":1,"sha256":"` + strings.Repeat("b", 64) + `"},"body":"nope"}`)); err == nil {
		t.Fatal("request with a body field was accepted")
	}
}

func TestRenderRejectsMarkerSentinelAndSharesPreviewBody(t *testing.T) {
	review := normalize.Review{OverallMarkdown: "Looks good.\n" + MarkerLine("abcdefghijklmnop", "codex"), Event: normalize.EventApprove}
	if _, err := Render("abcdefghijklmnop", reviewer.Codex, strings.Repeat("b", 40), review); err == nil {
		t.Fatal("sentinel in overall markdown was rendered")
	}
	review.OverallMarkdown = "Looks good."
	rendered, err := Render("abcdefghijklmnop", reviewer.Codex, strings.Repeat("b", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(rendered.Body, "# Codex review\n\nLooks good.\n\n") {
		t.Fatalf("body=%q", rendered.Body)
	}
	if !HasExactMarker(rendered.Body, MarkerLine("abcdefghijklmnop", reviewer.Codex)) {
		t.Fatal("marker was not the exact final line")
	}
	if !publicationReserveOK() {
		t.Fatal("publication reserve is smaller than the rendered heading and marker")
	}
}

func TestHasExactMarkerRejectsSubstring(t *testing.T) {
	marker := MarkerLine("abcdefghijklmnop", "codex")
	if HasExactMarker("prefix "+marker+"\nmore", marker) {
		t.Fatal("substring marker was accepted")
	}
	if !HasExactMarker("# Codex review\n\nLooks good.\n\n"+marker+"\n", marker) {
		t.Fatal("final marker line was rejected")
	}
}

func TestFindMarkerIgnoresOtherAuthorsAndPendingDrafts(t *testing.T) {
	runID := "abcdefghijklmnop"
	marker := MarkerLine(runID, reviewer.Codex)
	body := "# Codex review\n\nLooks good.\n\n" + marker
	commit := strings.Repeat("b", 40)
	pages, err := json.Marshal([]any{
		[]map[string]any{{"id": 1, "body": body, "state": "COMMENTED", "html_url": "https://example.test/1", "commit_id": commit, "submitted_at": "2026-09-04T00:00:00Z", "user": map[string]any{"login": "other"}}},
		[]map[string]any{{"id": 2, "body": body, "state": "PENDING", "html_url": "https://example.test/2", "commit_id": commit, "user": map[string]any{"login": "publisher"}}},
		[]map[string]any{{"id": 3, "body": body, "state": "COMMENTED", "html_url": "https://example.test/3", "commit_id": commit, "submitted_at": "2026-09-04T00:00:00Z", "user": map[string]any{"login": "publisher"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	pub := &GitHubPublisher{Client: githubcli.Client{Run: func(_ context.Context, _ string, args []string, _ githubcli.RunOpts) ([]byte, error) {
		if contains(args, "graphql") {
			return []byte(`{"data":{"viewer":{"login":"publisher"}}}`), nil
		}
		return pages, nil
	}}}
	found, err := pub.FindMarker(context.Background(), "acme", "widget", 3, marker)
	if err != nil {
		t.Fatal(err)
	}
	if found == nil || found.ReviewID != 3 {
		t.Fatalf("found=%+v", found)
	}
}

func TestCreatePostsExactRenderedPayload(t *testing.T) {
	review := normalize.Review{OverallMarkdown: "Looks good.", Event: normalize.EventApprove}
	rendered, err := Render("abcdefghijklmnop", reviewer.Codex, strings.Repeat("b", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(rendered)
	if err != nil {
		t.Fatal(err)
	}
	var got []byte
	pub := &GitHubPublisher{Client: githubcli.Client{Run: func(_ context.Context, _ string, args []string, opts githubcli.RunOpts) ([]byte, error) {
		if contains(args, "graphql") {
			return []byte(`{"data":{"viewer":{"login":"publisher"}}}`), nil
		}
		if !contains(args, "--input") || !contains(args, "POST") {
			t.Fatalf("args=%v", args)
		}
		got = append([]byte(nil), opts.Stdin...)
		return []byte(`{"id":99,"html_url":"https://github.com/acme/widget/pull/3#pullrequestreview-99","commit_id":"` + strings.Repeat("b", 40) + `","user":{"login":"publisher"}}`), nil
	}}}
	created, err := pub.Create(context.Background(), "acme", "widget", 3, rendered)
	if err != nil {
		t.Fatal(err)
	}
	if created.ReviewID != 99 {
		t.Fatalf("id=%d", created.ReviewID)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("payload diverged\n%s\n%s", got, want)
	}
}

func TestFinalizeRecordsFailureWithoutGitHub(t *testing.T) {
	fx := newFixture(t)
	fx.provider.Outcome = "failed"
	fx.provider.Classification = string(reviewer.NativeFailed)
	fx.provider.NativeOutput = nil
	fx.putJSON(manifests.ProviderAttemptPath(reviewer.Codex, fx.providerID), fx.provider)
	req := fx.request(false)
	pub := &FakePublisher{}
	result, err := Run(context.Background(), req, Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: pub})
	if err != nil {
		t.Fatal(err)
	}
	if pub.Creates != 0 || result.Publication != nil || result.Outcome != "failed" {
		t.Fatalf("result=%+v creates=%d", result, pub.Creates)
	}
}

func TestGetBytesRejectsOversizedIdentitiesBeforeDownload(t *testing.T) {
	store := &countingStore{memStore: memStore{objects: map[string][]byte{}}}
	diffIdent := manifests.ObjectIdentity{Path: "diff.patch", SizeBytes: normalize.DiffLimitBytes + 1, SHA256: strings.Repeat("a", 64)}
	if _, err := getBytes(context.Background(), store, "mar-dev-bucket", "abcdefghijklmnop", diffIdent, normalize.DiffLimitBytes); err == nil {
		t.Fatal("oversized diff identity was accepted")
	} else if !strings.Contains(err.Error(), "exceeds the size limit") {
		t.Fatalf("err=%v", err)
	}
	outIdent := manifests.ObjectIdentity{Path: "normalized-output", SizeBytes: normalize.OutputLimitBytes + 1, SHA256: strings.Repeat("b", 64)}
	if _, err := getBytes(context.Background(), store, "mar-dev-bucket", "abcdefghijklmnop", outIdent, normalize.OutputLimitBytes); err == nil {
		t.Fatal("oversized normalized output identity was accepted")
	}
	if store.gets != 0 {
		t.Fatalf("GetVerified called %d times", store.gets)
	}
}

func TestFinalizePublishesOnceAndRetryReusesMarker(t *testing.T) {
	fx := newFixture(t)
	db := NewMemoryDB()
	pub := &FakePublisher{Login: "publisher"}
	deps := Deps{
		Store:     fx.store,
		DB:        db,
		Publisher: pub,
		AfterGitHub: func() error {
			return fail("database", "database transaction could not commit")
		},
	}
	if _, err := Run(context.Background(), fx.request(true), deps); err == nil {
		t.Fatal("expected crash after GitHub create")
	}
	if pub.Creates != 1 || len(db.Providers) != 0 {
		t.Fatalf("creates=%d providers=%d", pub.Creates, len(db.Providers))
	}
	deps.AfterGitHub = nil
	second, err := Run(context.Background(), fx.request(true), deps)
	if err != nil || !second.Reused || second.Created || pub.Creates != 1 {
		t.Fatalf("second=%+v err=%v creates=%d", second, err, pub.Creates)
	}
}

func TestExistingPublicationStillRecordsAttempts(t *testing.T) {
	fx := newFixture(t)
	db := NewMemoryDB()
	id := int64(7)
	db.Providers[providerKey(fx.runID, reviewer.Codex)] = postgresProvider(fx, &id)
	pub := &FakePublisher{Login: "publisher"}
	result, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: db, Publisher: pub})
	if err != nil {
		t.Fatal(err)
	}
	if pub.Creates != 0 || !result.Reused || result.Publication.ReviewID != 7 {
		t.Fatalf("result=%+v creates=%d", result, pub.Creates)
	}
	if _, ok := db.Attempts[fx.runID+"/codex/provider/"+fx.providerID]; !ok {
		t.Fatal("provider attempt was not inserted")
	}
	if _, ok := db.Attempts[fx.runID+"/codex/normalization/"+fx.normID]; !ok {
		t.Fatal("normalization attempt was not inserted")
	}
}

func TestConcurrentSiblingFinalizersShareRunRow(t *testing.T) {
	codex := newFixture(t)
	grok := *codex
	grok.provider.Provider = reviewer.Grok
	grok.provider.ProviderAttemptID = "grokattempt00000"
	grok.norm.Provider = reviewer.Grok
	grok.norm.ProviderAttemptID = "grokattempt00000"
	grok.norm.NormalizationAttemptID = "groknormal000001"
	grok.providerID = "grokattempt00000"
	grok.normID = "groknormal000001"
	grok.putAll()
	db := NewMemoryDB()
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, fx := range []*fixture{codex, &grok} {
		wg.Add(1)
		go func(fx *fixture) {
			defer wg.Done()
			_, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: db, Publisher: &FakePublisher{Login: "publisher"}})
			errs <- err
		}(fx)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(db.Runs) != 1 {
		t.Fatalf("runs=%d", len(db.Runs))
	}
	if len(db.Providers) != 2 {
		t.Fatalf("providers=%d", len(db.Providers))
	}
}

func TestVerifyFailureDoesNotWrite(t *testing.T) {
	fx := newFixture(t)
	fx.store.objects[fx.key("run-manifest.json")] = []byte("{")
	db := NewMemoryDB()
	pub := &FakePublisher{Login: "publisher"}
	if _, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: db, Publisher: pub}); err == nil {
		t.Fatal("invalid run manifest was accepted")
	}
	if pub.Creates != 0 || len(db.Runs) != 0 {
		t.Fatalf("writes occurred creates=%d runs=%d", pub.Creates, len(db.Runs))
	}
}

func TestImpossibleStageCombinationIsRejected(t *testing.T) {
	fx := newFixture(t)
	fx.provider.Outcome = "failed"
	fx.provider.Classification = string(reviewer.NativeFailed)
	fx.provider.NativeOutput = nil
	fx.putJSON(manifests.ProviderAttemptPath(reviewer.Codex, fx.providerID), fx.provider)
	req := fx.request(true)
	if _, err := Run(context.Background(), req, Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: &FakePublisher{Login: "publisher"}}); err == nil {
		t.Fatal("failed provider with normalization was accepted")
	}
}

func TestCreateRejectsDifferentCommit(t *testing.T) {
	review := normalize.Review{OverallMarkdown: "Looks good.", Event: normalize.EventApprove}
	rendered, err := Render("abcdefghijklmnop", reviewer.Codex, strings.Repeat("b", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	pub := &GitHubPublisher{Client: githubcli.Client{Run: func(_ context.Context, _ string, args []string, _ githubcli.RunOpts) ([]byte, error) {
		if contains(args, "graphql") {
			return []byte(`{"data":{"viewer":{"login":"publisher"}}}`), nil
		}
		return []byte(`{"id":99,"html_url":"https://github.com/acme/widget/pull/3#pullrequestreview-99","commit_id":"` + strings.Repeat("c", 40) + `","user":{"login":"publisher"}}`), nil
	}}}
	if _, err := pub.Create(context.Background(), "acme", "widget", 3, rendered); err == nil {
		t.Fatal("create response with a different commit was accepted")
	}
}

func TestFinalizeRejectsCreatedDifferentCommit(t *testing.T) {
	fx := newFixture(t)
	pub := &FakePublisher{Login: "publisher", CreateCommit: strings.Repeat("c", 40)}
	db := NewMemoryDB()
	if _, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: db, Publisher: pub}); err == nil {
		t.Fatal("created review against another commit was recorded")
	}
	if pub.Creates != 1 {
		t.Fatalf("creates=%d", pub.Creates)
	}
	if len(db.Providers) != 0 {
		t.Fatal("mismatched publication was recorded")
	}
}

func TestFinalizeRejectsMarkerOnDifferentCommitWithoutDuplicate(t *testing.T) {
	fx := newFixture(t)
	rendered, err := Render(fx.runID, reviewer.Codex, strings.Repeat("b", 40), normalize.Review{OverallMarkdown: "Looks good.", Event: normalize.EventApprove})
	if err != nil {
		t.Fatal(err)
	}
	pub := &FakePublisher{Login: "publisher"}
	pub.AddReview(rendered.Body, "publisher", "COMMENTED", strings.Repeat("c", 40), 42, false)
	db := NewMemoryDB()
	if _, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: db, Publisher: pub}); err == nil {
		t.Fatal("marker on a different commit was accepted")
	}
	if pub.Creates != 0 {
		t.Fatalf("created a duplicate review: %d", pub.Creates)
	}
	if len(db.Providers) != 0 {
		t.Fatal("mismatched marker was recorded")
	}
}

func TestFinalizeRejectsExistingPublicationOnDifferentCommit(t *testing.T) {
	fx := newFixture(t)
	db := NewMemoryDB()
	id := int64(7)
	row := postgresProvider(fx, &id)
	row.GitHubReviewCommit = strings.Repeat("c", 40)
	db.Providers[providerKey(fx.runID, reviewer.Codex)] = row
	pub := &FakePublisher{Login: "publisher"}
	if _, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: db, Publisher: pub}); err == nil {
		t.Fatal("stored publication against another commit was accepted")
	}
	if pub.Creates != 0 {
		t.Fatalf("creates=%d", pub.Creates)
	}
}

func TestVerifyRejectsCredentialBearingCanonicalOutput(t *testing.T) {
	fx := newFixture(t)
	secret := []byte(`{"overall_markdown":"token sk-ant-api03-` + strings.Repeat("A", 24) + `","event":"APPROVE","inline_comments":[]}` + "\n")
	fx.replaceNormalized(secret)
	if _, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: &FakePublisher{Login: "publisher"}}); err == nil {
		t.Fatal("credential-bearing canonical output was accepted")
	}
}

func TestVerifyRejectsInvalidCrossManifestLinkage(t *testing.T) {
	fx := newFixture(t)
	fx.norm.Input.NativeOutput.SHA256 = strings.Repeat("e", 64)
	fx.putJSON(manifests.NormalizationAttemptPath(reviewer.Codex, fx.normID), fx.norm)
	if _, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: &FakePublisher{Login: "publisher"}}); err == nil {
		t.Fatal("invalid native output linkage was accepted")
	}
}

func TestVerifyRejectsFailedNormalizationWithMismatchedOptionalInput(t *testing.T) {
	fx := newFixture(t)
	fx.norm.Outcome = "failed"
	fx.norm.Classification = string(reviewer.InvalidOutput)
	fx.norm.NormalizedOutput = nil
	fx.norm.AcceptedInlineCount = nil
	fx.norm.RelocatedInlineCount = nil
	fx.norm.Input.NativeOutput.SHA256 = strings.Repeat("e", 64)
	fx.putJSON(manifests.NormalizationAttemptPath(reviewer.Codex, fx.normID), fx.norm)
	if _, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: &FakePublisher{Login: "publisher"}}); err == nil {
		t.Fatal("failed normalization with mismatched input was accepted")
	}
}

func TestVerifyRejectsCanonicalByteMismatch(t *testing.T) {
	fx := newFixture(t)
	compact, err := json.Marshal(normalize.Review{OverallMarkdown: "Looks good.", Event: normalize.EventApprove, InlineComments: []normalize.InlineComment{}})
	if err != nil {
		t.Fatal(err)
	}
	fx.replaceNormalized(append(compact, '\n'))
	if _, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: &FakePublisher{Login: "publisher"}}); err == nil {
		t.Fatal("non-canonical stored bytes were accepted")
	}
}

func TestVerifyRejectsInvalidInlineLocation(t *testing.T) {
	fx := newFixture(t)
	invalid, err := json.MarshalIndent(normalize.Review{
		OverallMarkdown: "Looks good.",
		Event:           normalize.EventApprove,
		InlineComments:  []normalize.InlineComment{{Body: "bad", Path: "README", Line: 99, Side: normalize.SideRight}},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	fx.replaceNormalized(append(invalid, '\n'))
	if _, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: &FakePublisher{Login: "publisher"}}); err == nil {
		t.Fatal("invalid inline location was accepted")
	}
}

func TestVerifyRejectsMissingNativeOutput(t *testing.T) {
	fx := newFixture(t)
	delete(fx.store.objects, fx.key(manifests.ProviderOutputPath(reviewer.Codex, fx.providerID)))
	if _, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: &FakePublisher{Login: "publisher"}}); err == nil {
		t.Fatal("missing native output was accepted")
	}
}

func TestVerifyRejectsTamperedInstruction(t *testing.T) {
	fx := newFixture(t)
	fx.store.objects[fx.key(manifests.NormalizationInstructionPath(reviewer.Codex, fx.normID))] = []byte("tampered instruction")
	if _, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: &FakePublisher{Login: "publisher"}}); err == nil {
		t.Fatal("tampered instruction was accepted")
	}
}

type fixture struct {
	t          *testing.T
	store      *memStore
	runID      string
	providerID string
	normID     string
	run        prepare.Manifest
	provider   manifests.ProviderAttempt
	norm       manifests.NormalizationAttempt
	diff       []byte
	canonical  []byte
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	fx := &fixture{
		t:          t,
		store:      &memStore{objects: map[string][]byte{}},
		runID:      "abcdefghijklmnop",
		providerID: "codexattempt0001",
		normID:     "codexnormal00001",
		diff: []byte(`diff --git a/README b/README
--- a/README
+++ b/README
@@ -1 +1 @@
-repo
+widget
`),
	}
	native := []byte("useful review")
	canonical, err := normalize.Canonicalize([]byte(`{"overall_markdown":"Looks good.","event":"APPROVE","inline_comments":[]}`), fx.diff)
	if err != nil {
		t.Fatal(err)
	}
	fx.canonical = append([]byte(nil), canonical.Canonical...)
	fx.run = prepare.Manifest{
		SchemaVersion:     "run-manifest.v1",
		RunID:             fx.runID,
		Repository:        prepare.RepositoryIdentity{Owner: "acme", Name: "widget", ID: 1},
		PullRequest:       3,
		BaseCommit:        strings.Repeat("a", 40),
		HeadCommit:        strings.Repeat("b", 40),
		MergeBaseCommit:   strings.Repeat("a", 40),
		SelectedProviders: []string{reviewer.Codex, reviewer.Grok},
		PreparedAt:        "2026-09-04T04:00:00Z",
		Artifacts: []prepare.Artifact{
			hashArt("checkout.tar.gz", []byte("checkout")),
			hashArt("context/README.md", []byte("readme\n")),
			hashArt("diff.patch", fx.diff),
		},
	}
	fx.provider = manifests.ProviderAttempt{
		SchemaVersion:     manifests.ProviderAttemptSchema,
		RunID:             fx.runID,
		ProviderAttemptID: fx.providerID,
		Provider:          reviewer.Codex,
		Input: manifests.InputIdentity{
			RunManifestPath:      "run-manifest.json",
			RunManifestSHA256:    "",
			RunManifestSizeBytes: 0,
		},
		Model:          "gpt-5.6-luna",
		Reasoning:      "low",
		Outcome:        "success",
		Classification: "success",
		StartedAt:      "2026-09-04T04:00:00Z",
		CompletedAt:    "2026-09-04T04:01:00Z",
		ElapsedMS:      1000,
		NativeOutput:   &manifests.RetainedObject{Path: "native-output", SizeBytes: int64(len(native)), SHA256: sumOf(native)},
	}
	fx.norm = manifests.NormalizationAttempt{
		SchemaVersion:          manifests.NormalizationAttemptSchema,
		RunID:                  fx.runID,
		Provider:               reviewer.Codex,
		ProviderAttemptID:      fx.providerID,
		NormalizationAttemptID: fx.normID,
		Model:                  "gpt-5.6-luna",
		Reasoning:              "low",
		Outcome:                "success",
		Classification:         "success",
		StartedAt:              "2026-09-04T04:01:00Z",
		CompletedAt:            "2026-09-04T04:02:00Z",
		ElapsedMS:              1000,
		RawModelOutputSHA256:   sumOf(fx.canonical),
		AcceptedInlineCount:    intPtr(0),
		RelocatedInlineCount:   intPtr(0),
		NormalizedOutput:       &manifests.RetainedObject{Path: "normalized-output", SizeBytes: int64(len(fx.canonical)), SHA256: sumOf(fx.canonical)},
		Instruction:            &manifests.VersionedObject{Path: "instruction", SizeBytes: int64(len(normalize.Instruction)), SHA256: sumOf([]byte(normalize.Instruction)), Version: normalize.InstructionVersion},
		OutputSchema:           &manifests.VersionedObject{Path: "output-schema", SizeBytes: 2, SHA256: sumOf([]byte("{}")), Version: normalize.SchemaVersion},
	}
	fx.putAll()
	return fx
}

func (fx *fixture) putAll() {
	fx.putBytes("checkout.tar.gz", []byte("checkout"))
	fx.putBytes("context/README.md", []byte("readme\n"))
	fx.putBytes("diff.patch", fx.diff)
	runRaw := fx.putJSON("run-manifest.json", fx.run)
	size, sum := artifacts.HashBytes(runRaw)
	fx.provider.Input.RunManifestSizeBytes = size
	fx.provider.Input.RunManifestSHA256 = sum
	providerRaw := fx.putJSON(manifests.ProviderAttemptPath(fx.provider.Provider, fx.provider.ProviderAttemptID), fx.provider)
	psize, psum := artifacts.HashBytes(providerRaw)
	fx.norm.Input = &manifests.NormalizationInput{
		RunManifest:     manifests.LinkedObject{Path: "run-manifest.json", SizeBytes: size, SHA256: sum},
		ProviderAttempt: manifests.LinkedObject{Path: manifests.ProviderAttemptPath(fx.provider.Provider, fx.provider.ProviderAttemptID), SizeBytes: psize, SHA256: psum},
		NativeOutput:    manifests.LinkedObject{Path: manifests.ProviderOutputPath(fx.provider.Provider, fx.provider.ProviderAttemptID), SizeBytes: int64(len("useful review")), SHA256: sumOf([]byte("useful review"))},
		Diff:            manifests.LinkedObject{Path: "diff.patch", SizeBytes: int64(len(fx.diff)), SHA256: sumOf(fx.diff)},
	}
	fx.putJSON(manifests.ProviderAttemptPath(fx.provider.Provider, fx.provider.ProviderAttemptID), fx.provider)
	fx.putBytes(manifests.ProviderOutputPath(fx.provider.Provider, fx.provider.ProviderAttemptID), []byte("useful review"))
	fx.putBytes(manifests.NormalizationInstructionPath(fx.provider.Provider, fx.norm.NormalizationAttemptID), []byte(normalize.Instruction))
	fx.putBytes(manifests.NormalizationSchemaPath(fx.provider.Provider, fx.norm.NormalizationAttemptID), []byte("{}"))
	fx.putBytes(manifests.NormalizationOutputPath(fx.provider.Provider, fx.norm.NormalizationAttemptID), fx.canonical)
	fx.putJSON(manifests.NormalizationAttemptPath(fx.provider.Provider, fx.norm.NormalizationAttemptID), fx.norm)
}

func (fx *fixture) request(withNorm bool) Request {
	runRaw := fx.store.objects[fx.key("run-manifest.json")]
	rsize, rsum := artifacts.HashBytes(runRaw)
	providerPath := manifests.ProviderAttemptPath(fx.provider.Provider, fx.provider.ProviderAttemptID)
	praw := fx.store.objects[fx.key(providerPath)]
	psize, psum := artifacts.HashBytes(praw)
	req := Request{
		Bucket:          "mar-dev-bucket",
		RunID:           fx.runID,
		Provider:        fx.provider.Provider,
		RunManifest:     manifests.ObjectIdentity{Path: "run-manifest.json", SizeBytes: rsize, SHA256: rsum},
		ProviderAttempt: manifests.ObjectIdentity{Path: providerPath, SizeBytes: psize, SHA256: psum},
	}
	if withNorm {
		npath := manifests.NormalizationAttemptPath(fx.provider.Provider, fx.norm.NormalizationAttemptID)
		nraw := fx.store.objects[fx.key(npath)]
		nsize, nsum := artifacts.HashBytes(nraw)
		id := manifests.ObjectIdentity{Path: npath, SizeBytes: nsize, SHA256: nsum}
		req.NormalizationAttempt = &id
	}
	return req
}

func (fx *fixture) key(rel string) string {
	key, err := artifacts.RunKey(fx.runID, rel)
	if err != nil {
		fx.t.Fatal(err)
	}
	return key
}

func (fx *fixture) putBytes(rel string, body []byte) {
	fx.store.objects[fx.key(rel)] = append([]byte(nil), body...)
}

func (fx *fixture) replaceNormalized(body []byte) {
	fx.canonical = append([]byte(nil), body...)
	fx.norm.NormalizedOutput.SizeBytes = int64(len(body))
	fx.norm.NormalizedOutput.SHA256 = sumOf(body)
	fx.norm.RawModelOutputSHA256 = sumOf(body)
	fx.putBytes(manifests.NormalizationOutputPath(fx.provider.Provider, fx.norm.NormalizationAttemptID), body)
	fx.putJSON(manifests.NormalizationAttemptPath(fx.provider.Provider, fx.norm.NormalizationAttemptID), fx.norm)
}

func (fx *fixture) putJSON(rel string, value any) []byte {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		fx.t.Fatal(err)
	}
	raw = append(raw, '\n')
	fx.putBytes(rel, raw)
	return raw
}

type countingStore struct {
	memStore
	gets int
}

func (c *countingStore) GetVerified(ctx context.Context, bucket, key string, dest io.Writer, size int64, sha256hex string) error {
	c.gets++
	return c.memStore.GetVerified(ctx, bucket, key, dest, size, sha256hex)
}

type memStore struct {
	objects map[string][]byte
}

func (m *memStore) HeadBucket(context.Context, string) error { return nil }

func (m *memStore) PutImmutable(_ context.Context, _, key string, body io.Reader, size int64, sha256hex, _ string) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if int64(len(data)) != size || sumOf(data) != sha256hex {
		return io.ErrUnexpectedEOF
	}
	m.objects[key] = data
	return nil
}

func (m *memStore) GetVerified(_ context.Context, _, key string, dest io.Writer, size int64, sha256hex string) error {
	data, ok := m.objects[key]
	if !ok {
		return io.ErrUnexpectedEOF
	}
	if _, err := dest.Write(data); err != nil {
		return err
	}
	if int64(len(data)) != size || sumOf(data) != sha256hex {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func sumOf(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func hashArt(path string, body []byte) prepare.Artifact {
	return prepare.Artifact{Path: path, SizeBytes: int64(len(body)), SHA256: sumOf(body)}
}

func intPtr(v int) *int { return &v }

func contains(args []string, want string) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}

func postgresProvider(fx *fixture, id *int64) postgres.ProviderRow {
	return postgres.ProviderRow{
		RunID: fx.runID, Provider: reviewer.Codex, ProviderAttemptID: fx.providerID,
		ProviderOutcome: "success", ProviderClassification: "success",
		NormalizationAttemptID: fx.normID, NormalizationOutcome: "success", NormalizationClassification: "success",
		ReviewedCommit: strings.Repeat("b", 40), GitHubReviewID: id, GitHubReviewURL: "https://example.test",
		GitHubReviewCommit: strings.Repeat("b", 40), PublisherLogin: "publisher",
	}
}
