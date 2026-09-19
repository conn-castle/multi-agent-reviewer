package finalize

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestDecodeRequestRejectsBodiesAndUnknownFields(t *testing.T) {
	if _, err := DecodeRequest([]byte(`{"bucket":"mar-dev-bucket","run_id":"abcdefghijklmnop","run_manifest":{"path":"run-manifest.json","size_bytes":1,"sha256":"` + strings.Repeat("a", 64) + `"},"provider_attempts":[{"provider":"codex","attempt":{"path":"providers/codex/review/codexattempt0001/manifest.json","size_bytes":1,"sha256":"` + strings.Repeat("b", 64) + `"}}],"body":"nope"}`)); err == nil {
		t.Fatal("request with a body field was accepted")
	}
}

func TestRenderRejectsMarkerSentinelAndSharesPreviewBody(t *testing.T) {
	review := normalize.Review{OverallMarkdown: "Looks good.\n" + MarkerLine("abcdefghijklmnop"), Event: normalize.EventApprove}
	if _, err := Render("abcdefghijklmnop", strings.Repeat("b", 40), review); err == nil {
		t.Fatal("sentinel in overall markdown was rendered")
	}
	review.OverallMarkdown = "Looks good."
	rendered, err := Render("abcdefghijklmnop", strings.Repeat("b", 40), review)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(rendered.Body, "# Multi-agent review\n\nLooks good.\n\n") {
		t.Fatalf("body=%q", rendered.Body)
	}
	if !HasExactMarker(rendered.Body, MarkerLine("abcdefghijklmnop")) {
		t.Fatal("marker was not the exact final line")
	}
	if !publicationReserveOK() {
		t.Fatal("publication reserve is smaller than the rendered heading and marker")
	}
}

func TestHasExactMarkerRejectsSubstring(t *testing.T) {
	marker := MarkerLine("abcdefghijklmnop")
	if HasExactMarker("prefix "+marker+"\nmore", marker) {
		t.Fatal("substring marker was accepted")
	}
	if !HasExactMarker("# Multi-agent review\n\nLooks good.\n\n"+marker+"\n", marker) {
		t.Fatal("final marker line was rejected")
	}
}

func TestFindMarkerIgnoresOtherAuthorsAndPendingDrafts(t *testing.T) {
	runID := "abcdefghijklmnop"
	marker := MarkerLine(runID)
	body := "# Multi-agent review\n\nLooks good.\n\n" + marker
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
	review := normalize.Review{OverallMarkdown: "Looks good.", Event: normalize.EventApprove, InlineComments: []normalize.InlineComment{{Path: "src/components/human/ReviewDetail.tsx", Line: 149, Side: normalize.SideRight, Body: "Check navigation."}}}
	rendered, err := Render("abcdefghijklmnop", strings.Repeat("b", 40), review)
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
	if result.Classification != string(reviewer.NativeFailed) {
		t.Fatalf("classification=%q", result.Classification)
	}
}

func TestVerifiedProviderAvailabilityIsVisibleExactlyOnce(t *testing.T) {
	line := "Antigravity · gemini unavailable (launch_failed)."
	review := normalize.Review{OverallMarkdown: "Summary.\n\n" + line, Event: normalize.EventComment}
	providers := []manifests.ProviderAttempt{{Provider: reviewer.Antigravity, Model: "gemini", Outcome: "failed", Classification: string(reviewer.LaunchFailed)}}
	appendVerifiedProviderAvailability(&review, providers)
	if strings.Count(review.OverallMarkdown, line) != 1 {
		t.Fatalf("availability duplicated: %s", review.OverallMarkdown)
	}
	review.OverallMarkdown = "Summary."
	appendVerifiedProviderAvailability(&review, providers)
	if !strings.Contains(review.OverallMarkdown, line) {
		t.Fatalf("verified failed provider omitted: %s", review.OverallMarkdown)
	}
	labeled := manifests.ProviderAttempt{Provider: reviewer.Claude, Model: "opus", ReviewerID: "reviewer-00000000-0000-4000-8000-000000000001", ReviewerLabel: "Opus comparison", Outcome: "failed", Classification: string(reviewer.LaunchFailed)}
	review.OverallMarkdown = "Summary."
	appendVerifiedProviderAvailability(&review, []manifests.ProviderAttempt{labeled})
	if !strings.Contains(review.OverallMarkdown, "Opus comparison") || strings.Contains(review.OverallMarkdown, labeled.ReviewerID) {
		t.Fatalf("labeled availability=%s", review.OverallMarkdown)
	}
}

