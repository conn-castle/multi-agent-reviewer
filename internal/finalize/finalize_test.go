package finalize

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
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
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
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

func TestFindMarkerIgnoresPendingDraftBeforeSubmittedReview(t *testing.T) {
	runID := "abcdefghijklmnop"
	marker := MarkerLine(runID)
	body := "# Multi-agent review\n\nLooks good.\n\n" + marker
	commit := strings.Repeat("b", 40)
	pages, err := json.Marshal([]any{
		[]map[string]any{{"id": 1, "body": "Unrelated review", "state": "COMMENTED", "html_url": "https://example.test/1", "commit_id": commit, "submitted_at": "2026-09-04T00:00:00Z", "user": map[string]any{"login": "other"}}},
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
	line := "Antigravity · gemini unavailable: could not start — ask the operator to inspect the worker setup."
	review := normalize.Review{Event: normalize.EventComment}
	providers := []manifests.ProviderAttempt{{Provider: reviewer.Antigravity, Model: "gemini", Outcome: "failed", Classification: string(reviewer.LaunchFailed)}}
	for _, existing := range []string{line, "Antigravity · gemini unavailable (launch_failed)."} {
		review.OverallMarkdown = "Summary.\n\n" + existing
		appendVerifiedProviderAvailability(&review, prepare.Manifest{}, providers)
		if strings.Count(review.OverallMarkdown, "Antigravity · gemini unavailable") != 1 || !strings.Contains(review.OverallMarkdown, existing) {
			t.Fatalf("availability duplicated or rewritten: %s", review.OverallMarkdown)
		}
	}
	review.OverallMarkdown = "Summary."
	appendVerifiedProviderAvailability(&review, prepare.Manifest{}, providers)
	if !strings.Contains(review.OverallMarkdown, "Antigravity · gemini unavailable (launch_failed).") {
		t.Fatalf("verified failed provider omitted: %s", review.OverallMarkdown)
	}
	labeled := manifests.ProviderAttempt{Provider: reviewer.Claude, Model: "opus", ReviewerID: "reviewer-00000000-0000-4000-8000-000000000001", ReviewerLabel: "Opus comparison", Outcome: "failed", Classification: string(reviewer.LaunchFailed)}
	review.OverallMarkdown = "Summary."
	appendVerifiedProviderAvailability(&review, prepare.Manifest{}, []manifests.ProviderAttempt{labeled})
	if !strings.Contains(review.OverallMarkdown, "Opus comparison") || strings.Contains(review.OverallMarkdown, labeled.ReviewerID) {
		t.Fatalf("labeled availability=%s", review.OverallMarkdown)
	}
}

func TestVerifiedProviderAvailabilityPreservesNearLimitUTF8Finding(t *testing.T) {
	original := "Original finding: " + strings.Repeat("界", (normalize.MaxOverallMarkdownBytes-len("Original finding: "))/len("界"))
	review := normalize.Review{OverallMarkdown: original, Event: normalize.EventComment}
	providers := []manifests.ProviderAttempt{{Provider: reviewer.Antigravity, Model: "gemini", Outcome: "failed", Classification: string(reviewer.LaunchFailed)}}
	appendVerifiedProviderAvailability(&review, prepare.Manifest{}, providers)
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
	appendVerifiedProviderAvailability(&review, prepare.Manifest{}, providers)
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
			store := &providerReadFailureStore{memStore: fx.store, err: artifacts.ServiceFailure(context.Background(), "S3", "GetObject", fx.key(manifests.ProviderAttemptPath(reviewer.Codex, fx.providerID)), finalizerServiceError{code: tc.code, status: tc.status})}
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
	secret := []byte(`{"overall_markdown":"token sk-ant-api03-` + strings.Repeat("A", 24) + `","event":"COMMENT","inline_comments":[]}` + "\n")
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
	compact, err := json.Marshal(normalize.Review{OverallMarkdown: "Looks good.", Event: normalize.EventComment, InlineComments: []normalize.InlineComment{}})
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
	canonical, err := normalize.Canonicalize([]byte(`{"overall_markdown":"Mixed findings.","event":"COMMENT","inline_comments":[{"body":"On the hunk.","path":"README","line":1,"side":"RIGHT"}]}`))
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
	canonical, err := normalize.Canonicalize([]byte(`{"overall_markdown":"Looks good.","event":"COMMENT","inline_comments":[{"body":"bad","path":"README","line":99,"side":"RIGHT"}]}`))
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
	raw := []byte(`{"overall_markdown":"Check navigation.","event":"COMMENT","inline_comments":[{"body":"Check previous navigation.","path":"README","line":99,"side":"RIGHT"}]}`)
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

func TestVerifyRetainedExtractionUsesItsInstructionVersion(t *testing.T) {
	for _, tc := range []struct {
		name, instruction string
		valid             bool
	}{
		{"legacy v6 with v4 document", normalize.LegacyExtractionInstructionVersion, true},
		{"current v8 with v4 document", normalize.ExtractionInstructionVersion, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			var doc normalize.FindingDocument
			if err := json.Unmarshal(fx.extracted, &doc); err != nil {
				t.Fatal(err)
			}
			doc.Version = "source-extraction.v4"
			fx.extracted, _ = json.Marshal(doc)
			path := manifests.ExtractionPath(reviewer.Codex, fx.normID, manifests.ExtractionOutputName)
			fx.putBytes(path, fx.extracted)
			fx.extraction.ExtractionOutput.SizeBytes, fx.extraction.ExtractionOutput.SHA256 = artifacts.HashBytes(fx.extracted)
			if tc.instruction == normalize.LegacyExtractionInstructionVersion {
				instruction := []byte("retained v6 extraction instruction fixture")
				path = manifests.ExtractionPath(reviewer.Codex, fx.normID, manifests.ExtractionInstructionName)
				fx.putBytes(path, instruction)
				fx.extraction.Instruction.SizeBytes, fx.extraction.Instruction.SHA256 = artifacts.HashBytes(instruction)
			}
			fx.extraction.Instruction.Version = tc.instruction
			fx.putManifests()
			pub := &FakePublisher{Login: "publisher"}
			result, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: pub})
			if tc.valid {
				if err != nil || !result.Created || pub.Creates != 1 {
					t.Fatalf("retained extraction was not verified and published: %+v %v creates=%d", result, err, pub.Creates)
				}
			} else if err == nil || pub.Creates != 0 {
				t.Fatalf("mismatched retained extraction was published: %+v %v creates=%d", result, err, pub.Creates)
			}
		})
	}
}

