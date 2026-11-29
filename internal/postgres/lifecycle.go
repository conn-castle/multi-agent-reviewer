package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func beginLifecycleTx(ctx context.Context, databaseURL string, txOptions pgx.TxOptions) (*pgxpool.Pool, pgx.Tx, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, connectionError(err)
	}
	cfg, err := parseConfig(databaseURL)
	if err != nil {
		return nil, nil, err
	}
	started := time.Now()
	deadline := started.Add(resumeBudget)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	var last error
	attempts := 0
	for time.Now().Before(deadline) {
		attempts++
		attemptCtx, cancel := context.WithDeadline(ctx, deadline)
		pool, err := pgxpool.NewWithConfig(attemptCtx, cfg)
		var tx pgx.Tx
		if err == nil {
			tx, err = pool.BeginTx(attemptCtx, txOptions)
			if err != nil {
				pool.Close()
			}
		}
		cancel()
		if err == nil {
			return pool, tx, nil
		}
		last = err
		if !isRetryableDatabaseError(err) || ctx.Err() != nil || !time.Now().Add(resumeRetry).Before(deadline) {
			break
		}
		timer := time.NewTimer(resumeRetry)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, nil, resumeFailure(attempts, errors.Join(ctx.Err(), connectionError(last)))
		case <-timer.C:
		}
	}
	if last == nil {
		if err := ctx.Err(); err != nil {
			return nil, nil, connectionError(err)
		}
		return nil, nil, &dbError{message: "database connection failed: no time remained to connect", reason: "timeout", cause: context.DeadlineExceeded}
	}
	connErr := connectionError(last)
	if err := ctx.Err(); err != nil && !errors.Is(connErr, err) {
		connErr = errors.Join(err, connErr)
	} else if !time.Now().Before(deadline) && !errors.Is(connErr, context.DeadlineExceeded) {
		connErr = errors.Join(context.DeadlineExceeded, connErr)
	}
	return nil, nil, resumeFailure(attempts, connErr)
}

// R1SchemaSourceID is the Bridge Release R1 schema.sql SHA-256 accepted for
// pre-migration reads/initialization and forward-migrated by MigrateLifecycleSchema.
const R1SchemaSourceID = "388785194b953215544733cc01dbdef5e263a164d7a04d2ff22c495080bf3a22"

// SchemaSourceID is a source identity, separate from the installed catalog
// fingerprint. Updates only install releases with the installed schema; the
// release bundle publishes this value as its schema.
func SchemaSourceID() string {
	sum := sha256.Sum256([]byte(schemaSQL))
	return hex.EncodeToString(sum[:])
}

// InstalledSchema is the schema ledger's source identity and the installed
// catalog fingerprint.
type InstalledSchema struct {
	Schema  string `json:"schema"`
	Catalog string `json:"catalog"`
}

const catalogSQL = `SELECT part FROM (
SELECT jsonb_build_array('column',c.relname,a.attnum,a.attname,pg_catalog.format_type(a.atttypid,a.atttypmod),a.attnotnull,coalesce(pg_get_expr(d.adbin,d.adrelid),''))::text AS part FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace JOIN pg_attribute a ON a.attrelid=c.oid LEFT JOIN pg_attrdef d ON d.adrelid=c.oid AND d.adnum=a.attnum WHERE n.nspname='public' AND c.relkind='r' AND a.attnum>0 AND NOT a.attisdropped
UNION ALL SELECT jsonb_build_array('constraint',c.relname,k.conname,k.contype,pg_get_constraintdef(k.oid),k.convalidated)::text FROM pg_constraint k JOIN pg_class c ON c.oid=k.conrelid JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public'
UNION ALL SELECT jsonb_build_array('index',tablename,indexname,indexdef)::text FROM pg_indexes WHERE schemaname='public'
UNION ALL SELECT jsonb_build_array('privileges',c.relname,pg_get_userbyid(c.relowner),coalesce(c.relacl::text,''),c.relrowsecurity,c.relforcerowsecurity)::text FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relkind='r'
UNION ALL SELECT jsonb_build_array('schema-privileges',pg_get_userbyid(nspowner),coalesce(nspacl::text,''))::text FROM pg_namespace WHERE nspname='public'
UNION ALL SELECT jsonb_build_array('database-privileges',pg_get_userbyid(datdba),coalesce(datacl::text,''))::text FROM pg_database WHERE datname=current_database()
UNION ALL SELECT jsonb_build_array('default-privileges',pg_get_userbyid(d.defaclrole),coalesce(n.nspname,''),d.defaclobjtype,d.defaclacl::text)::text FROM pg_default_acl d LEFT JOIN pg_namespace n ON n.oid=d.defaclnamespace WHERE d.defaclnamespace=0 OR n.nspname='public'
UNION ALL SELECT jsonb_build_array('row-policy',c.relname,p.polname,p.polcmd,p.polpermissive,p.polroles::text,coalesce(pg_get_expr(p.polqual,p.polrelid),''),coalesce(pg_get_expr(p.polwithcheck,p.polrelid),''))::text FROM pg_policy p JOIN pg_class c ON c.oid=p.polrelid JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public'
) inventory ORDER BY part`

