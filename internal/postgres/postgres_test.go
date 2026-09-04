package postgres

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func openTestDB(t *testing.T) *DB {
	t.Helper()
	if URLFromEnv() == "" {
		t.Skip("MAR_DATABASE_URL is not set")
	}
	db, err := Open(context.Background(), URLFromEnv())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db
}

func uniqueRunID(t *testing.T) string {
	t.Helper()
	id := fmt.Sprintf("%016x", time.Now().UnixNano())
	if len(id) > 16 {
		id = id[len(id)-16:]
	}
	return strings.ToLower(id)
}

func uniqueReviewID() int64 {
	id := time.Now().UnixNano()
	if id < 0 {
		return -id
	}
	return id
}

func failedAttempt(runID, provider, attemptID, sha string, now time.Time) AttemptRow {
	return AttemptRow{
		RunID: runID, Provider: provider, Stage: "provider", AttemptID: attemptID,
		Outcome: "failed", Classification: "native_failed", Model: "gpt-5.6-luna", Reasoning: "low",
		StartedAt: now, CompletedAt: now.Add(time.Second), ElapsedMS: 1000,
		ManifestPath: "providers/" + provider + "/review/" + attemptID + "/manifest.json",
		ManifestSize: 8, ManifestSHA256: sha,
	}
}

func failedRecord(runID, provider, attemptID, sha string, now time.Time) Record {
	run := RunRow{
		RunID: runID, RepositoryOwner: "acme", RepositoryName: "widget",
		RepositoryID: 1, PullRequest: 3, BaseCommit: strings.Repeat("a", 40),
		HeadCommit: strings.Repeat("b", 40), MergeBaseCommit: strings.Repeat("a", 40),
		SelectedProviders: []string{"codex", "grok"}, PreparedAt: now,
		RunManifestPath: "run-manifest.json", RunManifestSize: 12, RunManifestSHA256: strings.Repeat("c", 64),
	}
	attempt := failedAttempt(runID, provider, attemptID, sha, now)
	return Record{
		Run:      run,
		Attempts: []AttemptRow{attempt},
		Provider: ProviderRow{
			RunID: runID, Provider: provider, ProviderAttemptID: attemptID,
			ProviderOutcome: "failed", ProviderClassification: "native_failed",
			ReviewedCommit: run.HeadCommit, FinalizedAt: now,
		},
	}
}

func successfulRecord(runID, provider, providerAttemptID, normalizationAttemptID string, reviewID int64, now time.Time) Record {
	size := int64(4)
	rec := failedRecord(runID, provider, providerAttemptID, strings.Repeat("d", 64), now)
	rec.Attempts = []AttemptRow{
		{
			RunID: runID, Provider: provider, Stage: "provider", AttemptID: providerAttemptID,
			Outcome: "success", Classification: "success", Model: "model", Reasoning: "low",
			StartedAt: now, CompletedAt: now.Add(time.Second), ElapsedMS: 1000,
			ManifestPath: "providers/" + provider + "/review/" + providerAttemptID + "/manifest.json",
			ManifestSize: 8, ManifestSHA256: strings.Repeat("d", 64),
			RetainedPath: "native-output", RetainedSize: &size, RetainedSHA256: strings.Repeat("1", 64),
		},
		{
			RunID: runID, Provider: provider, Stage: "normalization", AttemptID: normalizationAttemptID,
			Outcome: "success", Classification: "success", Model: "normalizer", Reasoning: "low",
			StartedAt: now.Add(time.Second), CompletedAt: now.Add(2 * time.Second), ElapsedMS: 1000,
			ManifestPath: "providers/" + provider + "/normalization/" + normalizationAttemptID + "/manifest.json",
			ManifestSize: 8, ManifestSHA256: strings.Repeat("e", 64),
			RetainedPath: "normalized-output", RetainedSize: &size, RetainedSHA256: strings.Repeat("2", 64),
		},
	}
	rec.Provider = ProviderRow{
		RunID: runID, Provider: provider, ProviderAttemptID: providerAttemptID,
		ProviderOutcome: "success", ProviderClassification: "success",
		NormalizationAttemptID: normalizationAttemptID, NormalizationOutcome: "success",
		NormalizationClassification: "success", ReviewedCommit: rec.Run.HeadCommit,
		GitHubReviewID: &reviewID, GitHubReviewURL: fmt.Sprintf("https://github.com/acme/widget/pull/3#pullrequestreview-%d", reviewID),
		GitHubReviewCommit: rec.Run.HeadCommit, PublisherLogin: "publisher", FinalizedAt: now,
	}
	return rec
}

