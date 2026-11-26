package postgres

import (
	"context"
	"crypto/tls"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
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

// resumeRetry is a variable only so tests can observe several attempts.
var resumeRetry = 5 * time.Second

const resumeBudget = 2 * time.Minute

// OpenWithResume retries ordinary Aurora resume delays, then opens a pool.
// A failed attempt logs operation_failed when another attempt is scheduled.
// A resume that fails for good ends with one database_connect_attempt_failed
// (retry=false) for its last attempt, including when that attempt's announced
// retry never runs because ctx ends during the wait or the wait reaches the
// deadline. Both carry the attempt number, a stable reason and the SQLSTATE
// when the server answered; resume_elapsed_ms on operation_failed and
// elapsed_ms on database_connect_attempt_failed are the time since the resume
// began, not one attempt's duration. The logger carries the caller's correlation fields (nil uses slog.Default()). The
// returned error names the attempt count and the last connection cause, even
// when the stage deadline ends the resume.
func OpenWithResume(ctx context.Context, databaseURL string, log *slog.Logger) (*DB, error) {
	if log == nil {
		log = slog.Default()
	}
	if err := ctx.Err(); err != nil {
		return nil, connectionError(err)
	}
	cfg, err := parseConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	deadline := started.Add(resumeBudget)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	var last error
	// pending holds the last failed attempt's fields while its announced retry
	// has not run; giveUp writes that attempt's one terminal line.
	var pending []any
	giveUp := func(attrs []any) {
		log.WarnContext(ctx, "database_connect_attempt_failed", append(attrs, "retry", false, "elapsed_ms", time.Since(started).Milliseconds())...)
	}
	attempts := 0
	for time.Now().Before(deadline) {
		attempts++
		attemptCtx, cancel := context.WithDeadline(ctx, deadline)
		db, retryable, err := openConfig(attemptCtx, cfg)
		cancel()
		pending = nil
		if err == nil {
			if attempts > 1 {
				log.DebugContext(ctx, "database_connect_recovered", "attempt", attempts, "elapsed_ms", time.Since(started).Milliseconds())
			}
			return db, nil
		}
		last = err
		retry := retryable && ctx.Err() == nil && time.Now().Add(resumeRetry).Before(deadline)
		cause := logctx.CauseOf(err)
		// checkLifecycleSchema's two failures are MAR's own fixed sentences;
		// no other unauthored text is logged.
		for _, own := range []error{errSchemaNotInitialized, errSchemaIncompatible} {
			if cause.Detail == "" && errors.Is(err, own) {
				cause.Detail = own.Error()
			}
		}
		attrs := []any{"attempt", attempts, "reason", connectReason(err), cause.Attr()}
		if !retry {
			giveUp(attrs)
			break
		}
		log.DebugContext(ctx, "operation_failed", append(attrs, "operation", "database_connect", "retry", true, "resume_elapsed_ms", time.Since(started).Milliseconds())...)
		pending = attrs
		timer := time.NewTimer(resumeRetry)
		select {
		case <-ctx.Done():
			timer.Stop()
			giveUp(pending)
			return nil, resumeFailure(attempts, errors.Join(ctx.Err(), last))
		case <-timer.C:
		}
	}
	if pending != nil {
		// The wait for the announced retry reached the deadline.
		giveUp(pending)
	}
	if last == nil {
		// The deadline passed before the first attempt could start.
		if err := ctx.Err(); err != nil {
			return nil, connectionError(err)
		}
		return nil, &dbError{message: "database connection failed: no time remained to connect", reason: "timeout", cause: context.DeadlineExceeded}
	}
	if err := ctx.Err(); err != nil && !errors.Is(last, err) {
		last = errors.Join(err, last)
	} else if !time.Now().Before(deadline) && !errors.Is(last, context.DeadlineExceeded) {
		// The clock can reach the deadline before the context's timer runs;
		// the internal resume budget also expires without cancelling ctx.
		last = errors.Join(context.DeadlineExceeded, last)
	}
	return nil, resumeFailure(attempts, last)
}

// resumeFailure keeps the last attempt's MAR message and reason, adds the
// attempt count, and keeps every cause reachable through errors.Is/As.
func resumeFailure(attempts int, cause error) error {
	var last *dbError
	message, reason := "database connection failed", "connection_failed"
	if errors.As(cause, &last) {
		message, reason = last.Error(), last.reason
	}
	noun := "attempts"
	if attempts == 1 {
		noun = "attempt"
	}
	return &dbError{message: fmt.Sprintf("%s after %d %s", message, attempts, noun), reason: reason, cause: cause}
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
		return nil, &dbError{message: "database URL is not configured", reason: "configuration"}
	}
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, &dbError{message: "database URL is invalid", reason: "configuration"}
	}
	cfg.MinConns = 0
	cfg.MaxConns = defaultMaxConns
	cfg.MaxConnIdleTime = defaultIdleLifetime
	cfg.MaxConnLifetime = 5 * time.Minute
	return cfg, nil
}

