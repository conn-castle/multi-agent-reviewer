// Package reviewindex projects immutable files from a local mirror into PostgreSQL.
package reviewindex

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/recorder"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

//go:embed schema.sql
var schemaSQL string

const schemaVersion = 5

// projectionVersion is bumped whenever a merged change can alter rows for
// unchanged sources, so every run is projected again on the next load.
const projectionVersion = 11

// Load creates or checks the index, projects each run, and reports committed
// coverage for this sweep. Each run is committed independently.
func Load(ctx context.Context, databaseURL, sourceDir string, rebuild bool) (Report, error) {
	var report Report
	source, err := openDirectory(sourceDir)
	if err != nil {
		return report, fmt.Errorf("open mirror directory: %w", err)
	}
	defer source.root.Close()
	cfg, err := pgx.ParseConfig(databaseURL)
	if err != nil || databaseURL == "" {
		return report, errors.New("MAR_DATABASE_URL is missing or invalid")
	}
	// Enumerate before touching the index. This is only a cheap precheck: a
	// rebuild that stops later leaves a partial index for the next load to
	// complete.
	source.file = fileKey
	keys, err := source.ListKeys(ctx, "", "runs/")
	if err != nil {
		return report, fmt.Errorf("enumerate mirror runs: %w", err)
	}
	cfg.ConnectTimeout = 10 * time.Second
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return report, errors.New("could not connect to PostgreSQL using MAR_DATABASE_URL")
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()
	if _, err = conn.Exec(ctx, "SET search_path TO pg_catalog; SET statement_timeout TO '30s'; SET lock_timeout TO '5s'"); err != nil {
		return report, dbError("configure index connection", err)
	}
	var locked bool
	if err = conn.QueryRow(ctx, "SELECT pg_try_advisory_lock(1835102815, 1)").Scan(&locked); err != nil {
		return report, dbError("lock mar_index", err)
	}
	if !locked {
		return report, errors.New("another review-index load holds the mar_index lock")
	}
	if err = setup(ctx, conn, rebuild); err != nil {
		return report, err
	}
	runs := map[string][]string{}
	for _, key := range keys {
		rel := strings.TrimPrefix(key, "runs/")
		run, _, ok := strings.Cut(rel, "/")
		if !ok || !artifacts.ValidID(run) {
			report.Issues = append(report.Issues, Issue{Key: key, Reason: invalid})
			continue
		}
		runs[run] = append(runs[run], key)
	}
	report.Runs = map[string]RunCounts{}
	var found []string
	for _, run := range slices.Sorted(maps.Keys(runs)) {
		if err = ctx.Err(); err != nil {
			return report, err
		}
		p := project(ctx, source, run, runs[run])
		if err = ctx.Err(); err != nil {
			return report, err
		}
		if err = *source.failure; err != nil {
			return report, fmt.Errorf("read mirror run %s: %w", run, err)
		}
		unchanged, err := save(ctx, conn, p)
		failed := err != nil
		if failed {
			if stop := sweepStop(ctx, conn, err); stop != nil {
				return report, fmt.Errorf("load run %s: %w", run, stop)
			}
			// The run's transaction rolled back. Record it and continue; the
			// sweep is incomplete.
			report.Issues = append(report.Issues, Issue{RunID: run, Key: p.prefix, Reason: loadFailed, Detail: err.Error()})
		}
		group := unclassified
		if fixture, ok := p.review.values["fixture"].(bool); ok {
			group = real
			if fixture {
				group = fixtures
			}
		}
		report.countRun(group, unchanged, failed, len(p.pending) > 0)
		report.countRun(allRuns, unchanged, failed, len(p.pending) > 0)
		report.Issues = append(report.Issues, p.issues...)
		if _, name := p.review.values["repository_name"]; name && p.review.reasons["repository_id"] != "" &&
			!(p.admissionOnly && p.manifestReason == missing) {
			report.NameOnly = append(report.NameOnly, run)
		}
		if len(p.pending) > 0 {
			report.Open = append(report.Open, OpenRun{RunID: run, PendingKeys: slices.Sorted(maps.Keys(p.pending))})
		}
		if !failed {
			// A failed run's earlier rows are not this pass's coverage.
			found = append(found, run)
		}
	}
	report.normalizeIssues()
	if err = report.coverage(ctx, conn, found); err != nil {
		return report, dbError("read committed index coverage", err)
	}
	return report, nil
}