func TestVerifiedProviderAvailabilityPreservesNearLimitUTF8Finding(t *testing.T) {
	original := "Original finding: " + strings.Repeat("界", (normalize.MaxOverallMarkdownBytes-len("Original finding: "))/len("界"))
	review := normalize.Review{OverallMarkdown: original, Event: normalize.EventComment}
	providers := []manifests.ProviderAttempt{{Provider: reviewer.Antigravity, Model: "gemini", Outcome: "failed", Classification: string(reviewer.LaunchFailed)}}
	appendVerifiedProviderAvailability(&review, providers)
	if !strings.HasPrefix(review.OverallMarkdown, original) || review.OverallMarkdown[:len(original)] != original {
		t.Fatal("availability annotation rewrote or dropped the original UTF-8 finding")
	}
	rendered, err := Render("abcdefghijklmnop", strings.Repeat("b", 40), review)
	if err != nil {
		t.Fatalf("publication reserve did not accommodate availability annotation: %v", err)
	}
	if !strings.Contains(rendered.Body, original) || !strings.Contains(rendered.Body, "Antigravity · gemini unavailable (launch_failed).") {
		t.Fatal("rendered review lost the original finding or availability annotation")
	}
}

func TestVerifiedProviderAvailabilityFailsAtGenuineRenderedLimitWithoutTruncation(t *testing.T) {
	original := strings.Repeat("x", normalize.MaxOverallMarkdownBytes)
	review := normalize.Review{OverallMarkdown: original, Event: normalize.EventComment}
	providers := []manifests.ProviderAttempt{{Provider: reviewer.Grok, Model: strings.Repeat("m", normalize.PublicationReserveBytes+1), Outcome: "failed", Classification: string(reviewer.LaunchFailed)}}
	appendVerifiedProviderAvailability(&review, providers)
	if !strings.HasPrefix(review.OverallMarkdown, original) {
		t.Fatal("availability annotation truncated the original finding")
	}
	if _, err := Render("abcdefghijklmnop", strings.Repeat("b", 40), review); err == nil || !strings.Contains(err.Error(), "exceeds the GitHub body limit") {
		t.Fatalf("genuine total body overflow did not fail explicitly: %v", err)
	}
}