func catalogFingerprint(ctx context.Context, tx pgx.Tx) (string, error) {
	h := sha256.New()
	rows, e := tx.Query(ctx, catalogSQL)
	if e != nil {
		return "", e
	}
	for rows.Next() {
		var row string
		if e = rows.Scan(&row); e != nil {
			rows.Close()
			return "", e
		}
		fmt.Fprintln(h, row)
	}
	rows.Close()
	if rows.Err() != nil {
		return "", rows.Err()
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// recordSchema is called only by explicit lifecycle schema initialization. The
// ledger isn't a license to adopt an unknown database: lifecycle probes verify
// its recorded fingerprint against the actual catalog, constraints and indexes.
func recordSchema(ctx context.Context, tx pgx.Tx) error {
	if _, e := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS mar_schema_ledger (version integer PRIMARY KEY CHECK(version=1), source_sha256 text NOT NULL, catalog_sha256 text NOT NULL)`); e != nil {
		return e
	}
	fingerprint, e := catalogFingerprint(ctx, tx)
	if e != nil {
		return e
	}
	var source, catalog string
	e = tx.QueryRow(ctx, `SELECT source_sha256,catalog_sha256 FROM mar_schema_ledger WHERE version=1`).Scan(&source, &catalog)
	if e == nil {
		if source != SchemaSourceID() || catalog != fingerprint {
			return errors.New("schema ledger mismatch; initialize the qualified schema inside maintenance before reopening")
		}
		return nil
	}
	if !errors.Is(e, pgx.ErrNoRows) {
		return e
	}
	_, e = tx.Exec(ctx, `INSERT INTO mar_schema_ledger(version,source_sha256,catalog_sha256) VALUES(1,$1,$2)`, SchemaSourceID(), fingerprint)
	return e
}

// forwardMigratedFrom reports whether the database records a forward schema
// migration starting from priorSource in mar_schema_migrations.
func forwardMigratedFrom(ctx context.Context, tx pgx.Tx, priorSource string) (bool, error) {
	var tableName *string
	if e := tx.QueryRow(ctx, `SELECT to_regclass('public.mar_schema_migrations')::text`).Scan(&tableName); e != nil {
		return false, e
	}
	if tableName == nil {
		return false, nil
	}
	var exists bool
	if e := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM mar_schema_migrations WHERE source_sha256=$1)`, priorSource).Scan(&exists); e != nil {
		return false, e
	}
	return exists, nil
}

func supportedSourceSchema(ctx context.Context, tx pgx.Tx, source string) (bool, error) {
	if source == SchemaSourceID() || source == R1SchemaSourceID {
		return true, nil
	}
	return forwardMigratedFrom(ctx, tx, SchemaSourceID())
}

// ReadLifecycleSchema reads only the ledger and catalog in a readonly
// transaction; it never calls Open, OpenWithResume or initializeSchema.
func ReadLifecycleSchema(ctx context.Context, databaseURL string) (InstalledSchema, error) {
	pool, tx, e := beginLifecycleTx(ctx, databaseURL, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if e != nil {
		return InstalledSchema{}, e
	}
	defer pool.Close()
	defer func() { _ = tx.Rollback(ctx) }()
	var b InstalledSchema
	var recorded string
	if e = tx.QueryRow(ctx, `SELECT source_sha256,catalog_sha256 FROM mar_schema_ledger WHERE version=1`).Scan(&b.Schema, &recorded); e != nil {
		return b, errors.New("known schema ledger is missing; readonly probe did not apply DDL")
	}
	b.Catalog, e = catalogFingerprint(ctx, tx)
	if e != nil {
		return b, e
	}
	if ok, me := supportedSourceSchema(ctx, tx, b.Schema); me != nil || !ok {
		return b, errors.New("the database schema differs from this release's schema; MAR updates never change the database schema, so install a release with the installed schema")
	}
	if b.Catalog != recorded {
		return b, errors.New("installed schema is unknown or has drifted from its ledger")
	}
	return b, tx.Commit(ctx)
}

// InitializeLifecycleSchema is the explicit fresh-install/maintenance boundary.
// An empty expected source permits only an actually empty database. Existing
// unversioned databases are never adopted by probing or by the first review.
func InitializeLifecycleSchema(ctx context.Context, databaseURL, expectedSource, expectedCatalog string) error {
	pool, tx, e := beginLifecycleTx(ctx, databaseURL, pgx.TxOptions{})
	if e != nil {
		return e
	}
	defer pool.Close()
	defer func() { _ = tx.Rollback(ctx) }()
	if _, e = tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2)", schemaLockKey1, schemaLockKey2); e != nil {
		return e
	}
	if expectedSource == "" {
		var count int
		if e = tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public') + (SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace WHERE n.nspname='public')`).Scan(&count); e != nil {
			return e
		}
		if count != 0 {
			return errors.New("fresh schema initialization requires an empty database; existing unversioned data was not changed")
		}
	} else {
		var source, recorded string
		if e = tx.QueryRow(ctx, `SELECT source_sha256,catalog_sha256 FROM mar_schema_ledger WHERE version=1`).Scan(&source, &recorded); e != nil {
			return errors.New("known source schema ledger is required")
		}
		actual, e := catalogFingerprint(ctx, tx)
		if e != nil {
			return e
		}
		if source != expectedSource || recorded != expectedCatalog || actual != expectedCatalog {
			return errors.New("source schema changed before qualified maintenance initialization")
		}
		if expectedSource != SchemaSourceID() {
			if expectedSource == R1SchemaSourceID {
				// During Apply, keep the R1 schema and ledger untouched so an
				// interrupted Apply can roll back cleanly to R1. Check runs
				// MigrateLifecycleSchema explicitly after Apply succeeds.
				return tx.Commit(ctx)
			}
			migrated, me := forwardMigratedFrom(ctx, tx, SchemaSourceID())
			if me != nil {
				return me
			}
			if !migrated {
				return errors.New("no schema migration is registered for this source; existing schema and ledger were not changed")
			}
			// Database was already forward-migrated from this release's schema;
			// preserve the newer schema and ledger without applying older DDL.
			return tx.Commit(ctx)
		}
	}
	if _, e = tx.Exec(ctx, schemaSQL); e != nil {
		return schemaError(e)
	}
	if expectedSource != "" {
		if _, e = tx.Exec(ctx, `DELETE FROM mar_schema_ledger WHERE version=1`); e != nil {
			return e
		}
	}
	if e = recordSchema(ctx, tx); e != nil {
		return e
	}
	return tx.Commit(ctx)
}