type fixture struct {
	t          *testing.T
	store      *memStore
	runID      string
	providerID string
	normID     string
	native     []byte
	run        prepare.Manifest
	provider   manifests.ProviderAttempt
	failed     []manifests.ProviderAttempt
	extraction manifests.ExtractionAttempt
	norm       manifests.NormalizationAttempt
	warnings   manifests.FidelityWarnings
	diff       []byte
	extracted  []byte
	evidence   []byte
	canonical  []byte
}

// fixtureFindingID is the host finding ID of the fixture's single extracted
// finding: reviewer key plus the tool's first opaque entry ID.
const fixtureFindingID = "codex-entry-1"

func newFixture(t *testing.T) *fixture {
	t.Helper()
	fx := &fixture{
		t:          t,
		store:      &memStore{objects: map[string][]byte{}},
		runID:      "abcdefghijklmnop",
		providerID: "codexattempt0001",
		normID:     "aggregatenorm000",
		native:     []byte("useful review"),
		evidence:   []byte(`{"calls":[]}` + "\n"),
		diff: []byte(`diff --git a/README b/README
--- a/README
+++ b/README
@@ -1 +1 @@
-repo
+widget
`),
	}
	fx.extracted = extractFindings(t, fx.native, `{"kind":"finding","start_index":0,"end_index":13,"body":"useful review","comment":"### Useful review\n\nThe native review reports a useful issue."}`)
	canonical, err := normalize.Canonicalize([]byte(`{"overall_markdown":"1 of 1 reviewer completed. 1 finding consolidated into 1 comment (0 inline, 1 general).\n\n### Useful review\n\nThe native review reports a useful issue.","event":"COMMENT","inline_comments":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	fx.canonical = append([]byte(nil), canonical.Canonical...)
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
		NativeOutput:   &manifests.RetainedObject{Path: "native-output", SizeBytes: int64(len(fx.native)), SHA256: sumOf(fx.native)},
	}
	extractInstruction, extractVersion, _ := normalize.InstructionFor(normalize.OpExtract)
	fx.extraction = manifests.ExtractionAttempt{
		SchemaVersion:          manifests.ExtractionAttemptSchema,
		RunID:                  fx.runID,
		Provider:               reviewer.Codex,
		ProviderAttemptID:      fx.providerID,
		NormalizationAttemptID: fx.normID,
		Model:                  "gpt-5.6-luna",
		Reasoning:              "low",
		Outcome:                "success",
		Classification:         "success",
		StartedAt:              "2026-09-04T04:01:00Z",
		CompletedAt:            "2026-09-04T04:01:30Z",
		ElapsedMS:              30000,
		Instruction:            &manifests.VersionedObject{Path: "instruction", SizeBytes: int64(len(extractInstruction)), SHA256: sumOf([]byte(extractInstruction)), Version: extractVersion},
		ExtractionOutput:       &manifests.RetainedObject{Path: "extraction-output", SizeBytes: int64(len(fx.extracted)), SHA256: sumOf(fx.extracted)},
		CallLog:                &manifests.RetainedObject{Path: "call-log", SizeBytes: 3, SHA256: sumOf([]byte("[]\n"))},
		ExecutionEvidence:      &reviewer.EvidenceReference{Path: manifests.ExtractionPath(reviewer.Codex, fx.normID, "evidence/call-1/index.json"), SizeBytes: int64(len(fx.evidence)), SHA256: sumOf(fx.evidence), Complete: true},
	}
	groupInstruction, groupVersion, _ := normalize.InstructionFor(normalize.OpGroup)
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
		RawModelOutputSHA256:   sumOf([]byte(`{"groups":[],"warnings":[]}`)),
		NormalizedOutput:       &manifests.RetainedObject{Path: "normalized-output", SizeBytes: int64(len(fx.canonical)), SHA256: sumOf(fx.canonical)},
		CallLog:                &manifests.RetainedObject{Path: "call-log", SizeBytes: 3, SHA256: sumOf([]byte("[]\n"))},
		Instruction:            &manifests.VersionedObject{Path: "instruction", SizeBytes: int64(len(groupInstruction)), SHA256: sumOf([]byte(groupInstruction)), Version: groupVersion},
		OutputSchema:           &manifests.VersionedObject{Path: "output-schema", SizeBytes: 2, SHA256: sumOf([]byte("{}")), Version: normalize.SchemaVersion},
	}
	fx.warnings = manifests.FidelityWarnings{SchemaVersion: manifests.FidelityWarningsSchema, RunID: fx.runID, NormalizationAttemptID: fx.normID, Warnings: []manifests.FidelityWarningRecord{}}
	fx.putAll()
	return fx
}

// extractFindings records entries through the real findings tool and returns
// the completed source-extraction document.
func extractFindings(t *testing.T, native []byte, entries ...string) []byte {
	t.Helper()
	dir := t.TempDir()
	source, state := dir+"/native-output", dir+"/findings.json"
	if err := os.WriteFile(source, native, 0o600); err != nil {
		t.Fatal(err)
	}
	env := func(key string) string {
		switch key {
		case "MAR_FINDINGS_SOURCE":
			return source
		case "MAR_FINDINGS_STATE":
			return state
		}
		return ""
	}
	var out bytes.Buffer
	for _, entry := range entries {
		if normalize.RunFindingTool([]string{"add"}, strings.NewReader(entry), &out, &out, env) != 0 {
			t.Fatalf("add: %s", out.String())
		}
	}
	if normalize.RunFindingTool([]string{"finish"}, strings.NewReader(""), &out, &out, env) != 0 {
		t.Fatalf("finish: %s", out.String())
	}
	raw, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// putAll writes every object and then each manifest after the objects it
// links, mirroring the stages' manifest-last commit order.
func (fx *fixture) putAll() {
	fx.putBytes("checkout.tar.gz", []byte("checkout"))
	fx.putBytes("diff.patch", fx.diff)
	runRaw := fx.putJSON("run-manifest.json", fx.run)
	size, sum := artifacts.HashBytes(runRaw)
	runLink := manifests.LinkedObject{Path: "run-manifest.json", SizeBytes: size, SHA256: sum}
	fx.provider.Input.RunManifestSizeBytes = size
	fx.provider.Input.RunManifestSHA256 = sum
	providerPath := manifests.ProviderAttemptPath(fx.provider.Provider, fx.provider.ProviderAttemptID)
	providerRaw := fx.putJSON(providerPath, fx.provider)
	psize, psum := artifacts.HashBytes(providerRaw)
	native := LinkedNative(fx)
	fx.putBytes(manifests.ProviderOutputPath(fx.provider.Provider, fx.provider.ProviderAttemptID), fx.native)

	providers := []manifests.NormalizationProviderInput{{
		Provider:          fx.provider.Provider,
		ProviderAttemptID: fx.provider.ProviderAttemptID,
		AttemptManifest:   manifests.LinkedObject{Path: providerPath, SizeBytes: psize, SHA256: psum},
		NativeOutput:      &native,
	}}
	for i := range fx.failed {
		// An attempt that failed before reading the run manifest stays unlinked.
		if !fx.failed[i].UnverifiedInput() {
			fx.failed[i].Input.RunManifestSizeBytes = size
			fx.failed[i].Input.RunManifestSHA256 = sum
		}
		path := manifests.ProviderAttemptPath(fx.failed[i].Provider, fx.failed[i].ProviderAttemptID)
		fsize, fsum := artifacts.HashBytes(fx.putJSON(path, fx.failed[i]))
		providers = append(providers, manifests.NormalizationProviderInput{
			ReviewerID:        fx.failed[i].ReviewerID,
			Provider:          fx.failed[i].Provider,
			ProviderAttemptID: fx.failed[i].ProviderAttemptID,
			AttemptManifest:   manifests.LinkedObject{Path: path, SizeBytes: fsize, SHA256: fsum},
		})
	}

	key := fx.extraction.ReviewerKey()
	fx.extraction.Input = &manifests.ExtractionInput{
		RunManifest:     runLink,
		ProviderAttempt: manifests.LinkedObject{Path: providerPath, SizeBytes: psize, SHA256: psum},
		Source:          native,
	}
	extractInstruction, _, _ := normalize.InstructionFor(normalize.OpExtract)
	fx.putBytes(manifests.ExtractionPath(key, fx.normID, "instruction"), []byte(extractInstruction))
	fx.putBytes(manifests.ExtractionPath(key, fx.normID, "extraction-output"), fx.extracted)
	fx.putBytes(manifests.ExtractionPath(key, fx.normID, "call-log"), []byte("[]\n"))
	fx.putBytes(fx.extraction.ExecutionEvidence.Path, fx.evidence)

	fx.norm.Input = &manifests.NormalizationInput{
		RunManifest: runLink,
		Diff:        manifests.LinkedObject{Path: "diff.patch", SizeBytes: int64(len(fx.diff)), SHA256: sumOf(fx.diff)},
		Providers:   providers,
	}
	groupInstruction, _, _ := normalize.InstructionFor(normalize.OpGroup)
	fx.putBytes(manifests.NormalizationInstructionPath(fx.normID), []byte(groupInstruction))
	fx.putBytes(manifests.NormalizationSchemaPath(fx.normID), []byte("{}"))
	fx.putBytes(manifests.NormalizationOutputPath(fx.normID), fx.canonical)
	fx.putBytes(manifests.NormalizationCallLogPath(fx.normID), []byte("[]\n"))
	fx.putManifests()
}

// putManifests commits the extraction manifest, then the warnings and
// normalization manifest that link it, after a test changes any of them.
func (fx *fixture) putManifests() {
	key := fx.extraction.ReviewerKey()
	path := manifests.ExtractionAttemptPath(key, fx.normID)
	esize, esum := artifacts.HashBytes(fx.putJSON(path, fx.extraction))
	extraction := manifests.LinkedObject{Path: path, SizeBytes: esize, SHA256: esum}
	fx.norm.Input.Providers[0].Extraction = &extraction
	for i := range fx.warnings.Warnings {
		fx.warnings.Warnings[i].Extraction = extraction
	}
	wsize, wsum := artifacts.HashBytes(fx.putJSON(manifests.NormalizationWarningsPath(fx.normID), fx.warnings))
	fx.norm.Warnings = &manifests.RetainedObject{Path: "warnings", SizeBytes: wsize, SHA256: wsum}
	fx.putJSON(manifests.NormalizationAttemptPath(fx.normID), fx.norm)
}

func LinkedNative(fx *fixture) manifests.LinkedObject {
	return manifests.LinkedObject{
		Path:      manifests.ProviderOutputPath(fx.provider.Provider, fx.provider.ProviderAttemptID),
		SizeBytes: int64(len(fx.native)),
		SHA256:    sumOf(fx.native),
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
	for _, failed := range fx.failed {
		path := manifests.ProviderAttemptPath(failed.Provider, failed.ProviderAttemptID)
		fsize, fsum := artifacts.HashBytes(fx.store.objects[fx.key(path)])
		req.ProviderAttempts = append(req.ProviderAttempts, ProviderAttemptRef{Provider: failed.Provider, ReviewerID: failed.ReviewerID, Attempt: manifests.ObjectIdentity{Path: path, SizeBytes: fsize, SHA256: fsum}})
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