func TestFinalizeOmitsClassificationWhenAllProvidersFailed(t *testing.T) {
	fx := newFixture(t)
	fx.run.SelectedReviewers = []string{reviewer.Codex, reviewer.Grok}
	fx.provider.Outcome = "failed"
	fx.provider.Classification = string(reviewer.NativeFailed)
	fx.provider.NativeOutput = nil
	grokID := "grokattempt00000"
	grok := fx.provider
	grok.Provider = reviewer.Grok
	grok.ProviderAttemptID = grokID
	grok.Classification = string(reviewer.TimedOut)
	runRaw := fx.putJSON("run-manifest.json", fx.run)
	size, sum := artifacts.HashBytes(runRaw)
	fx.provider.Input.RunManifestSizeBytes = size
	fx.provider.Input.RunManifestSHA256 = sum
	grok.Input.RunManifestSizeBytes = size
	grok.Input.RunManifestSHA256 = sum
	fx.putJSON(manifests.ProviderAttemptPath(reviewer.Codex, fx.providerID), fx.provider)
	fx.putJSON(manifests.ProviderAttemptPath(reviewer.Grok, grokID), grok)

	req := fx.request(false)
	grokPath := manifests.ProviderAttemptPath(reviewer.Grok, grokID)
	graw := fx.store.objects[fx.key(grokPath)]
	gsize, gsum := artifacts.HashBytes(graw)
	req.ProviderAttempts = append(req.ProviderAttempts, ProviderAttemptRef{
		Provider: reviewer.Grok,
		Attempt:  manifests.ObjectIdentity{Path: grokPath, SizeBytes: gsize, SHA256: gsum},
	})

	db := NewMemoryDB()
	pub := &FakePublisher{}
	result, err := Run(context.Background(), req, Deps{Store: fx.store, DB: db, Publisher: pub})
	if err != nil {
		t.Fatal(err)
	}
	if pub.Creates != 0 || result.Publication != nil || result.Outcome != "failed" {
		t.Fatalf("result=%+v creates=%d", result, pub.Creates)
	}
	if result.Classification != "" {
		t.Fatalf("classification=%q", result.Classification)
	}
	if db.Runs[fx.runID].NormalizationClassification != "" || db.Runs[fx.runID].NormalizationAttemptID != "" {
		t.Fatalf("run=%+v", db.Runs[fx.runID])
	}
	if _, ok := db.Attempts[fx.runID+"/codex/provider/"+fx.providerID]; !ok {
		t.Fatal("codex attempt was not recorded")
	}
	if _, ok := db.Attempts[fx.runID+"/grok/provider/"+grokID]; !ok {
		t.Fatal("grok attempt was not recorded")
	}
}

func TestFinalizePersistsReviewerKeysForRepeatedInstances(t *testing.T) {
	fx := newFixture(t)
	fx.run.SelectedReviewers = []string{"opus-low", "opus-medium"}
	settings := reviewsettings.Defaults()
	claude := settings.Reviewers[reviewer.Claude]
	settings.Reviewers = nil
	settings.Instances = []reviewsettings.Instance{{ID: "opus-low", Label: "Opus low", Provider: reviewer.Claude, Reviewer: claude}, {ID: "opus-medium", Label: "Opus medium", Provider: reviewer.Claude, Reviewer: claude}}
	fx.run.Settings = &reviewsettings.Snapshot{RepositoryID: fx.run.Repository.ID, Revision: 1, Settings: settings}
	runRaw := fx.putJSON("run-manifest.json", fx.run)
	size, sum := artifacts.HashBytes(runRaw)
	ids := []string{"opus-low", "opus-medium"}
	req := Request{
		Bucket:      "mar-dev-bucket",
		RunID:       fx.runID,
		RunManifest: manifests.ObjectIdentity{Path: "run-manifest.json", SizeBytes: size, SHA256: sum},
	}
	for i, id := range ids {
		attemptID := fmt.Sprintf("claudeattempt00%d", i+1)
		item := fx.provider
		item.Provider = reviewer.Claude
		item.ReviewerID = id
		item.ProviderAttemptID = attemptID
		item.Outcome = "failed"
		item.Classification = string(reviewer.NativeFailed)
		item.NativeOutput = nil
		item.Input.RunManifestSizeBytes = size
		item.Input.RunManifestSHA256 = sum
		raw := fx.putJSON(manifests.ProviderAttemptPath(reviewer.Claude, attemptID), item)
		asize, asum := artifacts.HashBytes(raw)
		req.ProviderAttempts = append(req.ProviderAttempts, ProviderAttemptRef{
			Provider:   reviewer.Claude,
			ReviewerID: id,
			Attempt:    manifests.ObjectIdentity{Path: manifests.ProviderAttemptPath(reviewer.Claude, attemptID), SizeBytes: asize, SHA256: asum},
		})
	}
	db := NewMemoryDB()
	result, err := Run(context.Background(), req, Deps{Store: fx.store, DB: db, Publisher: &FakePublisher{}})
	if err != nil {
		t.Fatal(err)
	}
	if result.Publication != nil || result.Outcome != "failed" {
		t.Fatalf("result=%+v", result)
	}
	got := db.Runs[fx.runID]
	if strings.Join(got.SelectedReviewers, ",") != "opus-low,opus-medium" {
		t.Fatalf("run=%+v", got)
	}
	for i, id := range ids {
		attemptID := fmt.Sprintf("claudeattempt00%d", i+1)
		row, ok := db.Attempts[fx.runID+"/claude/provider/"+attemptID]
		if !ok || row.Scope != reviewer.Claude || row.ReviewerID != id {
			t.Fatalf("attempt %s=%+v ok=%v", attemptID, row, ok)
		}
	}
}

