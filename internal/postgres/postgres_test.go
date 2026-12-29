package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestOpenWithResumeStopsWhenDeadlineHasPassed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(time.Millisecond)
	started := time.Now()
	_, err := OpenWithResume(ctx, "postgres://127.0.0.1:1/db?connect_timeout=5", nil)
	if err == nil {
		t.Fatal("expired deadline connected")
	}
	if time.Since(started) > time.Second {
		t.Fatalf("expired resume waited %s", time.Since(started))
	}
}

func TestDatabaseErrorPreservesSQLStateWithoutServerDetail(t *testing.T) {
	cause := &pgconn.PgError{Code: "23505", Message: "PRIVATE_DATABASE_DETAIL", Detail: "PRIVATE_ROW"}
	err := databaseError("record history", cause)
	if !errors.Is(err, cause) || strings.Contains(err.Error(), "PRIVATE_") {
		t.Fatalf("lost or unsafe cause: %v", err)
	}
	if Reason(err) != "unique_violation" || SQLState(err) != "23505" {
		t.Fatalf("reason=%q sqlstate=%q", Reason(err), SQLState(err))
	}
	other := databaseError("record history", &pgconn.PgError{Code: "42P01"})
	if Reason(other) != "query_failed" || SQLState(other) != "42P01" {
		t.Fatalf("reason=%q sqlstate=%q", Reason(other), SQLState(other))
	}
	if Reason(errors.New("unrelated")) != "" || SQLState(errors.New("unrelated")) != "" {
		t.Fatal("unrelated error has a database reason")
	}
}

func TestOpenWithResumeReturnsContextErrorWhenContextAlreadyDone(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := OpenWithResume(canceledCtx, "postgres://127.0.0.1:5433/db", nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	assertAuthored(t, err, "database connection failed (cancelled)")

	expiredCtx, cancelDeadline := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelDeadline()
	_, err = OpenWithResume(expiredCtx, "postgres://127.0.0.1:5433/db", nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want context.DeadlineExceeded, got %v", err)
	}
	assertAuthored(t, err, "database connection failed (timeout)")
}

// assertAuthored checks the error is a MAR-authored failure (the contract
// reviewer.FailureMessage relies on) with exactly the expected message.
func assertAuthored(t *testing.T, err error, want string) {
	t.Helper()
	var authored interface{ AuthoredFailure() }
	if !errors.As(err, &authored) || err.Error() != want {
		t.Fatalf("want authored %q, got %T %v", want, err, err)
	}
}

func TestOpenWithResumeRejectsInvalidConfigImmediately(t *testing.T) {
	for _, url := range []string{"", "postgres://%invalid"} {
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		_, err := OpenWithResume(ctx, url, nil)
		if err == nil || ctx.Err() != nil {
			t.Errorf("invalid configuration was not rejected before retry: %v", err)
		}
		cancel()
	}
}

func TestIsRetryableDatabaseError(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		retryable bool
	}{
		{name: "nil", err: nil, retryable: false},
		{name: "auth_failed", err: &pgconn.PgError{Code: "28P01"}, retryable: false},
		{name: "invalid_auth_spec", err: &pgconn.PgError{Code: "28000"}, retryable: false},
		{name: "db_missing", err: &pgconn.PgError{Code: "3D000"}, retryable: false},
		{name: "permission_denied", err: &pgconn.PgError{Code: "42501"}, retryable: false},
		{name: "schema_not_applied", err: fmt.Errorf("database schema could not be applied"), retryable: false},
		{name: "connection_failure", err: &pgconn.PgError{Code: "08006"}, retryable: true},
		{name: "cannot_connect_now_starting_up", err: &pgconn.PgError{Code: "57P03"}, retryable: true},
		{name: "admin_shutdown", err: &pgconn.PgError{Code: "57P01"}, retryable: true},
		{name: "crash_shutdown", err: &pgconn.PgError{Code: "57P02"}, retryable: true},
		{name: "database_dropped_not_retryable", err: &pgconn.PgError{Code: "57P04"}, retryable: false},
		{name: "too_many_connections", err: &pgconn.PgError{Code: "53300"}, retryable: true},
		{name: "io_eof", err: io.EOF, retryable: true},
		{name: "io_unexpected_eof", err: io.ErrUnexpectedEOF, retryable: true},
		{name: "dns_not_found", err: &net.DNSError{Name: "bad.example", Err: "no such host"}, retryable: false},
		{name: "dns_timeout", err: &net.DNSError{IsTimeout: true}, retryable: true},
		{name: "dns_temporary", err: &net.DNSError{IsTemporary: true}, retryable: true},
		{name: "unknown_net_error_not_timeout", err: net.UnknownNetworkError("unknown"), retryable: false},
		{name: "net_op_error_conn_refused", err: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, retryable: true},
		{name: "syscall_econnrefused", err: syscall.ECONNREFUSED, retryable: true},
		{name: "syscall_econnreset", err: syscall.ECONNRESET, retryable: true},
		{name: "syscall_etimedout", err: syscall.ETIMEDOUT, retryable: true},
		{name: "syscall_epipe", err: syscall.EPIPE, retryable: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := isRetryableDatabaseError(tc.err)
			if got != tc.retryable {
				t.Fatalf("isRetryableDatabaseError(%v) = %v; want %v", tc.err, got, tc.retryable)
			}
		})
	}
}

