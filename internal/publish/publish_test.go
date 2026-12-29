package publish

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func TestRenderRejectsMarkerSentinelAndSharesPreviewBody(t *testing.T) {
	review := findings.Review{OverallMarkdown: "Looks good.\n" + MarkerLine("abcdefghijklmnop"), Event: findings.EventComment}
	if _, err := RenderAttempt("abcdefghijklmnop", strings.Repeat("b", 40), findings.Attribution{}, review); err == nil {
		t.Fatal("sentinel in overall markdown was rendered")
	}
	review.OverallMarkdown = "Looks good."
	rendered, err := RenderAttempt("abcdefghijklmnop", strings.Repeat("b", 40), findings.Attribution{}, review)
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
	review := findings.Review{OverallMarkdown: "Looks good.", Event: findings.EventComment, InlineComments: []findings.InlineComment{{Path: "src/components/human/ReviewDetail.tsx", Line: 149, Side: findings.SideRight, Body: "Check navigation."}}}
	rendered, err := RenderAttempt("abcdefghijklmnop", strings.Repeat("b", 40), findings.Attribution{}, review)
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
	created, err := pub.Create(context.Background(), "acme", "widget", 3, rendered, nil)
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

func (fx *fixture) unexpectedAuthentication(context.Context, string, string) error {
	fx.t.Fatal("authenticated without a verified review")
	return nil
}

func TestPublishRecordsFailureWithoutGitHub(t *testing.T) {
	fx := newFixture(t)
	fx.provider.Outcome = "failed"
	fx.provider.Classification = string(reviewer.NativeFailed)
	fx.provider.NativeOutput = nil
	fx.putReview(fx.provider, fx.native)
	req := fx.request(false)
	pub := &FakePublisher{}
	result, err := Run(context.Background(), req, Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: pub, AuthenticatePublisher: fx.unexpectedAuthentication})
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

func TestPublishOmitsClassificationWhenAllProvidersFailed(t *testing.T) {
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
	runRaw, err := json.Marshal(fx.run)
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.putBytes(artifacts.PrepareResultPath, testevidence.Preparation(fx.t, runRaw, fx.diff))
	size, sum := artifacts.HashBytes(runRaw)
	fx.provider.Input.RunManifestSizeBytes = size
	fx.provider.Input.RunManifestSHA256 = sum
	grok.Input.RunManifestSizeBytes = size
	grok.Input.RunManifestSHA256 = sum
	fx.putReview(fx.provider, fx.native)
	fx.putReview(grok, nil)

	req := fx.request(false)
	grokPath := manifests.ReviewResultPath(reviewer.Grok, reviewer.Grok, grokID)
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
	if db.Runs[fx.runID].ConsolidationClassification != "" || db.Runs[fx.runID].ConsolidationAttemptID != "" {
		t.Fatalf("run=%+v", db.Runs[fx.runID])
	}
	if _, ok := db.Attempts[fx.runID+"/codex/provider/"+fx.providerID]; !ok {
		t.Fatal("codex attempt was not recorded")
	}
	if _, ok := db.Attempts[fx.runID+"/grok/provider/"+grokID]; !ok {
		t.Fatal("grok attempt was not recorded")
	}
}

func TestPublishPersistsReviewerKeysForRepeatedInstances(t *testing.T) {
	fx := newFixture(t)
	fx.run.SelectedReviewers = []string{"opus-low", "opus-medium"}
	settings := reviewsettings.Defaults()
	claude := settings.Instances[providerIndex(reviewer.Claude)].Reviewer

	settings.Instances = []reviewsettings.Instance{{ID: "opus-low", Label: "Opus low", Provider: reviewer.Claude, Reviewer: claude}, {ID: "opus-medium", Label: "Opus medium", Provider: reviewer.Claude, Reviewer: claude}}
	fx.run.Settings = &reviewsettings.Snapshot{RepositoryID: fx.run.Repository.ID, Revision: 1, Settings: settings}
	runRaw, err := json.Marshal(fx.run)
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.putBytes(artifacts.PrepareResultPath, testevidence.Preparation(fx.t, runRaw, fx.diff))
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
		raw := fx.putReview(item, nil)
		asize, asum := artifacts.HashBytes(raw)
		req.ProviderAttempts = append(req.ProviderAttempts, ProviderAttemptRef{
			Provider:   reviewer.Claude,
			ReviewerID: id,
			Attempt:    manifests.ObjectIdentity{Path: manifests.ReviewResultPath(reviewer.Claude, id, attemptID), SizeBytes: asize, SHA256: asum},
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
	outIdent := manifests.ObjectIdentity{Path: "normalized-output", SizeBytes: findings.OutputLimitBytes + 1, SHA256: strings.Repeat("b", 64)}
	if _, err := getBytes(context.Background(), store, "mar-dev-bucket", "abcdefghijklmnop", outIdent, findings.OutputLimitBytes); err == nil {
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

func TestPublishAuthenticatesBeforeIdentity(t *testing.T) {
	for _, tc := range []struct {
		name      string
		authErr   error
		wantCalls int
	}{
		{"authenticated", nil, 1},
		{"rejected", errors.New("token unavailable"), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t)
			db, pub := NewMemoryDB(), &FakePublisher{Login: "publisher"}
			authCalled := false
			_, err := Run(t.Context(), fx.request(true), Deps{
				Store: fx.store, DB: db, Publisher: pub,
				AuthenticatePublisher: func(_ context.Context, owner, repo string) error {
					if owner != fx.run.Repository.Owner || repo != fx.run.Repository.Name || pub.Identities != 0 {
						t.Fatalf("authentication for %s/%s after %d identity calls", owner, repo, pub.Identities)
					}
					authCalled = true
					return tc.authErr
				},
			})
			var failed *Error
			if tc.authErr == nil && err != nil {
				t.Fatal(err)
			}
			if tc.authErr != nil && (!errors.As(err, &failed) || failed.Phase != "prepare_publisher" || !errors.Is(err, tc.authErr)) {
				t.Fatalf("authentication failure: %v", err)
			}
			if !authCalled || pub.Identities != tc.wantCalls || pub.Creates != tc.wantCalls || db.RecordCalls != tc.wantCalls {
				t.Fatalf("authCalled=%t identity=%d creates=%d records=%d", authCalled, pub.Identities, pub.Creates, db.RecordCalls)
			}
		})
	}
}

func TestPublishPublishesOnceAndRetryReusesMarker(t *testing.T) {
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
	fx.store.objects[fx.key(artifacts.PrepareResultPath)] = []byte("{")
	db := NewMemoryDB()
	pub := &FakePublisher{Login: "publisher"}
	if _, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: db, Publisher: pub, AuthenticatePublisher: fx.unexpectedAuthentication}); err == nil {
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
	fx.putReview(fx.provider, fx.native)
	req := fx.request(true)
	if _, err := Run(context.Background(), req, Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: &FakePublisher{Login: "publisher"}}); err == nil {
		t.Fatal("failed provider with normalization was accepted")
	}
}

func TestMissingProviderManifestFailsPublishStage(t *testing.T) {
	fx := newFixture(t)
	req := fx.request(true)
	delete(fx.store.objects, fx.key(manifests.ReviewResultPath(reviewer.Codex, fx.provider.ReviewerKey(), fx.providerID)))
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
			store := &providerReadFailureStore{memStore: fx.store, err: artifacts.ServiceFailure(context.Background(), "S3", "GetObject", fx.key(manifests.ReviewResultPath(reviewer.Codex, fx.provider.ReviewerKey(), fx.providerID)), publisherServiceError{code: tc.code, status: tc.status})}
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
		path := manifests.ReviewResultPath(reviewer.Codex, fx.provider.ReviewerKey(), fx.providerID)
		fx.store.objects[fx.key(path)] = corrupt
		req.ProviderAttempts[0].Attempt.SizeBytes, req.ProviderAttempts[0].Attempt.SHA256 = artifacts.HashBytes(corrupt)
		_, err := Run(context.Background(), req, Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: &FakePublisher{Login: "publisher"}})
		if err == nil || !strings.Contains(err.Error(), "review result is invalid") || strings.Contains(err.Error(), "missing") {
			t.Fatalf("corruption was misdiagnosed: %v", err)
		}
	})
}