func TestRecordInsertsAndRejectsImmutableConflict(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC)
	rec := failedRecord(uniqueRunID(t), "codex", "codexattempt0001", strings.Repeat("d", 64), now)
	if err := db.Record(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if err := db.Record(ctx, rec); err != nil {
		t.Fatal(err)
	}
	conflict := rec
	conflict.Run.HeadCommit = strings.Repeat("e", 40)
	if err := db.Record(ctx, conflict); err == nil {
		t.Fatal("immutable run conflict was accepted")
	}
}

func TestConcurrentSiblingFinalizersInsertSameRun(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC)
	runID := uniqueRunID(t)
	codex := failedRecord(runID, "codex", "codexattempt0001", strings.Repeat("d", 64), now)
	grok := failedRecord(runID, "grok", "grokattempt00000", strings.Repeat("f", 64), now)

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, rec := range []Record{codex, grok} {
		wg.Add(1)
		go func(rec Record) {
			defer wg.Done()
			errs <- db.Record(ctx, rec)
		}(rec)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	var runs, providers int
	if err := db.pool.QueryRow(ctx, "SELECT count(*) FROM review_runs WHERE run_id = $1", runID).Scan(&runs); err != nil {
		t.Fatal(err)
	}
	if err := db.pool.QueryRow(ctx, "SELECT count(*) FROM provider_reviews WHERE run_id = $1", runID).Scan(&providers); err != nil {
		t.Fatal(err)
	}
	if runs != 1 || providers != 2 {
		t.Fatalf("runs=%d providers=%d", runs, providers)
	}
}

func TestRecordRollsBackWhenLaterRowConflicts(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC)
	runID := uniqueRunID(t)
	size := int64(4)
	rec := Record{
		Run: RunRow{
			RunID: runID, RepositoryOwner: "acme", RepositoryName: "widget",
			RepositoryID: 1, PullRequest: 3, BaseCommit: strings.Repeat("a", 40),
			HeadCommit: strings.Repeat("b", 40), MergeBaseCommit: strings.Repeat("a", 40),
			SelectedProviders: []string{"codex"}, PreparedAt: now,
			RunManifestPath: "run-manifest.json", RunManifestSize: 12, RunManifestSHA256: strings.Repeat("c", 64),
		},
		Attempts: []AttemptRow{
			{
				RunID: runID, Provider: "codex", Stage: "provider", AttemptID: "codexattempt0001",
				Outcome: "success", Classification: "success", Model: "gpt-5.6-luna", Reasoning: "low",
				StartedAt: now, CompletedAt: now.Add(time.Second), ElapsedMS: 1000,
				ManifestPath: "providers/codex/review/codexattempt0001/manifest.json",
				ManifestSize: 8, ManifestSHA256: strings.Repeat("d", 64),
				RetainedPath: "native-output", RetainedSize: &size, RetainedSHA256: strings.Repeat("1", 64),
			},
			{
				RunID: runID, Provider: "codex", Stage: "normalization", AttemptID: "codexnormal00001",
				Outcome: "success", Classification: "success", Model: "gpt-5.6-luna", Reasoning: "low",
				StartedAt: now.Add(time.Second), CompletedAt: now.Add(2 * time.Second), ElapsedMS: 1000,
				ManifestPath: "providers/codex/normalization/codexnormal00001/manifest.json",
				ManifestSize: 8, ManifestSHA256: strings.Repeat("e", 64),
				RetainedPath: "normalized-output", RetainedSize: &size, RetainedSHA256: strings.Repeat("2", 64),
			},
		},
		Provider: ProviderRow{
			RunID: runID, Provider: "codex", ProviderAttemptID: "codexattempt0001",
			ProviderOutcome: "success", ProviderClassification: "success",
			NormalizationAttemptID: "codexnormal00001", NormalizationOutcome: "success",
			NormalizationClassification: "success", ReviewedCommit: strings.Repeat("b", 40),
			GitHubReviewID:     int64Ptr(99),
			GitHubReviewURL:    "https://github.com/acme/widget/pull/3#pullrequestreview-99",
			GitHubReviewCommit: strings.Repeat("f", 40),
			PublisherLogin:     "publisher",
			FinalizedAt:        now,
		},
	}
	if err := db.Record(ctx, rec); err == nil {
		t.Fatal("mismatched GitHub commit was recorded")
	}
	var runs, attempts, providers int
	if err := db.pool.QueryRow(ctx, "SELECT count(*) FROM review_runs WHERE run_id = $1", runID).Scan(&runs); err != nil {
		t.Fatal(err)
	}
	if err := db.pool.QueryRow(ctx, "SELECT count(*) FROM stage_attempts WHERE run_id = $1", runID).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if err := db.pool.QueryRow(ctx, "SELECT count(*) FROM provider_reviews WHERE run_id = $1", runID).Scan(&providers); err != nil {
		t.Fatal(err)
	}
	if runs != 0 || attempts != 0 || providers != 0 {
		t.Fatalf("transaction leaked runs=%d attempts=%d providers=%d", runs, attempts, providers)
	}
}

