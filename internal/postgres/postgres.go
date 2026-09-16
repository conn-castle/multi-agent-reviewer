package postgres

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DatabaseURLEnv is the only local database credential input.
const DatabaseURLEnv = "MAR_DATABASE_URL"

const (
	schemaLockKey1      int64 = 1296384593
	schemaLockKey2      int64 = 1
	defaultMaxConns           = 4
	defaultIdleLifetime       = 30 * time.Second
)

//go:embed schema.sql
var schemaSQL string

// URLFromEnv returns MAR_DATABASE_URL without logging it.
func URLFromEnv() string {
	return strings.TrimSpace(os.Getenv(DatabaseURLEnv))
}

// DB is a PostgreSQL pool used only by trusted code.
type DB struct {
	pool *pgxpool.Pool
}

const (
	resumeRetry  = 5 * time.Second
	resumeBudget = 2 * time.Minute
)

// OpenWithResume retries ordinary Aurora resume delays, then opens a pool.
func OpenWithResume(ctx context.Context, databaseURL string) (*DB, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, err := parseConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(resumeBudget)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	var last error
	for {
		if !time.Now().Before(deadline) {
			break
		}
		attemptCtx, cancel := context.WithDeadline(ctx, deadline)
		db, retryable, err := openConfig(attemptCtx, cfg)
		cancel()
		if err == nil {
			return db, nil
		}
		last = err
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !retryable {
			return nil, err
		}
		if !time.Now().Add(resumeRetry).Before(deadline) {
			break
		}
		timer := time.NewTimer(resumeRetry)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if last == nil {
		last = fmt.Errorf("database connection failed")
	}
	return nil, last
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

func parseConfig(databaseURL string) (*pgxpool.Config, error) {
	if strings.TrimSpace(databaseURL) == "" {
		return nil, fmt.Errorf("database URL is not configured")
	}
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("database URL is invalid")
	}
	cfg.MinConns = 0
	cfg.MaxConns = defaultMaxConns
	cfg.MaxConnIdleTime = defaultIdleLifetime
	cfg.MaxConnLifetime = 5 * time.Minute
	return cfg, nil
}

type dbError struct {
	pgError *pgconn.PgError
}

func (e *dbError) Error() string {
	return "database connection failed"
}

func (e *dbError) Unwrap() error {
	if e.pgError != nil {
		return e.pgError
	}
	return nil
}

func sanitizeConnectionError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return &dbError{pgError: pgErr}
	}
	return fmt.Errorf("database connection failed")
}

func openConfig(ctx context.Context, cfg *pgxpool.Config) (*DB, bool, error) {
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, isRetryableDatabaseError(err), sanitizeConnectionError(err)
	}
	db := &DB{pool: pool}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, isRetryableDatabaseError(err), sanitizeConnectionError(err)
	}
	if err := db.migrate(ctx); err != nil {
		pool.Close()
		return nil, false, err
	}
	return db, false, nil
}

func isRetryableDatabaseError(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "57P01", "57P02", "57P03": // admin_shutdown, crash_shutdown, cannot_connect_now
			return true
		case "53300": // too_many_connections
			return true
		default:
			if strings.HasPrefix(pgErr.Code, "08") { // Class 08: Connection Exception
				return true
			}
			return false
		}
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return dnsErr.IsTimeout || dnsErr.IsTemporary
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var syscallErr syscall.Errno
	if errors.As(err, &syscallErr) {
		switch syscallErr {
		case syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.ETIMEDOUT, syscall.EPIPE:
			return true
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	return false
}

func (db *DB) migrate(ctx context.Context) error {
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("database schema could not be applied")
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2)", schemaLockKey1, schemaLockKey2); err != nil {
		return fmt.Errorf("database schema could not be applied")
	}
	if err := rejectStaleSchema(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, schemaSQL); err != nil {
		return fmt.Errorf("database schema could not be applied")
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("database schema could not be applied")
	}
	return nil
}