func TestCreateRejectsDifferentCommit(t *testing.T) {
	review := findings.Review{OverallMarkdown: "Looks good.", Event: findings.EventComment}
	rendered, err := RenderAttempt("abcdefghijklmnop", strings.Repeat("b", 40), findings.Attribution{}, review)
	if err != nil {
		t.Fatal(err)
	}
	pub := &GitHubPublisher{Client: githubcli.Client{Run: func(_ context.Context, _ string, args []string, _ githubcli.RunOpts) ([]byte, error) {
		if contains(args, "graphql") {
			return []byte(`{"data":{"viewer":{"login":"publisher"}}}`), nil
		}
		return []byte(`{"id":99,"html_url":"https://github.com/acme/widget/pull/3#pullrequestreview-99","commit_id":"` + strings.Repeat("c", 40) + `","user":{"login":"publisher"}}`), nil
	}}}
	if _, err := pub.Create(context.Background(), "acme", "widget", 3, rendered, nil); err == nil {
		t.Fatal("create response with a different commit was accepted")
	}
}

func TestPublishRejectsCreatedDifferentCommit(t *testing.T) {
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

func TestPublishRejectsMarkerOnDifferentCommitWithoutDuplicate(t *testing.T) {
	fx := newFixture(t)
	rendered, err := RenderAttempt(fx.runID, strings.Repeat("b", 40), findings.Attribution{}, findings.Review{OverallMarkdown: "Looks good.", Event: findings.EventComment})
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

func TestPublishRejectsExistingPublicationOnDifferentCommit(t *testing.T) {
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
	fx.replaceConsolidated(secret)
	if _, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: &FakePublisher{Login: "publisher"}}); err == nil {
		t.Fatal("credential-bearing canonical output was accepted")
	}
}