func project(ctx context.Context, source directory, run string, keys []string) *projection {
	p := &projection{ctx: ctx, source: source, run: run, prefix: "runs/" + run + "/", objects: map[string]object{},
		issues: []Issue{}, pending: map[string]bool{}, stops: map[[2]string]stopEvidence{}, rows: map[string][]*row{},
		generations: map[int64]*execution{}}
	attempts := p.loadAttempts(p.collect(keys))
	generations := slices.Sorted(maps.Keys(p.generations))
	slots := map[int64]map[slot][]*launch{}
	for _, g := range generations {
		x := p.generations[g]
		p.verifyLayout(x)
		slices.SortFunc(x.ends, func(a, b endRecord) int { return int(a.redrive) - int(b.redrive) })
		slots[g] = p.collectHistory(g, x)
		p.expectEnd(g, x)
	}
	p.readLegacyExecutions(generations, attempts)
	p.projectPublish(keys, slots)
	used := map[string]bool{}
	for _, g := range generations {
		x := p.generations[g]
		if g == 0 {
			p.admissionOnly = endedAtAdmission(x) || x.usesLegacyEvidence() &&
				p.admission.outcome != "" && p.admission.outcome != "accepted"
		}
		p.addLaunchEvidence(g, x, slots[g], attempts)
		p.projectExecution(g, x)
		p.projectSteps(g, x, slots[g], attempts, used)
	}
	p.projectLegacySteps(generations, attempts, used)
	for _, rel := range slices.Sorted(maps.Keys(attempts)) {
		a := attempts[rel]
		if a.reason != "" {
			continue
		}
		if !used[rel] && p.attemptHasEnd(a) {
			p.issue(p.key(rel), ambiguous)
		}
		p.probeAttemptFiles(a)
	}
	p.checkSealedParts(keys, attempts)
	p.reportUnindexed(keys)
	p.projectReview()
	for i := range p.issues {
		issue := &p.issues[i]
		if rel, ok := strings.CutPrefix(issue.Key, p.prefix); ok {
			if current := stepPath(rel); current != rel {
				issue.SourceKey, issue.Key = issue.Key, p.key(current)
			}
		}
	}
	return p
}

func (p *projection) expectEnd(g int64, x *execution) {
	if len(x.ends) > 0 {
		return
	}
	key := recorder.ExecutionEndKey(p.run, g, 0)
	if _, known := p.objects[key]; !known {
		_, reason := p.read(key, recorder.MaxExecutionEndBytes)
		if reason == missing && x.usesLegacyEvidence() {
			x.endReason = layout
			return
		}
		p.issue(key, firstText(reason, invalid))
	}
	if g == p.latest {
		p.pending[key] = true
	}
}

var nativeChunk = regexp.MustCompile(`^[0-9]{6,}-[a-zA-Z0-9_.-]+$`)

func (p *projection) reportUnindexed(keys []string) {
	indices := map[string]bool{}
	for _, key := range keys {
		if path.Base(key) == "index.json" && !p.source.unsafe[key] {
			indices[path.Dir(key)] = true
		}
	}
	for _, key := range keys {
		prefix, tail, ok := strings.Cut(key, "/evidence/")
		if !ok || attemptKind(strings.TrimPrefix(prefix, p.prefix)+"/manifest.json") == "" ||
			p.source.unsafe[key] || indices[path.Dir(key)] || !nativeChunk.MatchString(path.Base(tail)) {
			continue
		}
		// The name proves presence. The body is outside this projection.
		p.objects[key] = object{reason: layout}
		p.issue(key, layout)
	}
}