func rejectStaleSchema(ctx context.Context, tx pgx.Tx) error {
	var stale bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('provider_reviews') IS NOT NULL`).Scan(&stale); err != nil {
		return fmt.Errorf("database schema could not be applied")
	}
	if stale {
		return fmt.Errorf("database schema is stale; point MAR_DATABASE_URL at a fresh database in the existing PostgreSQL container (see docs/agent-layer/COMMANDS.md)")
	}
	var missingTerminal bool
	if err := tx.QueryRow(ctx, `
SELECT to_regclass('review_runs') IS NOT NULL
   AND NOT EXISTS (
        SELECT 1 FROM pg_attribute
         WHERE attrelid = to_regclass('review_runs')
           AND attname = 'github_review_id'
           AND attnum > 0
           AND NOT attisdropped
   )`).Scan(&missingTerminal); err != nil {
		return fmt.Errorf("database schema could not be applied")
	}
	if missingTerminal {
		return fmt.Errorf("database schema is stale; point MAR_DATABASE_URL at a fresh database in the existing PostgreSQL container (see docs/agent-layer/COMMANDS.md)")
	}
	return nil
}

// Close releases pool connections.
func (db *DB) Close() {
	if db != nil && db.pool != nil {
		db.pool.Close()
	}
}

// Publication is a stored GitHub review identity.
type Publication struct {
	ReviewID int64
	URL      string
	Commit   string
	Login    string
}

// RunRow is immutable run identity plus the run-scoped terminal outcome.
type RunRow struct {
	RunID                       string
	RepositoryOwner             string
	RepositoryName              string
	RepositoryID                int64
	PullRequest                 int64
	BaseCommit                  string
	HeadCommit                  string
	MergeBaseCommit             string
	SelectedProviders           []string
	SelectedReviewers           []string
	PreparedAt                  time.Time
	RunManifestPath             string
	RunManifestSize             int64
	RunManifestSHA256           string
	NormalizationAttemptID      string
	NormalizationOutcome        string
	NormalizationClassification string
	GitHubReviewID              *int64
	GitHubReviewURL             string
	GitHubReviewCommit          string
	PublisherLogin              string
	FinalizedAt                 time.Time
}

// AttemptRow is one append-only stage_attempts record.
type AttemptRow struct {
	RunID           string
	Scope           string
	ReviewerID      string
	Stage           string
	AttemptID       string
	Outcome         string
	Classification  string
	Model           string
	Reasoning       string
	StartedAt       time.Time
	CompletedAt     time.Time
	ElapsedMS       int64
	ManifestPath    string
	ManifestSize    int64
	ManifestSHA256  string
	RetainedPath    string
	RetainedSize    *int64
	RetainedSHA256  string
	DiscardedSHA256 string
	DiscardedReason string
}

// Record is one finalizer transaction.
type Record struct {
	Run      RunRow
	Attempts []AttemptRow
}

// ExistingPublication returns a stored GitHub review identity, if any.
func (db *DB) ExistingPublication(ctx context.Context, runID string) (*Publication, error) {
	var pub Publication
	err := db.pool.QueryRow(ctx, `
SELECT github_review_id, github_review_url, github_review_commit, publisher_login
  FROM review_runs
 WHERE run_id = $1 AND github_review_id IS NOT NULL`,
		runID,
	).Scan(&pub.ReviewID, &pub.URL, &pub.Commit, &pub.Login)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, databaseError("review run could not be read", err)
	}
	return &pub, nil
}

// Record inserts or verifies one run and every attempt in one transaction.
func (db *DB) Record(ctx context.Context, rec Record) error {
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return databaseError("database transaction could not start", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := insertOrVerifyRun(ctx, tx, rec.Run); err != nil {
		return err
	}
	for _, attempt := range rec.Attempts {
		if err := insertOrVerifyAttempt(ctx, tx, attempt); err != nil {
			return err
		}
	}
	if err := updateRunOutcome(ctx, tx, rec.Run); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return databaseError("database transaction could not commit", err)
	}
	return nil
}

func insertOrVerifyRun(ctx context.Context, tx pgx.Tx, run RunRow) error {
	_, err := tx.Exec(ctx, `
INSERT INTO review_runs (
    run_id, repository_owner, repository_name, repository_id, pull_request,
    base_commit, head_commit, merge_base_commit, selected_providers, selected_reviewers, prepared_at,
    run_manifest_path, run_manifest_size_bytes, run_manifest_sha256
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
ON CONFLICT (run_id) DO NOTHING`,
		run.RunID, run.RepositoryOwner, run.RepositoryName, run.RepositoryID, run.PullRequest,
		run.BaseCommit, run.HeadCommit, run.MergeBaseCommit, run.SelectedProviders, nullIfEmptyStrings(run.SelectedReviewers), run.PreparedAt,
		run.RunManifestPath, run.RunManifestSize, run.RunManifestSHA256,
	)
	if err != nil {
		return databaseError("review run could not be recorded", err)
	}
	var got RunRow
	err = tx.QueryRow(ctx, `
SELECT run_id, repository_owner, repository_name, repository_id, pull_request,
       base_commit, head_commit, merge_base_commit, selected_providers, selected_reviewers, prepared_at,
       run_manifest_path, run_manifest_size_bytes, run_manifest_sha256
  FROM review_runs WHERE run_id = $1`, run.RunID,
	).Scan(
		&got.RunID, &got.RepositoryOwner, &got.RepositoryName, &got.RepositoryID, &got.PullRequest,
		&got.BaseCommit, &got.HeadCommit, &got.MergeBaseCommit, &got.SelectedProviders, &got.SelectedReviewers, &got.PreparedAt,
		&got.RunManifestPath, &got.RunManifestSize, &got.RunManifestSHA256,
	)
	if err != nil {
		return databaseError("review run could not be read", err)
	}
	if !sameRun(got, run) {
		return fmt.Errorf("review run %s already exists with a different identity", run.RunID)
	}
	return nil
}

func insertOrVerifyAttempt(ctx context.Context, tx pgx.Tx, attempt AttemptRow) error {
	_, err := tx.Exec(ctx, `
INSERT INTO stage_attempts (
    run_id, scope, reviewer_id, stage, attempt_id, outcome, classification, model, reasoning,
    started_at, completed_at, elapsed_ms, manifest_path, manifest_size_bytes, manifest_sha256,
    retained_output_path, retained_output_size_bytes, retained_output_sha256,
    discarded_output_sha256, discarded_output_reason
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20)
ON CONFLICT (run_id, stage, attempt_id) DO NOTHING`,
		attempt.RunID, attempt.Scope, nullIfEmpty(attempt.ReviewerID), attempt.Stage, attempt.AttemptID,
		attempt.Outcome, attempt.Classification, attempt.Model, attempt.Reasoning,
		attempt.StartedAt, attempt.CompletedAt, attempt.ElapsedMS,
		attempt.ManifestPath, attempt.ManifestSize, attempt.ManifestSHA256,
		nullIfEmpty(attempt.RetainedPath), attempt.RetainedSize, nullIfEmpty(attempt.RetainedSHA256),
		nullIfEmpty(attempt.DiscardedSHA256), nullIfEmpty(attempt.DiscardedReason),
	)
	if err != nil {
		return databaseError("stage attempt could not be recorded", err)
	}
	var got AttemptRow
	var reviewerID, retainedPath, retainedSHA, discardedSHA, discardedReason *string
	err = tx.QueryRow(ctx, `
SELECT run_id, scope, reviewer_id, stage, attempt_id, outcome, classification, model, reasoning,
       started_at, completed_at, elapsed_ms, manifest_path, manifest_size_bytes, manifest_sha256,
       retained_output_path, retained_output_size_bytes, retained_output_sha256,
       discarded_output_sha256, discarded_output_reason
  FROM stage_attempts
 WHERE run_id = $1 AND stage = $2 AND attempt_id = $3`,
		attempt.RunID, attempt.Stage, attempt.AttemptID,
	).Scan(
		&got.RunID, &got.Scope, &reviewerID, &got.Stage, &got.AttemptID, &got.Outcome, &got.Classification,
		&got.Model, &got.Reasoning, &got.StartedAt, &got.CompletedAt, &got.ElapsedMS,
		&got.ManifestPath, &got.ManifestSize, &got.ManifestSHA256,
		&retainedPath, &got.RetainedSize, &retainedSHA, &discardedSHA, &discardedReason,
	)
	if err != nil {
		return databaseError("stage attempt could not be read", err)
	}
	got.ReviewerID = deref(reviewerID)
	got.RetainedPath = deref(retainedPath)
	got.RetainedSHA256 = deref(retainedSHA)
	got.DiscardedSHA256 = deref(discardedSHA)
	got.DiscardedReason = deref(discardedReason)
	if !sameAttempt(got, attempt) {
		return fmt.Errorf("stage attempt %s already exists with a different identity", attempt.AttemptID)
	}
	return nil
}

func updateRunOutcome(ctx context.Context, tx pgx.Tx, run RunRow) error {
	existing, err := selectRun(ctx, tx, run.RunID)
	if err != nil {
		return err
	}
	if existing.GitHubReviewID != nil {
		if run.GitHubReviewID != nil && *run.GitHubReviewID != *existing.GitHubReviewID {
			return fmt.Errorf("review run already has a different GitHub identity")
		}
		run.GitHubReviewID = existing.GitHubReviewID
		run.GitHubReviewURL = existing.GitHubReviewURL
		run.GitHubReviewCommit = existing.GitHubReviewCommit
		run.PublisherLogin = existing.PublisherLogin
		if !existing.FinalizedAt.IsZero() {
			run.FinalizedAt = existing.FinalizedAt
		}
	}
	tag, err := tx.Exec(ctx, `
UPDATE review_runs SET
    normalization_attempt_id = $2,
    normalization_outcome = $3,
    normalization_classification = $4,
    github_review_id = $5,
    github_review_url = $6,
    github_review_commit = $7,
    publisher_login = $8,
    finalized_at = $9
 WHERE run_id = $1
   AND (github_review_id IS NULL OR github_review_id IS NOT DISTINCT FROM $5)`,
		run.RunID,
		nullIfEmpty(run.NormalizationAttemptID), nullIfEmpty(run.NormalizationOutcome),
		nullIfEmpty(run.NormalizationClassification),
		run.GitHubReviewID, nullIfEmpty(run.GitHubReviewURL), nullIfEmpty(run.GitHubReviewCommit),
		nullIfEmpty(run.PublisherLogin), run.FinalizedAt,
	)
	if err != nil {
		return databaseError("review run could not be updated", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("review run could not be updated")
	}
	return nil
}

func selectRun(ctx context.Context, tx pgx.Tx, runID string) (RunRow, error) {
	var row RunRow
	var normID, normOutcome, normClass, url, commit, login *string
	var finalized *time.Time
	err := tx.QueryRow(ctx, `
SELECT run_id, repository_owner, repository_name, repository_id, pull_request,
       base_commit, head_commit, merge_base_commit, selected_providers, prepared_at,
       run_manifest_path, run_manifest_size_bytes, run_manifest_sha256,
       normalization_attempt_id, normalization_outcome, normalization_classification,
       github_review_id, github_review_url, github_review_commit, publisher_login, finalized_at
  FROM review_runs WHERE run_id = $1`, runID,
	).Scan(
		&row.RunID, &row.RepositoryOwner, &row.RepositoryName, &row.RepositoryID, &row.PullRequest,
		&row.BaseCommit, &row.HeadCommit, &row.MergeBaseCommit, &row.SelectedProviders, &row.PreparedAt,
		&row.RunManifestPath, &row.RunManifestSize, &row.RunManifestSHA256,
		&normID, &normOutcome, &normClass, &row.GitHubReviewID, &url, &commit, &login, &finalized,
	)
	if err != nil {
		return RunRow{}, databaseError("review run could not be read", err)
	}
	row.NormalizationAttemptID = deref(normID)
	row.NormalizationOutcome = deref(normOutcome)
	row.NormalizationClassification = deref(normClass)
	row.GitHubReviewURL = deref(url)
	row.GitHubReviewCommit = deref(commit)
	row.PublisherLogin = deref(login)
	if finalized != nil {
		row.FinalizedAt = *finalized
	}
	return row, nil
}

func sameRun(got, want RunRow) bool {
	if got.RunID != want.RunID ||
		got.RepositoryOwner != want.RepositoryOwner ||
		got.RepositoryName != want.RepositoryName ||
		got.RepositoryID != want.RepositoryID ||
		got.PullRequest != want.PullRequest ||
		got.BaseCommit != want.BaseCommit ||
		got.HeadCommit != want.HeadCommit ||
		got.MergeBaseCommit != want.MergeBaseCommit ||
		!got.PreparedAt.Equal(want.PreparedAt) ||
		got.RunManifestPath != want.RunManifestPath ||
		got.RunManifestSize != want.RunManifestSize ||
		got.RunManifestSHA256 != want.RunManifestSHA256 {
		return false
	}
	if !sameStrings(got.SelectedProviders, want.SelectedProviders) {
		return false
	}
	return sameStrings(reviewerRoster(got.SelectedReviewers, got.SelectedProviders), reviewerRoster(want.SelectedReviewers, want.SelectedProviders))
}

func sameAttempt(got, want AttemptRow) bool {
	if got.RunID != want.RunID ||
		got.Scope != want.Scope ||
		attemptReviewerID(got) != attemptReviewerID(want) ||
		got.Stage != want.Stage ||
		got.AttemptID != want.AttemptID ||
		got.Outcome != want.Outcome ||
		got.Classification != want.Classification ||
		got.Model != want.Model ||
		got.Reasoning != want.Reasoning ||
		!got.StartedAt.Equal(want.StartedAt) ||
		!got.CompletedAt.Equal(want.CompletedAt) ||
		got.ElapsedMS != want.ElapsedMS ||
		got.ManifestPath != want.ManifestPath ||
		got.ManifestSize != want.ManifestSize ||
		got.ManifestSHA256 != want.ManifestSHA256 ||
		got.RetainedPath != want.RetainedPath ||
		got.RetainedSHA256 != want.RetainedSHA256 ||
		got.DiscardedSHA256 != want.DiscardedSHA256 ||
		got.DiscardedReason != want.DiscardedReason {
		return false
	}
	return sameInt64Ptr(got.RetainedSize, want.RetainedSize)
}

func sameInt64Ptr(a, b *int64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func nullIfEmpty(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func nullIfEmptyStrings(values []string) any {
	if len(values) == 0 {
		return nil
	}
	return values
}

func sameStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func reviewerRoster(reviewers, providers []string) []string {
	if len(reviewers) > 0 {
		return reviewers
	}
	return providers
}

func attemptReviewerID(row AttemptRow) string {
	if row.ReviewerID != "" {
		return row.ReviewerID
	}
	if row.Stage == "provider" {
		return row.Scope
	}
	return ""
}

func deref(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func databaseError(action string, err error) error {
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("%s: %w", action, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s: %w", action, context.DeadlineExceeded)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return fmt.Errorf("%s", action)
	}
	if pgErr.ConstraintName != "" {
		return fmt.Errorf("%s (SQLSTATE %s, constraint %s)", action, pgErr.Code, pgErr.ConstraintName)
	}
	return fmt.Errorf("%s (SQLSTATE %s)", action, pgErr.Code)
}