func TestVerifyRejectsInvalidCrossManifestLinkage(t *testing.T) {
	fx := newFixture(t)
	fx.norm.Input.Providers[0].NativeOutput.SHA256 = strings.Repeat("e", 64)
	fx.putConsolidation()
	if _, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: &FakePublisher{Login: "publisher"}}); err == nil {
		t.Fatal("invalid native output linkage was accepted")
	}
}

func TestVerifyRejectsFailedConsolidationWithMismatchedOptionalInput(t *testing.T) {
	fx := newFixture(t)
	fx.norm.Outcome = "failed"
	fx.norm.Classification = string(reviewer.InvalidOutput)
	fx.norm.ConsolidatedOutput = nil
	fx.norm.Input.Providers[0].NativeOutput.SHA256 = strings.Repeat("e", 64)
	fx.putConsolidation()
	if _, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: &FakePublisher{Login: "publisher"}}); err == nil {
		t.Fatal("failed normalization with mismatched input was accepted")
	}
}

func TestVerifyRejectsCanonicalByteMismatch(t *testing.T) {
	fx := newFixture(t)
	compact, err := json.Marshal(findings.Review{OverallMarkdown: "Looks good.", Event: findings.EventComment, InlineComments: []findings.InlineComment{}})
	if err != nil {
		t.Fatal(err)
	}
	fx.replaceConsolidated(append(compact, '\n'))
	if _, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: &FakePublisher{Login: "publisher"}}); err == nil {
		t.Fatal("non-canonical stored bytes were accepted")
	}
}