// MigrateLifecycleSchema performs the idempotent forward-only R1->R2 schema
// migration inside the Check step after Apply succeeds.
func MigrateLifecycleSchema(ctx context.Context, databaseURL string) error {
	pool, tx, e := beginLifecycleTx(ctx, databaseURL, pgx.TxOptions{})
	if e != nil {
		return e
	}
	defer pool.Close()
	defer func() { _ = tx.Rollback(ctx) }()
	if _, e = tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2)", schemaLockKey1, schemaLockKey2); e != nil {
		return e
	}
	var source, recorded string
	if e = tx.QueryRow(ctx, `SELECT source_sha256,catalog_sha256 FROM mar_schema_ledger WHERE version=1`).Scan(&source, &recorded); e != nil {
		return errors.New("known source schema ledger is required")
	}
	actual, e := catalogFingerprint(ctx, tx)
	if e != nil {
		return e
	}
	if actual != recorded {
		return errors.New("installed schema is unknown or has drifted from its ledger")
	}
	if source == SchemaSourceID() {
		return tx.Commit(ctx)
	}
	if source != R1SchemaSourceID {
		migrated, me := forwardMigratedFrom(ctx, tx, SchemaSourceID())
		if me != nil {
			return me
		}
		if migrated {
			return tx.Commit(ctx)
		}
		return errors.New("no schema migration is registered for this source; existing schema and ledger were not changed")
	}
	if _, e = tx.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS public.mar_schema_migrations (
			source_sha256 TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		);
		ALTER TABLE public.review_runs DROP CONSTRAINT IF EXISTS review_runs_run_manifest_path_check;
		ALTER TABLE public.stage_attempts DROP CONSTRAINT IF EXISTS stage_attempts_provider_scope_check;
	`); e != nil {
		return schemaError(e)
	}
	if _, e = tx.Exec(ctx, `INSERT INTO public.mar_schema_migrations (source_sha256) VALUES ($1) ON CONFLICT (source_sha256) DO NOTHING`, R1SchemaSourceID); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `SELECT set_config('mar.reader_role', $1, true)`, HistoryReaderRole); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `
		DO $grant$
		DECLARE
			reader text := current_setting('mar.reader_role');
		BEGIN
			IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = reader) THEN
				EXECUTE format('GRANT SELECT ON public.mar_schema_migrations TO %I', reader);
			END IF;
		END
		$grant$
	`); e != nil {
		return e
	}
	migratedCatalog, e := catalogFingerprint(ctx, tx)
	if e != nil {
		return e
	}
	tag, e := tx.Exec(ctx, `UPDATE mar_schema_ledger SET source_sha256=$1, catalog_sha256=$2 WHERE version=1`, SchemaSourceID(), migratedCatalog)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return errors.New("known schema ledger is missing; cannot record migrated catalog fingerprint")
	}
	return tx.Commit(ctx)
}
