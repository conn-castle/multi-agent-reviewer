package postgres

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"strings"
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

// Open pings the database and applies the idempotent schema.
func Open(ctx context.Context, databaseURL string) (*DB, error) {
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
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("database connection failed")
	}
	db := &DB{pool: pool}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("database connection failed")
	}
	if err := db.migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return db, nil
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
	if _, err := tx.Exec(ctx, schemaSQL); err != nil {
		return fmt.Errorf("database schema could not be applied")
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("database schema could not be applied")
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

// RunRow is the immutable review_runs identity.
type RunRow struct {
	RunID             string
	RepositoryOwner   string
	RepositoryName    string
	RepositoryID      int64
	PullRequest       int64
	BaseCommit        string
	HeadCommit        string
	MergeBaseCommit   string
	SelectedProviders []string
	PreparedAt        time.Time
	RunManifestPath   string
	RunManifestSize   int64
	RunManifestSHA256 string
}

// AttemptRow is one append-only stage_attempts record.
type AttemptRow struct {
	RunID           string
	Provider        string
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

// ProviderRow is the current terminal provider_reviews row.
type ProviderRow struct {
	RunID                       string
	Provider                    string
	ProviderAttemptID           string
	ProviderOutcome             string
	ProviderClassification      string
	NormalizationAttemptID      string
	NormalizationOutcome        string
	NormalizationClassification string
	ReviewedCommit              string
	GitHubReviewID              *int64
	GitHubReviewURL             string
	GitHubReviewCommit          string
	PublisherLogin              string
	FinalizedAt                 time.Time
}

// Record is one finalizer transaction.
type Record struct {
	Run      RunRow
	Attempts []AttemptRow
	Provider ProviderRow
}

// ExistingPublication returns a stored GitHub review identity, if any.
func (db *DB) ExistingPublication(ctx context.Context, runID, provider string) (*Publication, error) {
	var pub Publication
	err := db.pool.QueryRow(ctx, `
SELECT github_review_id, github_review_url, github_review_commit, publisher_login
  FROM provider_reviews
 WHERE run_id = $1 AND provider = $2 AND github_review_id IS NOT NULL`,
		runID, provider,
	).Scan(&pub.ReviewID, &pub.URL, &pub.Commit, &pub.Login)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("provider review could not be read")
	}
	return &pub, nil
}

// Record inserts or verifies one run, its attempts, and the terminal provider row.
func (db *DB) Record(ctx context.Context, rec Record) error {
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("database transaction could not start")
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
	if err := upsertProvider(ctx, tx, rec.Provider); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("database transaction could not commit")
	}
	return nil
}

func insertOrVerifyRun(ctx context.Context, tx pgx.Tx, run RunRow) error {
	_, err := tx.Exec(ctx, `
INSERT INTO review_runs (
    run_id, repository_owner, repository_name, repository_id, pull_request,
    base_commit, head_commit, merge_base_commit, selected_providers, prepared_at,
    run_manifest_path, run_manifest_size_bytes, run_manifest_sha256
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
ON CONFLICT (run_id) DO NOTHING`,
		run.RunID, run.RepositoryOwner, run.RepositoryName, run.RepositoryID, run.PullRequest,
		run.BaseCommit, run.HeadCommit, run.MergeBaseCommit, run.SelectedProviders, run.PreparedAt,
		run.RunManifestPath, run.RunManifestSize, run.RunManifestSHA256,
	)
	if err != nil {
		return databaseError("review run could not be recorded", err)
	}
	var got RunRow
	err = tx.QueryRow(ctx, `
SELECT run_id, repository_owner, repository_name, repository_id, pull_request,
       base_commit, head_commit, merge_base_commit, selected_providers, prepared_at,
       run_manifest_path, run_manifest_size_bytes, run_manifest_sha256
  FROM review_runs WHERE run_id = $1`, run.RunID,
	).Scan(
		&got.RunID, &got.RepositoryOwner, &got.RepositoryName, &got.RepositoryID, &got.PullRequest,
		&got.BaseCommit, &got.HeadCommit, &got.MergeBaseCommit, &got.SelectedProviders, &got.PreparedAt,
		&got.RunManifestPath, &got.RunManifestSize, &got.RunManifestSHA256,
	)
	if err != nil {
		return fmt.Errorf("review run could not be read")
	}
	if !sameRun(got, run) {
		return fmt.Errorf("review run %s already exists with a different identity", run.RunID)
	}
	return nil
}