func TestOpenWithResumeRejectsPermanentPostgresErrorsImmediately(t *testing.T) {
	rawURL := URLFromEnv()
	if rawURL == "" {
		t.Skip("MAR_DATABASE_URL is not set")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal("invalid MAR_DATABASE_URL")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Bad password (authentication error)
	badAuthURL := *parsed
	username := ""
	if parsed.User != nil {
		username = parsed.User.Username()
	}
	if username == "" {
		username = "mar"
	}
	badAuthURL.User = url.UserPassword(username, "definitely-invalid-password-pr11")

	started := time.Now()
	_, err = OpenWithResume(ctx, badAuthURL.String(), nil)
	if err == nil {
		t.Fatal("expected auth error, got nil")
	}
	if time.Since(started) > 3*time.Second {
		t.Fatalf("permanent auth error waited %s; should fail immediately without retry", time.Since(started))
	}
	var authPgErr *pgconn.PgError
	if !errors.As(err, &authPgErr) {
		t.Fatalf("expected *pgconn.PgError, got %v", err)
	}
	if !strings.HasPrefix(authPgErr.Code, "28") {
		t.Fatalf("expected Class 28 auth error (e.g. 28P01), got %s", authPgErr.Code)
	}
	if want := "database connection failed (authentication_failed, SQLSTATE " + authPgErr.Code + ") after 1 attempt"; err.Error() != want {
		t.Fatalf("outward error must be sanitized and classified, got %q want %q", err.Error(), want)
	}

	// 2. Missing database
	missingDBURL := *parsed
	missingDBURL.Path = "/nonexistent_db_" + uniqueRunID(t)

	started = time.Now()
	_, err = OpenWithResume(ctx, missingDBURL.String(), nil)
	if err == nil {
		t.Fatal("expected missing db error, got nil")
	}
	if time.Since(started) > 3*time.Second {
		t.Fatalf("permanent missing db error waited %s; should fail immediately without retry", time.Since(started))
	}
	var missingPgErr *pgconn.PgError
	if !errors.As(err, &missingPgErr) {
		t.Fatalf("expected *pgconn.PgError, got %v", err)
	}
	if missingPgErr.Code != "3D000" {
		t.Fatalf("expected SQLSTATE 3D000 (invalid_catalog_name / db missing), got %s", missingPgErr.Code)
	}
	if want := "database connection failed (database_missing, SQLSTATE 3D000) after 1 attempt"; err.Error() != want {
		t.Fatalf("outward error must be sanitized and classified, got %q want %q", err.Error(), want)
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
		RunID: runID, Scope: provider, ReviewerID: provider, Stage: "provider", AttemptID: attemptID,
		Outcome: "failed", Classification: "native_failed", Model: "gpt-5.6-luna", Reasoning: "low",
		StartedAt: now, CompletedAt: now.Add(time.Second), ElapsedMS: 1000,
		ManifestPath: "review/" + provider + "/" + provider + "/" + attemptID + "/result.json.gz",
		ManifestSize: 8, ManifestSHA256: sha,
	}
}

func baseRun(runID string, now time.Time) RunRow {
	return RunRow{
		RunID: runID, RepositoryOwner: "acme", RepositoryName: "widget",
		RepositoryID: 1, PullRequest: 3, BaseCommit: strings.Repeat("a", 40),
		HeadCommit: strings.Repeat("b", 40), MergeBaseCommit: strings.Repeat("a", 40),
		SelectedReviewers: []string{"codex", "grok"}, PreparedAt: now,
		RunManifestPath: "run-manifest.json", RunManifestSize: 12, RunManifestSHA256: strings.Repeat("c", 64),
		PublishCompletedAt: now,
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

func successfulRecord(runID, providerAttemptID, consolidationAttemptID string, reviewID int64, now time.Time) Record {
	size := int64(4)
	reviewResultPath := "review/codex/codex/" + providerAttemptID + "/result.json.gz"
	rec := failedRecord(runID, now)
	rec.Attempts = []AttemptRow{
		{
			RunID: runID, Scope: "codex", ReviewerID: "codex", Stage: "provider", AttemptID: providerAttemptID,
			Outcome: "success", Classification: "success", Model: "model", Reasoning: "low",
			StartedAt: now, CompletedAt: now.Add(time.Second), ElapsedMS: 1000,
			ManifestPath: reviewResultPath,
			ManifestSize: 8, ManifestSHA256: strings.Repeat("d", 64),
			RetainedPath: reviewResultPath, RetainedSize: &size, RetainedSHA256: strings.Repeat("1", 64),
		},
		{
			RunID: runID, Scope: "aggregate", Stage: "normalization", AttemptID: consolidationAttemptID,
			Outcome: "success", Classification: "success", Model: "normalizer", Reasoning: "low",
			StartedAt: now.Add(time.Second), CompletedAt: now.Add(2 * time.Second), ElapsedMS: 1000,
			ManifestPath: "consolidate/" + consolidationAttemptID + "/result.json.gz",
			ManifestSize: 8, ManifestSHA256: strings.Repeat("e", 64),
			RetainedPath: "normalized-output", RetainedSize: &size, RetainedSHA256: strings.Repeat("2", 64),
		},
	}
	rec.Run.SelectedReviewers = []string{"codex"}
	rec.Run.ConsolidationAttemptID = consolidationAttemptID
	rec.Run.ConsolidationOutcome = "success"
	rec.Run.ConsolidationClassification = "success"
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
	if _, err := db.Record(ctx, rec, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Record(ctx, rec, nil); err != nil {
		t.Fatal(err)
	}
	conflict := rec
	conflict.Run.HeadCommit = strings.Repeat("e", 40)
	if _, err := db.Record(ctx, conflict, nil); err == nil || Reason(err) != "run_identity_conflict" {
		t.Fatalf("immutable run conflict err=%v reason=%q", err, Reason(err))
	}
}

// A check refused at the last moment, after every statement ran, must leave
// history exactly as it was: no new run and no new attempts.
func TestRecordRefusedBeforeCommitLeavesHistoryUnchanged(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC)
	refusal := errors.New("lifecycle registration finished")
	refuse := func(context.Context) error { return refusal }
	count := func(runID string) (runs, attempts int) {
		t.Helper()
		if err := db.pool.QueryRow(ctx, "SELECT (SELECT count(*) FROM review_runs WHERE run_id=$1), (SELECT count(*) FROM stage_attempts WHERE run_id=$1)", runID).Scan(&runs, &attempts); err != nil {
			t.Fatal(err)
		}
		return runs, attempts
	}

	fresh := successfulRecord(uniqueRunID(t), "codexattempt0001", "aggregatenorm000", uniqueReviewID(), now)
	if _, err := db.Record(ctx, fresh, refuse); !errors.Is(err, refusal) {
		t.Fatalf("refused record err=%v", err)
	}
	if runs, attempts := count(fresh.Run.RunID); runs != 0 || attempts != 0 {
		t.Fatalf("refused record left runs=%d attempts=%d", runs, attempts)
	}

	if _, err := db.Record(ctx, fresh, nil); err != nil {
		t.Fatal(err)
	}
	_, before := count(fresh.Run.RunID)
	extended := fresh
	extended.Attempts = append(append([]AttemptRow(nil), fresh.Attempts...), failedAttempt(fresh.Run.RunID, "codex", "oldfailedattempt", fresh.Run.RunManifestSHA256, now.Add(-time.Minute)))
	if _, err := db.Record(ctx, extended, refuse); !errors.Is(err, refusal) {
		t.Fatalf("refused attempt record err=%v", err)
	}
	if _, after := count(fresh.Run.RunID); after != before {
		t.Fatalf("refused record added attempts: before=%d after=%d", before, after)
	}

	checks := 0
	if _, err := db.Record(ctx, extended, func(context.Context) error { checks++; return nil }); err != nil || checks != 1 {
		t.Fatalf("allowed record err=%v checks=%d", err, checks)
	}
	if _, after := count(fresh.Run.RunID); after != before+1 {
		t.Fatalf("allowed record not stored: before=%d after=%d", before, after)
	}
}

func TestRecordRejectsChangedAttemptWithReason(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC)
	rec := failedRecord(uniqueRunID(t), now)
	if _, err := db.Record(ctx, rec, nil); err != nil {
		t.Fatal(err)
	}
	changed := rec
	changed.Attempts = append([]AttemptRow(nil), rec.Attempts...)
	changed.Attempts[0].Classification = "timed_out"
	// The commit check runs only once every statement has succeeded.
	checks := 0
	_, err := db.Record(ctx, changed, func(context.Context) error { checks++; return nil })
	if err == nil || Reason(err) != "attempt_identity_conflict" || err.Error() != "stage attempt codexattempt0001 already exists with a different identity" || checks != 0 {
		t.Fatalf("attempt conflict err=%v reason=%q checks=%d", err, Reason(err), checks)
	}
}

func TestRecordRejectsDifferentGitHubReviewForSameRun(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC)
	runID := uniqueRunID(t)
	first := successfulRecord(runID, "codexattempt0001", "aggregatenorm000", uniqueReviewID(), now)
	if _, err := db.Record(ctx, first, nil); err != nil {
		t.Fatal(err)
	}
	second := successfulRecord(runID, "codexattempt0001", "aggregatenorm000", *first.Run.GitHubReviewID+1, now)
	_, err := db.Record(ctx, second, nil)
	if err == nil || Reason(err) != "github_identity_conflict" || err.Error() != "review run already has a different GitHub identity" {
		t.Fatalf("different review err=%v reason=%q", err, Reason(err))
	}
	stored, err := db.ExistingPublication(ctx, runID)
	if err != nil || stored == nil || stored.ReviewID != *first.Run.GitHubReviewID || stored.URL != first.Run.GitHubReviewURL {
		t.Fatalf("stored publication changed: %+v err=%v", stored, err)
	}
}

func TestRecordPreservesUsageLimitClassification(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	rec := failedRecord(uniqueRunID(t), time.Now().UTC().Truncate(time.Second))
	rec.Attempts[0].Classification = "usage_limit"
	if _, err := db.Record(ctx, rec, nil); err != nil {
		t.Fatal(err)
	}
	var class string
	if err := db.pool.QueryRow(ctx, "SELECT classification FROM stage_attempts WHERE run_id=$1 AND scope='codex'", rec.Run.RunID).Scan(&class); err != nil || class != "usage_limit" {
		t.Fatalf("class=%s err=%v", class, err)
	}
}

func TestRecordPersistsDistinctReviewerInstances(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 16, 4, 0, 0, 0, time.UTC)
	runID := uniqueRunID(t)
	rec := failedRecord(runID, now)

	rec.Run.SelectedReviewers = []string{"opus-low", "opus-medium"}
	rec.Attempts = []AttemptRow{
		failedAttempt(runID, "claude", "claudeattempt001", strings.Repeat("d", 64), now),
		failedAttempt(runID, "claude", "claudeattempt002", strings.Repeat("e", 64), now),
	}
	rec.Attempts[0].ReviewerID = "opus-low"
	rec.Attempts[1].ReviewerID = "opus-medium"
	if _, err := db.Record(ctx, rec, nil); err != nil {
		t.Fatal(err)
	}
	var reviewers []string
	if err := db.pool.QueryRow(ctx, "SELECT selected_reviewers FROM review_runs WHERE run_id=$1", runID).Scan(&reviewers); err != nil {
		t.Fatal(err)
	}
	if strings.Join(reviewers, ",") != "opus-low,opus-medium" {
		t.Fatalf("selected_reviewers=%v", reviewers)
	}
	rows, err := db.pool.Query(ctx, "SELECT attempt_id, scope, reviewer_id FROM stage_attempts WHERE run_id=$1 ORDER BY attempt_id", runID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var attemptID, scope, reviewerID string
		if err := rows.Scan(&attemptID, &scope, &reviewerID); err != nil {
			t.Fatal(err)
		}
		if scope != "claude" {
			t.Fatalf("scope=%s", scope)
		}
		got[attemptID] = reviewerID
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if got["claudeattempt001"] != "opus-low" || got["claudeattempt002"] != "opus-medium" {
		t.Fatalf("reviewer ids=%v", got)
	}
}

func TestRecordRollsBackWhenLaterRowConflicts(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC)
	runID := uniqueRunID(t)
	rec := successfulRecord(runID, "codexattempt0001", "codexnormal00001", uniqueReviewID(), now)
	rec.Attempts[1].ReviewerID = "codex"
	_, err := db.Record(ctx, rec, nil)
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

func TestRepeatedPublicationPreservesPublicationAndAttempts(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC)
	runID := uniqueRunID(t)
	reviewID := uniqueReviewID()
	first := successfulRecord(runID, "codexattempt0001", "aggregatenorm000", reviewID, now)
	recorded, err := db.Record(ctx, first, nil)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := db.ExistingPublication(ctx, runID)
	if err != nil || pub == nil || pub.ReviewID != reviewID || pub.Commit != first.Run.HeadCommit || pub.Login != "publisher" {
		t.Fatalf("publication=%+v err=%v", pub, err)
	}

	// Retrying Publish does not rerun providers or change attempt times.
	second := first
	second.Run.PublishCompletedAt = now.Add(time.Minute)
	second.Run.GitHubReviewURL = "https://example.invalid/changed"
	second.Run.PublisherLogin = "different-publisher"
	retried, err := db.Record(ctx, second, nil)
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := db.ExistingPublication(ctx, runID)
	if err != nil || replayed == nil || *replayed != *pub {
		t.Fatalf("retry changed publication: before=%+v after=%+v err=%v", pub, replayed, err)
	}
	var publishCompletedAt time.Time
	if err := db.pool.QueryRow(ctx, "SELECT finalized_at FROM review_runs WHERE run_id = $1", runID).Scan(&publishCompletedAt); err != nil {
		t.Fatal(err)
	}
	if !publishCompletedAt.Equal(now) {
		t.Fatalf("retry changed original Publish time: got=%s want=%s", publishCompletedAt, now)
	}
	for _, got := range []RecordedPublication{recorded, retried} {
		if got.Publication == nil || *got.Publication != *pub || !got.FinalizedAt.Equal(publishCompletedAt) {
			t.Fatalf("returned publication=%+v time=%s, want %+v at %s", got.Publication, got.FinalizedAt, pub, publishCompletedAt)
		}
	}
	var attempts int
	if err := db.pool.QueryRow(ctx, "SELECT count(*) FROM stage_attempts WHERE run_id = $1", runID).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 {
		t.Fatalf("attempts=%d", attempts)
	}
}