func TestExistingPublicationAndNewAttemptAreRecorded(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC)
	runID := uniqueRunID(t)
	reviewID := uniqueReviewID()
	first := successfulRecord(runID, "codex", "codexattempt0001", "codexnormal00001", reviewID, now)
	if err := db.Record(ctx, first); err != nil {
		t.Fatal(err)
	}
	pub, err := db.ExistingPublication(ctx, runID, "codex")
	if err != nil || pub == nil || pub.ReviewID != reviewID || pub.Commit != first.Run.HeadCommit || pub.Login != "publisher" {
		t.Fatalf("publication=%+v err=%v", pub, err)
	}

	second := successfulRecord(runID, "codex", "codexattempt0002", "codexnormal00002", reviewID, now.Add(time.Minute))
	second.Run = first.Run
	if err := db.Record(ctx, second); err != nil {
		t.Fatal(err)
	}
	var attempts int
	if err := db.pool.QueryRow(ctx, "SELECT count(*) FROM stage_attempts WHERE run_id = $1", runID).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != 4 {
		t.Fatalf("attempts=%d", attempts)
	}
}

func TestGitHubReviewIdentityIsUniqueAcrossProviders(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC)
	runID := uniqueRunID(t)
	reviewID := uniqueReviewID()
	codex := successfulRecord(runID, "codex", "codexattempt0001", "codexnormal00001", reviewID, now)
	if err := db.Record(ctx, codex); err != nil {
		t.Fatal(err)
	}
	grok := successfulRecord(runID, "grok", "grokattempt00000", "groknormal000001", reviewID, now)
	grok.Run = codex.Run
	if err := db.Record(ctx, grok); err == nil || !strings.Contains(err.Error(), "provider_reviews_github_review_id_uidx") {
		t.Fatalf("duplicate publication error=%v", err)
	}
	var providers int
	if err := db.pool.QueryRow(ctx, "SELECT count(*) FROM provider_reviews WHERE run_id = $1", runID).Scan(&providers); err != nil {
		t.Fatal(err)
	}
	if providers != 1 {
		t.Fatalf("providers=%d", providers)
	}
}

func TestURLFromEnvUsesOnlyMARDatabaseURL(t *testing.T) {
	t.Setenv("MAR_DATABASE_URL", "postgres://mar:mar@127.0.0.1:5432/mar?sslmode=disable")
	t.Setenv("DATABASE_URL", "postgres://other")
	if URLFromEnv() != "postgres://mar:mar@127.0.0.1:5432/mar?sslmode=disable" {
		t.Fatalf("url=%s", URLFromEnv())
	}
}

func int64Ptr(v int64) *int64 { return &v }