func TestPublishPreservesInlineLocations(t *testing.T) {
	fx := newFixture(t)
	canonical, err := findings.Canonicalize([]byte(`{"overall_markdown":"Mixed findings.","event":"COMMENT","inline_comments":[{"body":"On the hunk.","path":"README","line":1,"side":"RIGHT"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	fx.replaceConsolidated(canonical.Canonical)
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

func TestPublishPreservesOffDiffInlineLocation(t *testing.T) {
	fx := newFixture(t)
	canonical, err := findings.Canonicalize([]byte(`{"overall_markdown":"Looks good.","event":"COMMENT","inline_comments":[{"body":"bad","path":"README","line":99,"side":"RIGHT"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	fx.replaceConsolidated(canonical.Canonical)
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

func TestPublishReportsPublisherRejectionWithoutSubstitute(t *testing.T) {
	fx := newFixture(t)
	raw := []byte(`{"overall_markdown":"Check navigation.","event":"COMMENT","inline_comments":[{"body":"Check previous navigation.","path":"README","line":99,"side":"RIGHT"}]}`)
	canonical, err := findings.Canonicalize(raw)
	if err != nil {
		t.Fatal(err)
	}
	fx.replaceConsolidated(canonical.Canonical)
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

type fixture struct {
	t             *testing.T
	store         *memStore
	runID         string
	providerID    string
	normID        string
	native        []byte
	run           prepare.Manifest
	provider      manifests.ProviderAttempt
	failed        []manifests.ProviderAttempt
	normalization manifests.NormalizationAttempt
	norm          manifests.ConsolidationAttempt
	warnings      manifests.FidelityWarnings
	diff          []byte
	normalized    []byte
	canonical     []byte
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
		diff: []byte(`diff --git a/README b/README
--- a/README
+++ b/README
@@ -1 +1 @@
-repo
+widget
`),
	}
	fx.normalized = normalizeFindings(t, fx.native, `{"kind":"finding","start_index":0,"end_index":13,"body":"useful review","comment":"### Useful review\n\nThe native review reports a useful issue."}`)
	canonical, err := findings.Canonicalize([]byte(`{"overall_markdown":"1 of 1 reviewer completed. 1 finding consolidated into 1 comment (0 inline, 1 general).\n\n### Useful review\n\nThe native review reports a useful issue.","event":"COMMENT","inline_comments":[]}`))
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
		CheckoutIntegrity: "unknown",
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
		NativeOutput:   &manifests.RetainedObject{SizeBytes: int64(len(fx.native)), SHA256: sumOf(fx.native)},
	}
	normalizeInstruction, normalizeVersion, _ := findings.InstructionFor(findings.OpNormalize)
	fx.normalization = manifests.NormalizationAttempt{Agent: "codex",
		SchemaVersion:          manifests.NormalizationAttemptSchema,
		RunID:                  fx.runID,
		Provider:               reviewer.Codex,
		ProviderAttemptID:      fx.providerID,
		ConsolidationAttemptID: fx.normID,
		Model:                  "gpt-5.6-luna",
		Reasoning:              "low",
		Outcome:                "success",
		Classification:         "success",
		StartedAt:              "2026-09-04T04:01:00Z",
		CompletedAt:            "2026-09-04T04:01:30Z",
		ElapsedMS:              30000,
		Instruction:            &manifests.VersionedObject{Path: "instruction", SizeBytes: int64(len(normalizeInstruction)), SHA256: sumOf([]byte(normalizeInstruction)), Version: normalizeVersion},
		NormalizationOutput:    &manifests.RetainedObject{Path: "extraction-output", SizeBytes: int64(len(fx.normalized)), SHA256: sumOf(fx.normalized)},
		CallLog:                &manifests.RetainedObject{Path: "call-log", SizeBytes: 3, SHA256: sumOf([]byte("[]\n"))},
		ExecutionEvidence:      &reviewer.EvidenceReference{Path: manifests.NormalizeResultPath(reviewer.Codex, fx.normID), Complete: true},
	}
	groupInstruction, groupVersion, _ := findings.InstructionFor(findings.OpConsolidate)
	fx.norm = manifests.ConsolidationAttempt{Agent: "codex",
		SchemaVersion:          manifests.ConsolidationAttemptSchema,
		RunID:                  fx.runID,
		ConsolidationAttemptID: fx.normID,
		Model:                  "gpt-5.6-luna",
		Reasoning:              "low",
		Outcome:                "success",
		Classification:         "success",
		StartedAt:              "2026-09-04T04:01:00Z",
		CompletedAt:            "2026-09-04T04:02:00Z",
		ElapsedMS:              1000,
		RawModelOutputSHA256:   sumOf([]byte(`{"groups":[],"warnings":[]}`)),
		ConsolidatedOutput:     &manifests.RetainedObject{Path: "normalized-output", SizeBytes: int64(len(fx.canonical)), SHA256: sumOf(fx.canonical)},
		CallLog:                &manifests.RetainedObject{Path: "call-log", SizeBytes: 3, SHA256: sumOf([]byte("[]\n"))},
		Instruction:            &manifests.VersionedObject{Path: "instruction", SizeBytes: int64(len(groupInstruction)), SHA256: sumOf([]byte(groupInstruction)), Version: groupVersion},
		OutputSchema:           &manifests.VersionedObject{Path: "output-schema", SizeBytes: 2, SHA256: sumOf([]byte("{}")), Version: findings.SchemaVersion},
	}
	fx.norm.Warnings = &manifests.RetainedObject{}
	fx.warnings = manifests.FidelityWarnings{SchemaVersion: manifests.FidelityWarningsSchema, RunID: fx.runID, ConsolidationAttemptID: fx.normID, Warnings: []manifests.FidelityWarningRecord{}}
	fx.putAll()
	return fx
}

// normalizeFindings records entries through the real findings tool and returns
// the completed source-extraction document.
func normalizeFindings(t *testing.T, native []byte, entries ...string) []byte {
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
		if findings.RunFindingTool([]string{"add"}, strings.NewReader(entry), &out, &out, env) != 0 {
			t.Fatalf("add: %s", out.String())
		}
	}
	if findings.RunFindingTool([]string{"finish"}, strings.NewReader(""), &out, &out, env) != 0 {
		t.Fatalf("finish: %s", out.String())
	}
	raw, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// putAll seeds the committed stage results and their content links.
func (fx *fixture) putAll() {
	runRaw, err := json.Marshal(fx.run)
	if err != nil {
		fx.t.Fatal(err)
	}
	fx.putBytes(artifacts.PrepareResultPath, testevidence.Preparation(fx.t, runRaw, fx.diff))
	size, sum := artifacts.HashBytes(runRaw)
	runLink := manifests.LinkedObject{Path: "run-manifest.json", SizeBytes: size, SHA256: sum}
	fx.provider.Input.RunManifestSizeBytes = size
	fx.provider.Input.RunManifestSHA256 = sum
	providerPath := manifests.ReviewResultPath(fx.provider.Provider, fx.provider.ReviewerKey(), fx.provider.ProviderAttemptID)
	providerRaw := fx.putReview(fx.provider, fx.native)
	psize, psum := artifacts.HashBytes(providerRaw)
	native := LinkedNative(fx)

	providers := []manifests.ConsolidationProviderInput{{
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
		path := manifests.ReviewResultPath(fx.failed[i].Provider, fx.failed[i].ReviewerKey(), fx.failed[i].ProviderAttemptID)
		fsize, fsum := artifacts.HashBytes(fx.putReview(fx.failed[i], nil))
		providers = append(providers, manifests.ConsolidationProviderInput{
			ReviewerID:        fx.failed[i].ReviewerID,
			Provider:          fx.failed[i].Provider,
			ProviderAttemptID: fx.failed[i].ProviderAttemptID,
			AttemptManifest:   manifests.LinkedObject{Path: path, SizeBytes: fsize, SHA256: fsum},
		})
	}

	fx.normalization.Input = &manifests.NormalizationInput{
		RunManifest:     runLink,
		ProviderAttempt: manifests.LinkedObject{Path: providerPath, SizeBytes: psize, SHA256: psum},
		Source:          native,
	}

	fx.norm.Input = &manifests.ConsolidationInput{
		RunManifest: runLink,
		Diff:        manifests.LinkedObject{Path: "diff.patch", SizeBytes: int64(len(fx.diff)), SHA256: sumOf(fx.diff)},
		Providers:   providers,
	}
	fx.putManifests()
}

// putManifests commits the normalization manifest, then the warnings and
// consolidation manifest that link it, after a test changes any of them.
func (fx *fixture) putManifests() {
	m := fx.normalization
	path := manifests.NormalizeResultPath(m.ReviewerKey(), fx.normID)
	instruction, _, _ := findings.InstructionFor(findings.OpNormalize)
	capture := normalizeFixtureCapture(fx.t, m)
	m.ExecutionEvidence = &reviewer.EvidenceReference{Path: path, Complete: true}
	n := manifests.NormalizeResult{SchemaVersion: manifests.NormalizeResultSchema, Manifest: m,
		Instruction: []byte(instruction), Findings: fx.normalized, CallLog: []byte("[]\n"),
		Measurements: telemetry.UnstartedMeasurements(), Capture: capture}
	if m.NormalizationOutput == nil {
		n.Findings = nil
	}
	raw := testevidence.Gzip(fx.t, n)
	fx.putBytes(path, raw)
	esize, esum := artifacts.HashBytes(raw)
	normalization := manifests.LinkedObject{Path: path, SizeBytes: esize, SHA256: esum}
	fx.norm.Input.Providers[0].Normalization = &normalization
	for i := range fx.warnings.Warnings {
		fx.warnings.Warnings[i].Normalization = normalization
	}
	fx.putConsolidation()
}

func normalizeFixtureCapture(t testing.TB, m manifests.NormalizationAttempt) *reviewer.SealedEvidence {
	t.Helper()
	identity := agentoutput.Invocation{Local: "localcapture0001"}
	spool := agentoutput.NewSpool(identity, false, nil)
	part, _, _ := spool.Finish()
	final, _, err := agentoutput.EncodeSealedPart(part)
	if err != nil {
		t.Fatal(err)
	}
	return &reviewer.SealedEvidence{Identity: identity, FinalPart: final, Parts: []agentoutput.PartInfo{},
		Metadata: reviewer.EvidenceIndex{Version: "execution-evidence.v1", Operation: string(findings.OpNormalize),
			Provider: m.Agent, Model: m.Model, Reasoning: m.Reasoning, Complete: true},
	}
}

func (fx *fixture) putReview(m manifests.ProviderAttempt, native []byte) []byte {
	if m.NativeOutput == nil {
		native = nil
	}
	result := manifests.ReviewResult{SchemaVersion: manifests.ReviewResultSchema, Manifest: m, NativeOutput: native, Measurements: telemetry.UnstartedMeasurements()}
	body := testevidence.Gzip(fx.t, result)
	fx.putBytes(manifests.ReviewResultPath(m.Provider, m.ReviewerKey(), m.ProviderAttemptID), body)
	return body
}

func (fx *fixture) putConsolidation() {
	warnings, err := json.Marshal(fx.warnings)
	if err != nil {
		fx.t.Fatal(err)
	}
	wsize, wsum := artifacts.HashBytes(warnings)
	if fx.norm.Warnings != nil {
		fx.norm.Warnings = &manifests.RetainedObject{Path: "warnings", SizeBytes: wsize, SHA256: wsum}
	} else {
		warnings = nil
	}
	groupInstruction, _, _ := findings.InstructionFor(findings.OpConsolidate)
	result := manifests.ConsolidateResult{SchemaVersion: manifests.ConsolidateResultSchema, Manifest: fx.norm,
		Measurements: telemetry.UnstartedMeasurements(), Warnings: warnings}
	if fx.norm.Instruction != nil {
		result.Instruction = []byte(groupInstruction)
	}
	if fx.norm.OutputSchema != nil {
		result.OutputSchema = []byte("{}")
	}
	if fx.norm.CallLog != nil {
		result.CallLog = []byte("[]\n")
	}
	if fx.norm.ConsolidatedOutput != nil {
		result.Output = fx.canonical
	}
	fx.putBytes(manifests.ConsolidateResultPath(fx.normID), testevidence.Gzip(fx.t, result))
}

func LinkedNative(fx *fixture) manifests.LinkedObject {
	return manifests.LinkedObject{
		Path:      manifests.ReviewResultPath(fx.provider.Provider, fx.provider.ReviewerKey(), fx.provider.ProviderAttemptID),
		SizeBytes: int64(len(fx.native)),
		SHA256:    sumOf(fx.native),
	}
}

func (fx *fixture) request(withNorm bool) Request {
	runRaw, err := json.Marshal(fx.run)
	if err != nil {
		fx.t.Fatal(err)
	}
	rsize, rsum := artifacts.HashBytes(runRaw)
	providerPath := manifests.ReviewResultPath(fx.provider.Provider, fx.provider.ReviewerKey(), fx.provider.ProviderAttemptID)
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
		path := manifests.ReviewResultPath(failed.Provider, failed.ReviewerKey(), failed.ProviderAttemptID)
		fsize, fsum := artifacts.HashBytes(fx.store.objects[fx.key(path)])
		req.ProviderAttempts = append(req.ProviderAttempts, ProviderAttemptRef{Provider: failed.Provider, ReviewerID: failed.ReviewerID, Attempt: manifests.ObjectIdentity{Path: path, SizeBytes: fsize, SHA256: fsum}})
	}
	if withNorm {
		npath := manifests.ConsolidateResultPath(fx.norm.ConsolidationAttemptID)
		nraw := fx.store.objects[fx.key(npath)]
		nsize, nsum := artifacts.HashBytes(nraw)
		id := manifests.ObjectIdentity{Path: npath, SizeBytes: nsize, SHA256: nsum}
		req.ConsolidationAttempt = &id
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

func (fx *fixture) replaceConsolidated(body []byte) {
	fx.canonical = append([]byte(nil), body...)
	fx.norm.ConsolidatedOutput.SizeBytes = int64(len(body))
	fx.norm.ConsolidatedOutput.SHA256 = sumOf(body)
	fx.putConsolidation()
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

type publisherServiceError struct {
	code   string
	status int
}

func (e publisherServiceError) Error() string                 { return "redacted" }
func (e publisherServiceError) ErrorCode() string             { return e.code }
func (e publisherServiceError) ErrorMessage() string          { return "redacted" }
func (e publisherServiceError) ErrorFault() smithy.ErrorFault { return smithy.FaultClient }
func (e publisherServiceError) HTTPStatusCode() int           { return e.status }
func (e publisherServiceError) ServiceRequestID() string      { return "request-789" }

type providerReadFailureStore struct {
	*memStore
	err error
}

func (s *providerReadFailureStore) GetExact(ctx context.Context, bucket, key string, dest io.Writer, max int64) (int64, string, error) {
	if strings.Contains(key, "/review/") && strings.HasSuffix(key, "/"+manifests.ReviewResultFile) {
		return 0, "", s.err
	}
	return s.memStore.GetExact(ctx, bucket, key, dest, max)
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
		return 0, "", publisherServiceError{code: "NoSuchKey", status: 404}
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
		ConsolidationAttemptID: fx.normID, ConsolidationOutcome: "success", ConsolidationClassification: "success",
		GitHubReviewID: id, GitHubReviewURL: "https://example.test",
		GitHubReviewCommit: strings.Repeat("b", 40), PublisherLogin: "publisher",
	}
}

func TestPublicationLogBudget(t *testing.T) {
	fx := newFixture(t)
	db := NewMemoryDB()
	pub := &FakePublisher{Login: "publisher"}
	logs := logbudgettest.Capture(t, "finalize", logctx.TaskARN, logbudget.TaskARN)
	result, err := Run(context.Background(), fx.request(true), Deps{Store: fx.store, DB: db, Publisher: pub})
	if err != nil || !result.Created || result.Publication == nil || pub.Creates != 1 || len(db.Runs) != 1 {
		t.Fatalf("publication=%+v created=%d history=%d err=%v", result, pub.Creates, len(db.Runs), err)
	}
	logbudgettest.Check(t, logbudget.PublishRun, logs.Bytes())
}

func TestVerifiedArtifactIntegrityFailureNamesResultPath(t *testing.T) {
	for _, isReview := range []bool{true, false} {
		fx := newFixture(t)
		req := fx.request(true)
		ref, message := req.ConsolidationAttempt, "consolidation attempt manifest could not be verified"
		if isReview {
			ref, message = &req.ProviderAttempts[0].Attempt, "provider completion manifest could not be verified"
		}
		path := ref.Path
		ref.SHA256 = strings.Repeat("f", 64)
		t.Run(path, func(t *testing.T) {
			var detail *Error
			_, err := Run(t.Context(), req, Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: &FakePublisher{Login: "mar[bot]"}})
			if !errors.Is(err, artifacts.ErrIntegrity) || !errors.As(err, &detail) || detail.Phase != "s3" || detail.Message != message+": "+path {
				t.Fatalf("wrong integrity diagnosis for %s: %v", path, err)
			}
		})
	}
}
