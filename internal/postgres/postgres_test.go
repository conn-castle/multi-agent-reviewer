package postgres

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestOpenWithResumeStopsWhenDeadlineHasPassed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(time.Millisecond)
	started := time.Now()
	_, err := OpenWithResume(ctx, "postgres://127.0.0.1:1/db?connect_timeout=5")
	if err == nil {
		t.Fatal("expired deadline connected")
	}
	if time.Since(started) > time.Second {
		t.Fatalf("expired resume waited %s", time.Since(started))
	}
}

func TestOpenWithResumeRejectsInvalidConfigImmediately(t *testing.T) {
	for _, url := range []string{"", "postgres://%invalid"} {
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		_, err := OpenWithResume(ctx, url)
		if err == nil || ctx.Err() != nil {
			t.Errorf("invalid configuration was not rejected before retry: %v", err)
		}
		cancel()
	}
}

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
		RunID: runID, Scope: provider, Stage: "provider", AttemptID: attemptID,
		Outcome: "failed", Classification: "native_failed", Model: "gpt-5.6-luna", Reasoning: "low",
		StartedAt: now, CompletedAt: now.Add(time.Second), ElapsedMS: 1000,
		ManifestPath: "providers/" + provider + "/review/" + attemptID + "/manifest.json",
		ManifestSize: 8, ManifestSHA256: sha,
	}
}

func baseRun(runID string, now time.Time) RunRow {
	return RunRow{
		RunID: runID, RepositoryOwner: "acme", RepositoryName: "widget",
		RepositoryID: 1, PullRequest: 3, BaseCommit: strings.Repeat("a", 40),
		HeadCommit: strings.Repeat("b", 40), MergeBaseCommit: strings.Repeat("a", 40),
		SelectedProviders: []string{"codex", "grok"}, PreparedAt: now,
		RunManifestPath: "run-manifest.json", RunManifestSize: 12, RunManifestSHA256: strings.Repeat("c", 64),
		FinalizedAt: now,
	}
}

func failedRecord(runID string, now time.Time) Record {
	return Record{
		Run: baseRun(runID, now),
		Attempts: []AttemptRow{
			failedAttempt(runID, "codex", "codexattempt0001", strings.Repeat("d", 64), now),
			failedAttempt(runID, "grok", "grokattempt00000", strings.Repeat("f", 64), now),
		},
	}
}

func successfulRecord(runID, providerAttemptID, normalizationAttemptID string, reviewID int64, now time.Time) Record {
	size := int64(4)
	rec := failedRecord(runID, now)
	rec.Attempts = []AttemptRow{
		{
			RunID: runID, Scope: "codex", Stage: "provider", AttemptID: providerAttemptID,
			Outcome: "success", Classification: "success", Model: "model", Reasoning: "low",
			StartedAt: now, CompletedAt: now.Add(time.Second), ElapsedMS: 1000,
			ManifestPath: "providers/codex/review/" + providerAttemptID + "/manifest.json",
			ManifestSize: 8, ManifestSHA256: strings.Repeat("d", 64),
			RetainedPath: "native-output", RetainedSize: &size, RetainedSHA256: strings.Repeat("1", 64),
		},
		{
			RunID: runID, Scope: "aggregate", Stage: "normalization", AttemptID: normalizationAttemptID,
			Outcome: "success", Classification: "success", Model: "normalizer", Reasoning: "low",
			StartedAt: now.Add(time.Second), CompletedAt: now.Add(2 * time.Second), ElapsedMS: 1000,
			ManifestPath: "normalization/" + normalizationAttemptID + "/manifest.json",
			ManifestSize: 8, ManifestSHA256: strings.Repeat("e", 64),
			RetainedPath: "normalized-output", RetainedSize: &size, RetainedSHA256: strings.Repeat("2", 64),
		},
	}
	rec.Run.SelectedProviders = []string{"codex"}
	rec.Run.NormalizationAttemptID = normalizationAttemptID
	rec.Run.NormalizationOutcome = "success"
	rec.Run.NormalizationClassification = "success"
	rec.Run.GitHubReviewID = &reviewID
	rec.Run.GitHubReviewURL = fmt.Sprintf("https://github.com/acme/widget/pull/3#pullrequestreview-%d", reviewID)
	rec.Run.GitHubReviewCommit = rec.Run.HeadCommit
	rec.Run.PublisherLogin = "publisher"
	return rec
}