// stopError is a failed save that stops the sweep. It names the condition
// and keeps the save error.
type stopError struct {
	condition string
	err       error
}

func (e stopError) Error() string { return "sweep stopped, " + e.condition + ": " + e.err.Error() }
func (e stopError) Unwrap() error { return e.err }

// sweepStop returns the condition that stops the sweep after a run's save
// failed and its transaction was rolled back, or nil when the failure is the
// run's own. A successful rollback is the liveness check.
func sweepStop(ctx context.Context, conn *pgx.Conn, err error) error {
	var stop stopError
	var reported *pgconn.PgError
	switch {
	case ctx.Err() != nil:
		return stopError{"load context ended (" + ctx.Err().Error() + ")", err}
	case errors.As(err, &stop):
		return err
	case conn.IsClosed():
		return stopError{"database connection closed", err}
	case conn.PgConn().TxStatus() != 'I':
		return stopError{"database connection not idle after rollback", err}
	case errors.As(err, &reported) && !strings.HasPrefix(reported.Code, "22") && !strings.HasPrefix(reported.Code, "23") && reported.Code != "57014":
		return stopError{"PostgreSQL SQLSTATE " + reported.Code + " is not a run failure", err}
	}
	return nil
}

// databaseError keeps the driver error for classification while its text
// names only the action, SQLSTATE and the schema, table and constraint
// identifiers. Messages and details can carry stored values or credentials.
type databaseError struct {
	text string
	err  error
}

func (e databaseError) Error() string { return e.text }
func (e databaseError) Unwrap() error { return e.err }

func dbError(action string, err error) error {
	var reported *pgconn.PgError
	if errors.As(err, &reported) {
		text := action + " (PostgreSQL SQLSTATE " + reported.Code
		for _, name := range []struct{ label, value string }{
			{"schema", reported.SchemaName}, {"table", reported.TableName}, {"constraint", reported.ConstraintName},
		} {
			if name.value != "" {
				text += ", " + name.label + " " + strconv.Quote(name.value)
			}
		}
		return databaseError{text + ")", err}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s: %w", action, err)
	}
	return databaseError{action + ": database operation failed", err}
}

func setup(ctx context.Context, c *pgx.Conn, rebuild bool) error {
	var exists, versionTable bool
	if err := c.QueryRow(ctx, `SELECT to_regnamespace('mar_index') IS NOT NULL,
		to_regclass('mar_index.schema_version') IS NOT NULL`).Scan(&exists, &versionTable); err != nil {
		return dbError("inspect index schema", err)
	}
	if exists && !rebuild {
		if !versionTable {
			return errors.New("mar_index schema version is missing, use --rebuild")
		}
		var version int
		var count int64
		err := c.QueryRow(ctx, "SELECT count(*), coalesce(max(version) FILTER (WHERE singleton), 0) FROM mar_index.schema_version").Scan(&count, &version)
		if err != nil {
			return dbError("read index schema version", err)
		}
		if count != 1 || version != schemaVersion {
			return fmt.Errorf("mar_index schema version must be %d, use --rebuild", schemaVersion)
		}
		return nil
	}
	tx, err := c.Begin(ctx)
	if err != nil {
		return dbError("start index schema transaction", err)
	}
	defer func() { _ = rollback(tx) }()
	if exists {
		if err = dropSchema(ctx, tx); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(ctx, schemaSQL); err != nil {
		return dbError("create mar_index schema", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return dbError("commit mar_index schema", err)
	}
	return nil
}

var childTables = []string{"executions", "steps", "timing", "token_use", "findings", "warnings", "publish_results"}

// rollback ends a transaction. A transaction that a failed commit already
// ended needs no rollback.
func rollback(tx pgx.Tx) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		return err
	}
	return nil
}