func TestGetBytesRejectsOversizedIdentitiesBeforeDownload(t *testing.T) {
	store := &countingStore{memStore: memStore{objects: map[string][]byte{}}}
	outIdent := manifests.ObjectIdentity{Path: "normalized-output", SizeBytes: normalize.OutputLimitBytes + 1, SHA256: strings.Repeat("b", 64)}
	if _, err := getBytes(context.Background(), store, "mar-dev-bucket", "abcdefghijklmnop", outIdent, normalize.OutputLimitBytes); err == nil {
		t.Fatal("oversized normalized output identity was accepted")
	}
	if store.gets != 0 {
		t.Fatalf("GetVerified called %d times", store.gets)
	}
}

func TestCreateThenRequirePublicationFailureKeepsPublication(t *testing.T) {
	fx := newFixture(t)
	pub := &FakePublisher{Login: "publisher", CreateCommit: strings.Repeat("c", 40)}
	result, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: pub})
	if err == nil {
		t.Fatal("expected publication identity failure")
	}
	if result.Publication == nil || !result.Created || pub.Creates != 1 {
		t.Fatalf("lost posted review: %+v creates=%d err=%v", result, pub.Creates, err)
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
	first, err := Run(context.Background(), fx.request(true), deps)
	if err == nil {
		t.Fatal("expected crash after GitHub create")
	}
	if first.Publication == nil || !first.Created {
		t.Fatal("lost already-committed publication fact")
	}
	if pub.Creates != 1 || len(db.Runs) != 0 {
		t.Fatalf("creates=%d runs=%d", pub.Creates, len(db.Runs))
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
	db.Runs[fx.runID] = postgresRun(fx, &id)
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
	if _, ok := db.Attempts[fx.runID+"/aggregate/normalization/"+fx.normID]; !ok {
		t.Fatal("normalization attempt was not inserted")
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

func TestMissingProviderManifestFailsFinalizer(t *testing.T) {
	fx := newFixture(t)
	req := fx.request(true)
	delete(fx.store.objects, fx.key(manifests.ProviderAttemptPath(reviewer.Codex, fx.providerID)))
	if _, err := Run(context.Background(), req, Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: &FakePublisher{Login: "publisher"}}); err == nil || !strings.Contains(err.Error(), "provider completion manifest could not be verified") {
		t.Fatalf("err=%v", err)
	}
}

func TestProviderManifestStorageDiagnosisAndCorruptionRemainDistinct(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		status     int
	}{
		{name: "missing", code: "NoSuchKey", status: 404},
		{name: "denied", code: "AccessDenied", status: 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			store := &providerReadFailureStore{memStore: fx.store, err: artifacts.ServiceFailure("S3", "GetObject", fx.key(manifests.ProviderAttemptPath(reviewer.Codex, fx.providerID)), finalizerServiceError{code: tc.code, status: tc.status})}
			_, err := Run(context.Background(), fx.request(true), Deps{Store: store, DB: NewMemoryDB(), Publisher: &FakePublisher{Login: "publisher"}})
			if err == nil || !strings.Contains(err.Error(), "code="+tc.code) || !strings.Contains(err.Error(), "request_id=request-789") {
				t.Fatalf("diagnosis was erased: %v", err)
			}
		})
	}
	t.Run("corrupt", func(t *testing.T) {
		fx := newFixture(t)
		req := fx.request(true)
		corrupt := []byte("not-json")
		path := manifests.ProviderAttemptPath(reviewer.Codex, fx.providerID)
		fx.store.objects[fx.key(path)] = corrupt
		req.ProviderAttempts[0].Attempt.SizeBytes, req.ProviderAttempts[0].Attempt.SHA256 = artifacts.HashBytes(corrupt)
		_, err := Run(context.Background(), req, Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: &FakePublisher{Login: "publisher"}})
		if err == nil || !strings.Contains(err.Error(), "manifest is not JSON") || strings.Contains(err.Error(), "missing") {
			t.Fatalf("corruption was misdiagnosed: %v", err)
		}
	})
}