// dbError is a MAR-authored database failure. Error() is only message, which
// never contains server text, connection strings or driver messages; the
// driver or network cause stays reachable through errors.Is/As (for example
// the SQLSTATE through *pgconn.PgError). reason is a stable snake_case class.
type dbError struct {
	message string
	reason  string
	cause   error
}

func (e *dbError) Error() string {
	if e.message != "" {
		return e.message
	}
	return "database connection failed"
}

func (e *dbError) Unwrap() error { return e.cause }

// AuthoredFailure marks the message as MAR-authored (see reviewer.FailureMessage).
func (e *dbError) AuthoredFailure() {}

// connectionError classifies a connection failure without copying driver text.
func connectionError(err error) error {
	reason := connectReason(err)
	message := "database connection failed (" + reason
	if code := sqlState(err); code != "" {
		message += ", SQLSTATE " + code
	}
	return &dbError{message: message + ")", reason: reason, cause: err}
}

// connectReason is a stable slug that separates server rejections from
// network, TLS and deadline failures.
func connectReason(err error) string {
	var known *dbError
	if errors.As(err, &known) && known.reason != "" {
		return known.reason
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case strings.HasPrefix(pgErr.Code, "28"):
			return "authentication_failed"
		case pgErr.Code == "3D000":
			return "database_missing"
		case strings.HasPrefix(pgErr.Code, "57P"):
			return "server_unavailable"
		case pgErr.Code == "53300":
			return "too_many_connections"
		case strings.HasPrefix(pgErr.Code, "08"):
			return "connection_exception"
		default:
			return "server_rejected"
		}
	}
	var dnsErr *net.DNSError
	var syscallErr syscall.Errno
	var netErr net.Error
	var tlsErr *tls.CertificateVerificationError
	var tlsHeader tls.RecordHeaderError
	switch {
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.As(err, &dnsErr):
		return "dns"
	case errors.As(err, &tlsErr), errors.As(err, &tlsHeader):
		return "tls"
	case errors.As(err, &syscallErr) && syscallErr == syscall.ECONNREFUSED:
		return "connection_refused"
	case errors.As(err, &syscallErr) && (syscallErr == syscall.ECONNRESET || syscallErr == syscall.EPIPE):
		return "connection_reset"
	case errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "connection_closed"
	default:
		return "connection_failed"
	}
}

func sqlState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

func openConfig(ctx context.Context, cfg *pgxpool.Config) (*DB, bool, error) {
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, isRetryableDatabaseError(err), connectionError(err)
	}
	db := &DB{pool: pool}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, isRetryableDatabaseError(err), connectionError(err)
	}
	initialize := db.initializeSchema
	if os.Getenv("MAR_LIFECYCLE_TABLE") != "" {
		initialize = db.checkLifecycleSchema
	}
	if err := initialize(ctx); err != nil {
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

func (db *DB) initializeSchema(ctx context.Context) error {
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return schemaError(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2)", schemaLockKey1, schemaLockKey2); err != nil {
		return schemaError(err)
	}
	if _, err := tx.Exec(ctx, schemaSQL); err != nil {
		return schemaError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return schemaError(err)
	}
	return nil
}