func TestRecordInsertsAndRejectsImmutableConflict(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC)
	rec := failedRecord(uniqueRunID(t), now)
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

func TestRecordRollsBackWhenLaterRowConflicts(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC)
	runID := uniqueRunID(t)
	rec := successfulRecord(runID, "codexattempt0001", "codexnormal00001", uniqueReviewID(), now)
	rec.Attempts[1].Scope = "codex"
	err := db.Record(ctx, rec)
	if err == nil || !strings.Contains(err.Error(), "constraint") || !strings.Contains(err.Error(), "stage_attempts") {
		t.Fatalf("err=%v", err)
	}
	var runs, attempts int
	if err := db.pool.QueryRow(ctx, "SELECT count(*) FROM review_runs WHERE run_id = $1", runID).Scan(&runs); err != nil {
		t.Fatal(err)
	}
	if err := db.pool.QueryRow(ctx, "SELECT count(*) FROM stage_attempts WHERE run_id = $1", runID).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if runs != 0 || attempts != 0 {
		t.Fatalf("transaction leaked runs=%d attempts=%d", runs, attempts)
	}
}

func TestRejectStaleSchemaUsesSearchPathRelation(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	probe := "probe_" + uniqueRunID(t)
	decoy := "decoy_" + uniqueRunID(t)
	if _, err := tx.Exec(ctx, `CREATE SCHEMA `+probe); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `CREATE SCHEMA `+decoy); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `CREATE TABLE `+decoy+`.review_runs (github_review_id bigint)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `CREATE TABLE `+probe+`.review_runs (run_id text)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('search_path', $1, true)`, probe+","+decoy); err != nil {
		t.Fatal(err)
	}
	if err := rejectStaleSchema(ctx, tx); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("err=%v", err)
	}
}

func TestRepeatedFinalizationPreservesPublicationAndAttempts(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC)
	runID := uniqueRunID(t)
	reviewID := uniqueReviewID()
	first := successfulRecord(runID, "codexattempt0001", "aggregatenorm000", reviewID, now)
	if err := db.Record(ctx, first); err != nil {
		t.Fatal(err)
	}
	pub, err := db.ExistingPublication(ctx, runID)
	if err != nil || pub == nil || pub.ReviewID != reviewID || pub.Commit != first.Run.HeadCommit || pub.Login != "publisher" {
		t.Fatalf("publication=%+v err=%v", pub, err)
	}

	// Retrying finalization does not rerun providers or change attempt times.
	second := first
	second.Run.FinalizedAt = now.Add(time.Minute)
	if err := db.Record(ctx, second); err != nil {
		t.Fatal(err)
	}
	replayed, err := db.ExistingPublication(ctx, runID)
	if err != nil || replayed == nil || *replayed != *pub {
		t.Fatalf("retry changed publication: before=%+v after=%+v err=%v", pub, replayed, err)
	}
	var finalizedAt time.Time
	if err := db.pool.QueryRow(ctx, "SELECT finalized_at FROM review_runs WHERE run_id = $1", runID).Scan(&finalizedAt); err != nil {
		t.Fatal(err)
	}
	if !finalizedAt.Equal(now) {
		t.Fatalf("retry changed original finalization time: got=%s want=%s", finalizedAt, now)
	}
	var attempts int
	if err := db.pool.QueryRow(ctx, "SELECT count(*) FROM stage_attempts WHERE run_id = $1", runID).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 {
		t.Fatalf("attempts=%d", attempts)
	}
}

func TestGitHubReviewIdentityIsUniquePerRun(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC)
	runID := uniqueRunID(t)
	reviewID := uniqueReviewID()
	first := successfulRecord(runID, "codexattempt0001", "aggregatenorm000", reviewID, now)
	if err := db.Record(ctx, first); err != nil {
		t.Fatal(err)
	}
	other := successfulRecord(uniqueRunID(t), "codexattempt0001", "aggregatenorm000", reviewID, now)
	if err := db.Record(ctx, other); err == nil || !strings.Contains(err.Error(), "review_runs_github_review_id_uidx") {
		t.Fatalf("duplicate publication error=%v", err)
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