func TestCreateRejectsDifferentCommit(t *testing.T) {
	review := normalize.Review{OverallMarkdown: "Looks good.", Event: normalize.EventApprove}
	rendered, err := Render("abcdefghijklmnop", strings.Repeat("b", 40), review)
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
	if len(db.Runs) != 0 {
		t.Fatal("mismatched publication was recorded")
	}
}

func TestFinalizeRejectsMarkerOnDifferentCommitWithoutDuplicate(t *testing.T) {
	fx := newFixture(t)
	rendered, err := Render(fx.runID, strings.Repeat("b", 40), normalize.Review{OverallMarkdown: "Looks good.", Event: normalize.EventApprove})
	if err != nil {
		t.Fatal(err)
	}
	pub := &FakePublisher{Login: "publisher"}
	pub.AddReview(rendered.Body, "publisher", "COMMENTED", strings.Repeat("c", 40), 42, false)
	db := NewMemoryDB()
	result, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: db, Publisher: pub})
	if err == nil {
		t.Fatal("marker on a different commit was accepted")
	}
	if result.Publication != nil || result.Reused {
		t.Fatalf("rejected marker reported as published: %+v", result)
	}
	if pub.Creates != 0 {
		t.Fatalf("created a duplicate review: %d", pub.Creates)
	}
	if len(db.Runs) != 0 {
		t.Fatal("mismatched marker was recorded")
	}
}

func TestFinalizeRejectsExistingPublicationOnDifferentCommit(t *testing.T) {
	fx := newFixture(t)
	db := NewMemoryDB()
	id := int64(7)
	row := postgresRun(fx, &id)
	row.GitHubReviewCommit = strings.Repeat("c", 40)
	db.Runs[fx.runID] = row
	pub := &FakePublisher{Login: "publisher"}
	result, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: db, Publisher: pub})
	if err == nil {
		t.Fatal("stored publication against another commit was accepted")
	}
	if result.Publication != nil || result.Reused {
		t.Fatalf("rejected reuse reported as published: %+v", result)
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
	fx.norm.Input.Providers[0].NativeOutput.SHA256 = strings.Repeat("e", 64)
	fx.putJSON(manifests.NormalizationAttemptPath(fx.normID), fx.norm)
	if _, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: &FakePublisher{Login: "publisher"}}); err == nil {
		t.Fatal("invalid native output linkage was accepted")
	}
}