func schemaError(cause error) error {
	message := "database schema could not be applied"
	if code := sqlState(cause); code != "" {
		message += " (SQLSTATE " + code + ")"
	}
	return &dbError{message: message, reason: "schema_failed", cause: cause}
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

// RecordedPublication holds the publication values committed to review_runs.
type RecordedPublication struct {
	Publication *Publication
	FinalizedAt time.Time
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
	SelectedReviewers           []string
	PreparedAt                  time.Time
	RunManifestPath             string
	RunManifestSize             int64
	RunManifestSHA256           string
	ConsolidationAttemptID      string
	ConsolidationOutcome        string
	ConsolidationClassification string
	GitHubReviewID              *int64
	GitHubReviewURL             string
	GitHubReviewCommit          string
	PublisherLogin              string
	PublishCompletedAt          time.Time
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

// Record is one Publish transaction.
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

// Record inserts or verifies one run and every attempt in one transaction and
// returns the stored publication values after a successful COMMIT.
// beforeCommit, when set, runs after every statement and immediately before
// COMMIT; an error from it rolls the transaction back and is returned
// unchanged.
func (db *DB) Record(ctx context.Context, rec Record, beforeCommit func(context.Context) error) (RecordedPublication, error) {
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return RecordedPublication{}, databaseError("database transaction could not start", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := insertOrVerifyRun(ctx, tx, rec.Run); err != nil {
		return RecordedPublication{}, err
	}
	for _, attempt := range rec.Attempts {
		if err := insertOrVerifyAttempt(ctx, tx, attempt); err != nil {
			return RecordedPublication{}, err
		}
	}
	recorded, err := updateRunOutcome(ctx, tx, rec.Run)
	if err != nil {
		return RecordedPublication{}, err
	}
	if beforeCommit != nil {
		if err := beforeCommit(ctx); err != nil {
			return RecordedPublication{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return RecordedPublication{}, databaseError("database transaction could not commit", err)
	}
	return recorded, nil
}

func insertOrVerifyRun(ctx context.Context, tx pgx.Tx, run RunRow) error {
	_, err := tx.Exec(ctx, `
INSERT INTO review_runs (
    run_id, repository_owner, repository_name, repository_id, pull_request,
    base_commit, head_commit, merge_base_commit, selected_reviewers, prepared_at,
    run_manifest_path, run_manifest_size_bytes, run_manifest_sha256
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
ON CONFLICT (run_id) DO NOTHING`,
		run.RunID, run.RepositoryOwner, run.RepositoryName, run.RepositoryID, run.PullRequest,
		run.BaseCommit, run.HeadCommit, run.MergeBaseCommit, run.SelectedReviewers, run.PreparedAt,
		run.RunManifestPath, run.RunManifestSize, run.RunManifestSHA256,
	)
	if err != nil {
		return databaseError("review run could not be recorded", err)
	}
	var got RunRow
	err = tx.QueryRow(ctx, `
SELECT run_id, repository_owner, repository_name, repository_id, pull_request,
       base_commit, head_commit, merge_base_commit, selected_reviewers, prepared_at,
       run_manifest_path, run_manifest_size_bytes, run_manifest_sha256
  FROM review_runs WHERE run_id = $1`, run.RunID,
	).Scan(
		&got.RunID, &got.RepositoryOwner, &got.RepositoryName, &got.RepositoryID, &got.PullRequest,
		&got.BaseCommit, &got.HeadCommit, &got.MergeBaseCommit, &got.SelectedReviewers, &got.PreparedAt,
		&got.RunManifestPath, &got.RunManifestSize, &got.RunManifestSHA256,
	)
	if err != nil {
		return databaseError("review run could not be read", err)
	}
	if !sameRun(got, run) {
		return &dbError{message: fmt.Sprintf("review run %s already exists with a different identity", run.RunID), reason: "run_identity_conflict"}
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
		return &dbError{message: fmt.Sprintf("stage attempt %s already exists with a different identity", attempt.AttemptID), reason: "attempt_identity_conflict"}
	}
	return nil
}

func updateRunOutcome(ctx context.Context, tx pgx.Tx, run RunRow) (RecordedPublication, error) {
	existing, err := selectRun(ctx, tx, run.RunID)
	if err != nil {
		return RecordedPublication{}, err
	}
	if existing.GitHubReviewID != nil {
		if run.GitHubReviewID != nil && *run.GitHubReviewID != *existing.GitHubReviewID {
			return RecordedPublication{}, &dbError{message: "review run already has a different GitHub identity", reason: "github_identity_conflict"}
		}
		run.GitHubReviewID = existing.GitHubReviewID
		run.GitHubReviewURL = existing.GitHubReviewURL
		run.GitHubReviewCommit = existing.GitHubReviewCommit
		run.PublisherLogin = existing.PublisherLogin
		if !existing.PublishCompletedAt.IsZero() {
			run.PublishCompletedAt = existing.PublishCompletedAt
		}
	}
	var recorded RecordedPublication
	var id *int64
	var url, commit, login *string
	err = tx.QueryRow(ctx, `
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
   AND (github_review_id IS NULL OR github_review_id IS NOT DISTINCT FROM $5)
 RETURNING github_review_id, github_review_url, github_review_commit, publisher_login, finalized_at`,
		run.RunID,
		nullIfEmpty(run.ConsolidationAttemptID), nullIfEmpty(run.ConsolidationOutcome),
		nullIfEmpty(run.ConsolidationClassification),
		run.GitHubReviewID, nullIfEmpty(run.GitHubReviewURL), nullIfEmpty(run.GitHubReviewCommit),
		nullIfEmpty(run.PublisherLogin), run.PublishCompletedAt,
	).Scan(&id, &url, &commit, &login, &recorded.FinalizedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return RecordedPublication{}, &dbError{message: "review run could not be updated", reason: "run_update_conflict"}
	}
	if err != nil {
		return RecordedPublication{}, databaseError("review run could not be updated", err)
	}
	if id != nil {
		recorded.Publication = &Publication{ReviewID: *id, URL: deref(url), Commit: deref(commit), Login: deref(login)}
	}
	recorded.FinalizedAt = recorded.FinalizedAt.UTC()
	return recorded, nil
}

func selectRun(ctx context.Context, tx pgx.Tx, runID string) (RunRow, error) {
	var row RunRow
	var normID, normOutcome, normClass, url, commit, login *string
	var publishCompleted *time.Time
	err := tx.QueryRow(ctx, `
SELECT run_id, repository_owner, repository_name, repository_id, pull_request,
       base_commit, head_commit, merge_base_commit, selected_reviewers, prepared_at,
       run_manifest_path, run_manifest_size_bytes, run_manifest_sha256,
       normalization_attempt_id, normalization_outcome, normalization_classification,
       github_review_id, github_review_url, github_review_commit, publisher_login, finalized_at
  FROM review_runs WHERE run_id = $1`, runID,
	).Scan(
		&row.RunID, &row.RepositoryOwner, &row.RepositoryName, &row.RepositoryID, &row.PullRequest,
		&row.BaseCommit, &row.HeadCommit, &row.MergeBaseCommit, &row.SelectedReviewers, &row.PreparedAt,
		&row.RunManifestPath, &row.RunManifestSize, &row.RunManifestSHA256,
		&normID, &normOutcome, &normClass, &row.GitHubReviewID, &url, &commit, &login, &publishCompleted,
	)
	if err != nil {
		return RunRow{}, databaseError("review run could not be read", err)
	}
	row.ConsolidationAttemptID = deref(normID)
	row.ConsolidationOutcome = deref(normOutcome)
	row.ConsolidationClassification = deref(normClass)
	row.GitHubReviewURL = deref(url)
	row.GitHubReviewCommit = deref(commit)
	row.PublisherLogin = deref(login)
	if publishCompleted != nil {
		row.PublishCompletedAt = *publishCompleted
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
	return sameStrings(got.SelectedReviewers, want.SelectedReviewers)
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
		return &dbError{message: action + ": context canceled", reason: "cancelled", cause: err}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &dbError{message: action + ": context deadline exceeded", reason: "timeout", cause: err}
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return &dbError{message: action, reason: "query_failed", cause: err}
	}
	reason := "query_failed"
	if pgErr.Code == "23505" {
		reason = "unique_violation"
	}
	if pgErr.ConstraintName != "" {
		return &dbError{cause: err, reason: reason, message: fmt.Sprintf("%s (SQLSTATE %s, constraint %s)", action, pgErr.Code, pgErr.ConstraintName)}
	}
	return &dbError{cause: err, reason: reason, message: fmt.Sprintf("%s (SQLSTATE %s)", action, pgErr.Code)}
}

// Reason returns the stable snake_case class of the outermost database
// failure in err's chain (for example run_identity_conflict,
// unique_violation, query_failed or timeout), or "" when err carries none.
func Reason(err error) string {
	var known *dbError
	if errors.As(err, &known) {
		return known.reason
	}
	return ""
}

// SQLState returns the PostgreSQL SQLSTATE in err's chain, or "".
func SQLState(err error) string {
	return sqlState(err)
}

// LockPublication holds a PostgreSQL transaction advisory lock on a dedicated
// connection through marker reconciliation, GitHub publication and history write.
// A dead worker releases the lock when its database session closes; no wall-clock
// expiry can hand publication to another live worker.
func (db *DB) LockPublication(ctx context.Context, run string) (func(), error) {
	conn, err := db.pool.Acquire(ctx)
	if err != nil {
		return nil, databaseError("publication lock connection failed", err)
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		conn.Release()
		return nil, databaseError("publication lock transaction failed", err)
	}
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "mar-publication/"+run); err != nil {
		_ = tx.Rollback(ctx)
		conn.Release()
		return nil, databaseError("publication lock failed", err)
	}
	return func() {
		release, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(release)
		conn.Release()
	}, nil
}