func TestAllFailedRetryCannotCommitOverPublishedRun(t *testing.T) {
	db := openTestDB(t)
	ctx := t.Context()
	now := time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC)
	runID, reviewID := uniqueRunID(t), uniqueReviewID()
	first := successfulRecord(runID, "codexattempt0001", "aggregatenorm000", reviewID, now)
	if _, err := db.Record(ctx, first, nil); err != nil {
		t.Fatal(err)
	}
	failed := failedRecord(runID, now)
	failed.Run.SelectedReviewers = first.Run.SelectedReviewers
	failed.Run.PublishCompletedAt = now.Add(time.Hour)
	failed.Attempts = []AttemptRow{failedAttempt(runID, "codex", "codexattempt0002", strings.Repeat("f", 64), now)}
	got, err := db.Record(ctx, failed, func(context.Context) error {
		t.Error("check ran despite the invalid history update")
		return nil
	})
	if SQLState(err) != "23514" || got.Publication != nil || !got.FinalizedAt.IsZero() {
		t.Fatalf("all-failed retry returned %+v, err=%v", got, err)
	}
	var storedID int64
	var finalizedAt time.Time
	var attempts int
	err = db.pool.QueryRow(ctx, `
SELECT github_review_id, finalized_at, (SELECT count(*) FROM stage_attempts WHERE run_id = $1)
  FROM review_runs WHERE run_id = $1`, runID).Scan(&storedID, &finalizedAt, &attempts)
	if err != nil || storedID != reviewID || !finalizedAt.Equal(now) || attempts != 2 {
		t.Fatalf("published history after retry: ID=%d finalized_at=%s attempts=%d err=%v", storedID, finalizedAt, attempts, err)
	}
}