func insertOrVerifyAttempt(ctx context.Context, tx pgx.Tx, attempt AttemptRow) error {
	_, err := tx.Exec(ctx, `
INSERT INTO stage_attempts (
    run_id, provider, stage, attempt_id, outcome, classification, model, reasoning,
    started_at, completed_at, elapsed_ms, manifest_path, manifest_size_bytes, manifest_sha256,
    retained_output_path, retained_output_size_bytes, retained_output_sha256,
    discarded_output_sha256, discarded_output_reason
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)
ON CONFLICT (run_id, provider, stage, attempt_id) DO NOTHING`,
		attempt.RunID, attempt.Provider, attempt.Stage, attempt.AttemptID,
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
	var retainedPath, retainedSHA, discardedSHA, discardedReason *string
	err = tx.QueryRow(ctx, `
SELECT run_id, provider, stage, attempt_id, outcome, classification, model, reasoning,
       started_at, completed_at, elapsed_ms, manifest_path, manifest_size_bytes, manifest_sha256,
       retained_output_path, retained_output_size_bytes, retained_output_sha256,
       discarded_output_sha256, discarded_output_reason
  FROM stage_attempts
 WHERE run_id = $1 AND provider = $2 AND stage = $3 AND attempt_id = $4`,
		attempt.RunID, attempt.Provider, attempt.Stage, attempt.AttemptID,
	).Scan(
		&got.RunID, &got.Provider, &got.Stage, &got.AttemptID, &got.Outcome, &got.Classification,
		&got.Model, &got.Reasoning, &got.StartedAt, &got.CompletedAt, &got.ElapsedMS,
		&got.ManifestPath, &got.ManifestSize, &got.ManifestSHA256,
		&retainedPath, &got.RetainedSize, &retainedSHA, &discardedSHA, &discardedReason,
	)
	if err != nil {
		return fmt.Errorf("stage attempt could not be read")
	}
	got.RetainedPath = deref(retainedPath)
	got.RetainedSHA256 = deref(retainedSHA)
	got.DiscardedSHA256 = deref(discardedSHA)
	got.DiscardedReason = deref(discardedReason)
	if !sameAttempt(got, attempt) {
		return fmt.Errorf("stage attempt %s already exists with a different identity", attempt.AttemptID)
	}
	return nil
}

func upsertProvider(ctx context.Context, tx pgx.Tx, row ProviderRow) error {
	tag, err := tx.Exec(ctx, `
INSERT INTO provider_reviews (
    run_id, provider, provider_attempt_id, provider_outcome, provider_classification,
    normalization_attempt_id, normalization_outcome, normalization_classification,
    reviewed_commit, github_review_id, github_review_url, github_review_commit,
    publisher_login, finalized_at
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
ON CONFLICT (run_id, provider) DO NOTHING`,
		row.RunID, row.Provider, row.ProviderAttemptID, row.ProviderOutcome, row.ProviderClassification,
		nullIfEmpty(row.NormalizationAttemptID), nullIfEmpty(row.NormalizationOutcome),
		nullIfEmpty(row.NormalizationClassification), row.ReviewedCommit,
		row.GitHubReviewID, nullIfEmpty(row.GitHubReviewURL), nullIfEmpty(row.GitHubReviewCommit),
		nullIfEmpty(row.PublisherLogin), row.FinalizedAt,
	)
	if err != nil {
		return databaseError("provider review could not be recorded", err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	existing, err := selectProvider(ctx, tx, row.RunID, row.Provider)
	if err != nil {
		return err
	}
	if existing.ReviewedCommit != row.ReviewedCommit {
		return fmt.Errorf("provider review already exists with a different reviewed commit")
	}
	if existing.GitHubReviewID != nil {
		if row.GitHubReviewID != nil && *row.GitHubReviewID != *existing.GitHubReviewID {
			return fmt.Errorf("provider review already has a different GitHub identity")
		}
		row.GitHubReviewID = existing.GitHubReviewID
		row.GitHubReviewURL = existing.GitHubReviewURL
		row.GitHubReviewCommit = existing.GitHubReviewCommit
		row.PublisherLogin = existing.PublisherLogin
	}
	tag, err = tx.Exec(ctx, `
UPDATE provider_reviews SET
    provider_attempt_id = $3,
    provider_outcome = $4,
    provider_classification = $5,
    normalization_attempt_id = $6,
    normalization_outcome = $7,
    normalization_classification = $8,
    github_review_id = $9,
    github_review_url = $10,
    github_review_commit = $11,
    publisher_login = $12,
    finalized_at = $13
 WHERE run_id = $1 AND provider = $2
   AND reviewed_commit = $14
   AND (github_review_id IS NULL OR github_review_id = $9)`,
		row.RunID, row.Provider, row.ProviderAttemptID, row.ProviderOutcome, row.ProviderClassification,
		nullIfEmpty(row.NormalizationAttemptID), nullIfEmpty(row.NormalizationOutcome),
		nullIfEmpty(row.NormalizationClassification),
		row.GitHubReviewID, nullIfEmpty(row.GitHubReviewURL), nullIfEmpty(row.GitHubReviewCommit),
		nullIfEmpty(row.PublisherLogin), row.FinalizedAt, row.ReviewedCommit,
	)
	if err != nil {
		return databaseError("provider review could not be updated", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("provider review could not be updated")
	}
	return nil
}

func selectProvider(ctx context.Context, tx pgx.Tx, runID, provider string) (ProviderRow, error) {
	var row ProviderRow
	var normID, normOutcome, normClass, url, commit, login *string
	err := tx.QueryRow(ctx, `
SELECT run_id, provider, provider_attempt_id, provider_outcome, provider_classification,
       normalization_attempt_id, normalization_outcome, normalization_classification,
       reviewed_commit, github_review_id, github_review_url, github_review_commit,
       publisher_login, finalized_at
  FROM provider_reviews WHERE run_id = $1 AND provider = $2`,
		runID, provider,
	).Scan(
		&row.RunID, &row.Provider, &row.ProviderAttemptID, &row.ProviderOutcome, &row.ProviderClassification,
		&normID, &normOutcome, &normClass, &row.ReviewedCommit, &row.GitHubReviewID,
		&url, &commit, &login, &row.FinalizedAt,
	)
	if err != nil {
		return ProviderRow{}, fmt.Errorf("provider review could not be read")
	}
	row.NormalizationAttemptID = deref(normID)
	row.NormalizationOutcome = deref(normOutcome)
	row.NormalizationClassification = deref(normClass)
	row.GitHubReviewURL = deref(url)
	row.GitHubReviewCommit = deref(commit)
	row.PublisherLogin = deref(login)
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
	if len(got.SelectedProviders) != len(want.SelectedProviders) {
		return false
	}
	for i := range got.SelectedProviders {
		if got.SelectedProviders[i] != want.SelectedProviders[i] {
			return false
		}
	}
	return true
}

func sameAttempt(got, want AttemptRow) bool {
	if got.RunID != want.RunID ||
		got.Provider != want.Provider ||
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

func deref(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func databaseError(action string, err error) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return fmt.Errorf("%s", action)
	}
	if pgErr.ConstraintName != "" {
		return fmt.Errorf("%s (SQLSTATE %s, constraint %s)", action, pgErr.Code, pgErr.ConstraintName)
	}
	return fmt.Errorf("%s (SQLSTATE %s)", action, pgErr.Code)
}