func TestVerifyRejectsFailedNormalizationWithMismatchedOptionalInput(t *testing.T) {
	fx := newFixture(t)
	fx.norm.Outcome = "failed"
	fx.norm.Classification = string(reviewer.InvalidOutput)
	fx.norm.NormalizedOutput = nil
	fx.norm.Input.Providers[0].NativeOutput.SHA256 = strings.Repeat("e", 64)
	fx.putJSON(manifests.NormalizationAttemptPath(fx.normID), fx.norm)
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

func TestFinalizePreservesInlineLocations(t *testing.T) {
	fx := newFixture(t)
	canonical, err := normalize.Canonicalize([]byte(`{"overall_markdown":"Mixed findings.","event":"REQUEST_CHANGES","inline_comments":[{"body":"On the hunk.","path":"README","line":1,"side":"RIGHT"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	fx.replaceNormalized(canonical.Canonical)
	pub := &FakePublisher{Login: "publisher"}
	if _, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: pub}); err != nil {
		t.Fatal(err)
	}
	if pub.Creates != 1 || len(pub.LastCreate.Comments) != 1 {
		t.Fatalf("published=%+v", pub.LastCreate)
	}
	got := pub.LastCreate.Comments[0]
	if got.Path != "README" || got.Line != 1 || got.Side != "RIGHT" || got.Body != "On the hunk." {
		t.Fatalf("inline changed: %+v", got)
	}
}

func TestFinalizePreservesOffDiffInlineLocation(t *testing.T) {
	fx := newFixture(t)
	canonical, err := normalize.Canonicalize([]byte(`{"overall_markdown":"Looks good.","event":"APPROVE","inline_comments":[{"body":"bad","path":"README","line":99,"side":"RIGHT"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	fx.replaceNormalized(canonical.Canonical)
	pub := &FakePublisher{Login: "publisher"}
	if _, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: pub}); err != nil {
		t.Fatal(err)
	}
	if pub.Creates != 1 || len(pub.LastCreate.Comments) != 1 {
		t.Fatalf("missing published comment: %+v", pub.LastCreate)
	}
	got := pub.LastCreate.Comments[0]
	if got.Path != "README" || got.Line != 99 || got.Side != "RIGHT" || got.Body != "bad" {
		t.Fatalf("location changed: %+v", got)
	}

}

func TestFinalizeReportsPublisherRejectionWithoutSubstitute(t *testing.T) {
	fx := newFixture(t)
	raw := []byte(`{"overall_markdown":"Check navigation.","event":"REQUEST_CHANGES","inline_comments":[{"body":"Check previous navigation.","path":"README","line":99,"side":"RIGHT"}]}`)
	canonical, err := normalize.Canonicalize(raw)
	if err != nil {
		t.Fatal(err)
	}
	fx.replaceNormalized(canonical.Canonical)
	rejected := errors.New("GitHub rejected the review location")
	pub := &FakePublisher{Login: "publisher", CreateErr: rejected}
	db := NewMemoryDB()
	result, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: db, Publisher: pub})
	if !errors.Is(err, rejected) {
		t.Fatalf("rejection hidden: %v", err)
	}
	if result.Publication != nil || len(pub.Reviews) != 0 || len(db.Runs) != 0 {
		t.Fatalf("failure recorded as success: %+v", result)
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
	fx.store.objects[fx.key(manifests.NormalizationInstructionPath(fx.normID))] = []byte("tampered instruction")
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
	modelInput []byte
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	fx := &fixture{
		t:          t,
		store:      &memStore{objects: map[string][]byte{}},
		runID:      "abcdefghijklmnop",
		providerID: "codexattempt0001",
		normID:     "aggregatenorm000",
		diff: []byte(`diff --git a/README b/README
--- a/README
+++ b/README
@@ -1 +1 @@
-repo
+widget
`),
	}
	native := []byte("useful review")
	canonical, err := normalize.Canonicalize([]byte(`{"overall_markdown":"Looks good.","event":"APPROVE","inline_comments":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	fx.canonical = append([]byte(nil), canonical.Canonical...)
	composed, err := normalize.ComposeModelInput([]normalize.ProviderSource{{
		Provider:       reviewer.Codex,
		Classification: string(reviewer.Success),
		Body:           native,
	}}, fx.diff)
	if err != nil {
		t.Fatal(err)
	}
	fx.modelInput = composed
	fx.run = prepare.Manifest{
		SchemaVersion:     prepare.RunManifestSchema,
		RunID:             fx.runID,
		Repository:        prepare.RepositoryIdentity{Owner: "acme", Name: "widget", ID: 1},
		PullRequest:       3,
		BaseCommit:        strings.Repeat("a", 40),
		HeadCommit:        strings.Repeat("b", 40),
		MergeBaseCommit:   strings.Repeat("a", 40),
		SelectedReviewers: []string{reviewer.Codex},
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
		NormalizationAttemptID: fx.normID,
		Model:                  "gpt-5.6-luna",
		Reasoning:              "low",
		Outcome:                "success",
		Classification:         "success",
		StartedAt:              "2026-09-04T04:01:00Z",
		CompletedAt:            "2026-09-04T04:02:00Z",
		ElapsedMS:              1000,
		RawModelOutputSHA256:   sumOf(fx.canonical),
		NormalizedOutput:       &manifests.RetainedObject{Path: "normalized-output", SizeBytes: int64(len(fx.canonical)), SHA256: sumOf(fx.canonical)},
		DraftOutput:            &manifests.RetainedObject{Path: "draft-output", SizeBytes: int64(len(fx.canonical)), SHA256: sumOf(fx.canonical)},
		CallLog:                &manifests.RetainedObject{Path: "call-log", SizeBytes: 3, SHA256: sumOf([]byte("[]\n"))},
		ModelInput:             &manifests.RetainedObject{Path: "model-input", SizeBytes: int64(len(fx.modelInput)), SHA256: sumOf(fx.modelInput)},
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
	native := LinkedNative(fx)
	fx.norm.Input = &manifests.NormalizationInput{
		RunManifest: manifests.LinkedObject{Path: "run-manifest.json", SizeBytes: size, SHA256: sum},
		Diff:        manifests.LinkedObject{Path: "diff.patch", SizeBytes: int64(len(fx.diff)), SHA256: sumOf(fx.diff)},
		ModelInput:  manifests.LinkedObject{Path: "model-input", SizeBytes: int64(len(fx.modelInput)), SHA256: sumOf(fx.modelInput)},
		Providers: []manifests.NormalizationProviderInput{{
			Provider:          fx.provider.Provider,
			ProviderAttemptID: fx.provider.ProviderAttemptID,
			AttemptManifest:   manifests.LinkedObject{Path: manifests.ProviderAttemptPath(fx.provider.Provider, fx.provider.ProviderAttemptID), SizeBytes: psize, SHA256: psum},
			NativeOutput:      &native,
		}},
	}
	fx.putJSON(manifests.ProviderAttemptPath(fx.provider.Provider, fx.provider.ProviderAttemptID), fx.provider)
	fx.putBytes(manifests.ProviderOutputPath(fx.provider.Provider, fx.provider.ProviderAttemptID), []byte("useful review"))
	fx.putBytes(manifests.NormalizationInstructionPath(fx.norm.NormalizationAttemptID), []byte(normalize.Instruction))
	fx.putBytes(manifests.NormalizationSchemaPath(fx.norm.NormalizationAttemptID), []byte("{}"))
	fx.putBytes(manifests.NormalizationModelInputPath(fx.norm.NormalizationAttemptID), fx.modelInput)
	fx.putBytes(manifests.NormalizationOutputPath(fx.norm.NormalizationAttemptID), fx.canonical)
	fx.putBytes(manifests.NormalizationDraftPath(fx.norm.NormalizationAttemptID), fx.canonical)
	fx.putBytes(manifests.NormalizationCallLogPath(fx.norm.NormalizationAttemptID), []byte("[]\n"))
	fx.putJSON(manifests.NormalizationAttemptPath(fx.norm.NormalizationAttemptID), fx.norm)
}

func LinkedNative(fx *fixture) manifests.LinkedObject {
	return manifests.LinkedObject{
		Path:      manifests.ProviderOutputPath(fx.provider.Provider, fx.provider.ProviderAttemptID),
		SizeBytes: int64(len("useful review")),
		SHA256:    sumOf([]byte("useful review")),
	}
}

func (fx *fixture) request(withNorm bool) Request {
	runRaw := fx.store.objects[fx.key("run-manifest.json")]
	rsize, rsum := artifacts.HashBytes(runRaw)
	providerPath := manifests.ProviderAttemptPath(fx.provider.Provider, fx.provider.ProviderAttemptID)
	praw := fx.store.objects[fx.key(providerPath)]
	psize, psum := artifacts.HashBytes(praw)
	req := Request{
		Bucket:      "mar-dev-bucket",
		RunID:       fx.runID,
		RunManifest: manifests.ObjectIdentity{Path: "run-manifest.json", SizeBytes: rsize, SHA256: rsum},
		ProviderAttempts: []ProviderAttemptRef{{
			Provider: fx.provider.Provider,
			Attempt:  manifests.ObjectIdentity{Path: providerPath, SizeBytes: psize, SHA256: psum},
		}},
	}
	if withNorm {
		npath := manifests.NormalizationAttemptPath(fx.norm.NormalizationAttemptID)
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
	fx.putBytes(manifests.NormalizationOutputPath(fx.norm.NormalizationAttemptID), body)
	fx.putJSON(manifests.NormalizationAttemptPath(fx.norm.NormalizationAttemptID), fx.norm)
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

type finalizerServiceError struct {
	code   string
	status int
}

func (e finalizerServiceError) Error() string                 { return "redacted" }
func (e finalizerServiceError) ErrorCode() string             { return e.code }
func (e finalizerServiceError) ErrorMessage() string          { return "redacted" }
func (e finalizerServiceError) ErrorFault() smithy.ErrorFault { return smithy.FaultClient }
func (e finalizerServiceError) HTTPStatusCode() int           { return e.status }
func (e finalizerServiceError) ServiceRequestID() string      { return "request-789" }

type providerReadFailureStore struct {
	*memStore
	err error
}

func (s *providerReadFailureStore) GetVerified(ctx context.Context, bucket, key string, dest io.Writer, size int64, sha string) error {
	if strings.Contains(key, "/providers/") && strings.HasSuffix(key, "/manifest.json") {
		return s.err
	}
	return s.memStore.GetVerified(ctx, bucket, key, dest, size, sha)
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

func (m *memStore) GetExact(_ context.Context, _, key string, dest io.Writer, maxBytes int64) (int64, string, error) {
	data, ok := m.objects[key]
	if !ok {
		return 0, "", io.ErrUnexpectedEOF
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return 0, "", io.ErrUnexpectedEOF
	}
	if _, err := dest.Write(data); err != nil {
		return 0, "", err
	}
	return int64(len(data)), sumOf(data), nil
}

func sumOf(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func hashArt(path string, body []byte) prepare.Artifact {
	return prepare.Artifact{Path: path, SizeBytes: int64(len(body)), SHA256: sumOf(body)}
}

func contains(args []string, want string) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}

func postgresRun(fx *fixture, id *int64) postgres.RunRow {
	req := fx.request(true)
	return postgres.RunRow{
		RunID: fx.runID, RepositoryOwner: "acme", RepositoryName: "widget", RepositoryID: 1, PullRequest: 3,
		BaseCommit: strings.Repeat("a", 40), HeadCommit: strings.Repeat("b", 40), MergeBaseCommit: strings.Repeat("a", 40),
		SelectedReviewers: []string{reviewer.Codex}, PreparedAt: time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC),
		RunManifestPath: req.RunManifest.Path, RunManifestSize: req.RunManifest.SizeBytes, RunManifestSHA256: req.RunManifest.SHA256,
		NormalizationAttemptID: fx.normID, NormalizationOutcome: "success", NormalizationClassification: "success",
		GitHubReviewID: id, GitHubReviewURL: "https://example.test",
		GitHubReviewCommit: strings.Repeat("b", 40), PublisherLogin: "publisher",
	}
}