func TestGitHubReviewIdentityIsUniquePerRun(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC)
	runID := uniqueRunID(t)
	reviewID := uniqueReviewID()
	first := successfulRecord(runID, "codexattempt0001", "aggregatenorm000", reviewID, now)
	if _, err := db.Record(ctx, first, nil); err != nil {
		t.Fatal(err)
	}
	other := successfulRecord(uniqueRunID(t), "codexattempt0001", "aggregatenorm000", reviewID, now)
	if _, err := db.Record(ctx, other, nil); err == nil || !strings.Contains(err.Error(), "review_runs_github_review_id_uidx") || Reason(err) != "unique_violation" || SQLState(err) != "23505" {
		t.Fatalf("duplicate publication error=%v reason=%q", err, Reason(err))
	}
}

func TestURLFromEnvUsesOnlyMARDatabaseURL(t *testing.T) {
	t.Setenv("MAR_DATABASE_URL", "postgres://mar:mar@127.0.0.1:5432/mar?sslmode=disable")
	t.Setenv("DATABASE_URL", "postgres://other")
	if URLFromEnv() != "postgres://mar:mar@127.0.0.1:5432/mar?sslmode=disable" {
		t.Fatalf("url=%s", URLFromEnv())
	}
}

func TestRecordPersistsMuseAttempts(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	for _, outcome := range []string{"success", "failed"} {
		t.Run(outcome, func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Second)
			rec := successfulRecord(uniqueRunID(t), "museattempt00001", "aggregatenorm000", uniqueReviewID(), now)
			rec.Run.SelectedReviewers = []string{"muse"}
			rec.Attempts[0].Scope, rec.Attempts[0].ReviewerID = "muse", "muse"
			rec.Attempts[0].ManifestPath = "review/muse/muse/museattempt00001/result.json.gz"
			if outcome == "failed" {
				rec.Run = baseRun(rec.Run.RunID, now)
				rec.Run.SelectedReviewers = []string{"muse"}
				rec.Attempts = []AttemptRow{failedAttempt(rec.Run.RunID, "muse", "museattempt00001", strings.Repeat("d", 64), now)}
			}
			for i := 0; i < 2; i++ {
				if _, err := db.Record(ctx, rec, nil); err != nil {
					t.Fatal(err)
				}
			}
			var scope, reviewerID, storedOutcome string
			if err := db.pool.QueryRow(ctx, "SELECT scope, reviewer_id, outcome FROM stage_attempts WHERE run_id=$1 AND stage='provider'", rec.Run.RunID).Scan(&scope, &reviewerID, &storedOutcome); err != nil {
				t.Fatal(err)
			}
			if scope != "muse" || reviewerID != "muse" || storedOutcome != outcome {
				t.Fatalf("stored attempt: scope=%s reviewer=%s outcome=%s", scope, reviewerID, storedOutcome)
			}
		})
	}
}

// Open pings the database and applies the idempotent schema.
func Open(ctx context.Context, databaseURL string) (*DB, error) {
	cfg, err := parseConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	db, _, err := openConfig(ctx, cfg)
	return db, err
}