// save replaces one run's rows in one transaction. A failed save is rolled
// back; a failed rollback stops the sweep.
func save(ctx context.Context, c *pgx.Conn, p *projection) (bool, error) {
	digest := p.digest()
	var old string
	var version int
	err := c.QueryRow(ctx, "SELECT source_set_sha256, projection_version FROM mar_index.load_state WHERE run_id=$1", p.run).Scan(&old, &version)
	if err == nil && old == digest && version == projectionVersion {
		return true, nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, dbError("read load state", err)
	}
	tx, err := c.Begin(ctx)
	if err != nil {
		return false, dbError("start run transaction", err)
	}
	if err = write(ctx, tx, p, digest); err != nil {
		if failed := rollback(tx); failed != nil {
			return false, stopError{"rollback failed (" + dbError("roll back run transaction", failed).Error() + ")", err}
		}
		return false, err
	}
	return false, nil
}

func write(ctx context.Context, tx pgx.Tx, p *projection, digest string) error {
	var err error
	for i := len(childTables) - 1; i >= 0; i-- {
		table := childTables[i]
		if _, err = tx.Exec(ctx, "DELETE FROM mar_index."+table+" WHERE run_id=$1", p.run); err != nil {
			return dbError("replace "+table, err)
		}
	}
	review := p.review.json()
	var columns, assignments []string
	for _, column := range slices.Sorted(maps.Keys(p.review.reasons)) {
		review[column] = nil
	}
	for _, column := range slices.Sorted(maps.Keys(review)) {
		columns = append(columns, column)
		if column != "run_id" {
			assignments = append(assignments, column+"=EXCLUDED."+column)
		}
	}
	if _, err = tx.Exec(ctx, `INSERT INTO mar_index.reviews (`+strings.Join(columns, ",")+`)
		SELECT `+strings.Join(columns, ",")+` FROM jsonb_populate_record(NULL::mar_index.reviews,$1)
		ON CONFLICT (run_id) DO UPDATE SET `+strings.Join(assignments, ","), review); err != nil {
		return dbError("write reviews", err)
	}
	for _, table := range childTables {
		if len(p.rows[table]) == 0 {
			continue
		}
		rows := make([]map[string]any, 0, len(p.rows[table]))
		for _, row := range p.rows[table] {
			rows = append(rows, row.json())
		}
		qualified := "mar_index." + table
		if _, err = tx.Exec(ctx, "INSERT INTO "+qualified+" SELECT * FROM jsonb_populate_recordset(NULL::"+qualified+",$1)", rows); err != nil {
			return dbError("write "+table, err)
		}
	}
	pending := slices.Sorted(maps.Keys(p.pending))
	if pending == nil {
		pending = []string{}
	}
	if _, err = tx.Exec(ctx, `INSERT INTO mar_index.load_state VALUES ($1,$2,$3,$4,$5,$6)
		ON CONFLICT (run_id) DO UPDATE SET source_set_sha256=EXCLUDED.source_set_sha256,
			projection_version=EXCLUDED.projection_version, open=EXCLUDED.open, pending_keys=EXCLUDED.pending_keys, issues=EXCLUDED.issues`,
		p.run, digest, projectionVersion, len(pending) > 0, pending, p.issues); err != nil {
		return dbError("write load state", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return dbError("commit run transaction", err)
	}
	return nil
}

// An attempt in an unfinished generation can still be attributed when its
// terminal record arrives. Only a completed generation can dispute its slot.
func (p *projection) attemptHasEnd(a *attempt) bool {
	hasEnd := false
	for _, x := range p.generations {
		hasEnd = hasEnd || len(x.ends) > 0
		if x.input == nil {
			continue
		}
		if a.consolidate != nil && a.matches(x, &launch{}) {
			return len(x.ends) > 0
		}
		for _, work := range x.input.Providers {
			if a.provider != nil && work.ReuseNative {
				continue
			}
			if a.matches(x, &launch{work: work}) {
				return len(x.ends) > 0
			}
		}
	}
	return hasEnd
}
