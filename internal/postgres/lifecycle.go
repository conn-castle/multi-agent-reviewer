package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SchemaSourceID is a source identity, separate from the installed catalog
// fingerprint. Changing SQL requires an explicitly qualified additive migration.
func SchemaSourceID() string {
	sum := sha256.Sum256([]byte(schemaSQL))
	return hex.EncodeToString(sum[:])
}

type PreservationBaseline struct {
	Schema  string                   `json:"schema"`
	Catalog string                   `json:"catalog"`
	Tables  map[string]TableBaseline `json:"tables"`
}
type TableBaseline struct {
	Rows   int64  `json:"rows"`
	SHA256 string `json:"sha256"`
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

// ReadPreservationBaseline opens a readonly repeatable-read transaction directly;
// it deliberately never calls Open, OpenWithResume or initializeSchema.
func ReadPreservationBaseline(ctx context.Context, databaseURL string) (PreservationBaseline, error) {
	return readLifecycleBaseline(ctx, databaseURL, true, nil)
}

// ReadPreservationExcludingFixtures is used only after the lifecycle helper has
// authenticated its immutable operation launch evidence. Only the two run-owned
// history tables permit additions; filtering an original row still breaks its
// unchanged baseline count/hash and fails verification.
func ReadPreservationExcludingFixtures(ctx context.Context, databaseURL string, runs []string) (PreservationBaseline, error) {
	return readLifecycleBaseline(ctx, databaseURL, true, runs)
}

// ReadLifecycleSchema reads only the ledger/catalog for bounded CFN provisioning.
func ReadLifecycleSchema(ctx context.Context, databaseURL string) (PreservationBaseline, error) {
	return readLifecycleBaseline(ctx, databaseURL, false, nil)
}
func readLifecycleBaseline(ctx context.Context, databaseURL string, content bool, fixtureRuns []string) (PreservationBaseline, error) {
	cfg, e := parseConfig(databaseURL)
	if e != nil {
		return PreservationBaseline{}, e
	}
	pool, e := pgxpool.NewWithConfig(ctx, cfg)
	if e != nil {
		return PreservationBaseline{}, connectionError(e)
	}
	defer pool.Close()
	tx, e := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if e != nil {
		return PreservationBaseline{}, e
	}
	defer func() { _ = tx.Rollback(ctx) }()
	b := PreservationBaseline{Tables: map[string]TableBaseline{}}
	var recorded string
	if e = tx.QueryRow(ctx, `SELECT source_sha256,catalog_sha256 FROM mar_schema_ledger WHERE version=1`).Scan(&b.Schema, &recorded); e != nil {
		return b, errors.New("known schema ledger is missing; readonly probe did not apply DDL")
	}
	b.Catalog, e = catalogFingerprint(ctx, tx)
	if e != nil {
		return b, e
	}
	if b.Schema != SchemaSourceID() || b.Catalog != recorded {
		return b, errors.New("installed schema is unknown or has drifted from its ledger")
	}
	if !content {
		return b, tx.Commit(ctx)
	}
	tables, e := tx.Query(ctx, `SELECT tablename FROM pg_tables WHERE schemaname='public' AND tablename<>'mar_schema_ledger' ORDER BY tablename`)
	if e != nil {
		return b, e
	}
	var names []string
	for tables.Next() {
		var name string
		if e = tables.Scan(&name); e != nil {
			tables.Close()
			return b, e
		}
		names = append(names, name)
	}
	tables.Close()
	if tables.Err() != nil {
		return b, tables.Err()
	}
	for _, name := range names {
		// Sorting canonical JSON makes fingerprints independent of physical row
		// order and covers every column, including artifact hashes/provenance.
		q := `SELECT to_jsonb(t)::text FROM ` + pgx.Identifier{"public", name}.Sanitize() + ` t`
		var args []any
		if len(fixtureRuns) > 0 && (name == "review_runs" || name == "stage_attempts") {
			q += ` WHERE NOT (run_id = ANY($1::text[]))`
			args = append(args, fixtureRuns)
		}
		q += ` ORDER BY to_jsonb(t)::text`
		rows, e := tx.Query(ctx, q, args...)
		if e != nil {
			return b, e
		}
		h := sha256.New()
		var count int64
		for rows.Next() {
			var row string
			if e = rows.Scan(&row); e != nil {
				rows.Close()
				return b, e
			}
			fmt.Fprintln(h, row)
			count++
		}
		rows.Close()
		if rows.Err() != nil {
			return b, rows.Err()
		}
		b.Tables[name] = TableBaseline{Rows: count, SHA256: hex.EncodeToString(h.Sum(nil))}
	}
	if e = tx.Commit(ctx); e != nil {
		return b, e
	}
	return b, nil
}
func VerifyPreservation(before, after PreservationBaseline) error {
	names := make([]string, 0, len(before.Tables))
	for name := range before.Tables {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if after.Tables[name] != before.Tables[name] {
			return fmt.Errorf("historical content changed in %s; maintenance remains closed", name)
		}
	}
	return nil
}

// InitializeLifecycleSchema is the explicit fresh-install/maintenance boundary.
// An empty expected source permits only an actually empty database. Existing
// unversioned databases are never adopted by probing or by the first review.
func InitializeLifecycleSchema(ctx context.Context, databaseURL, expectedSource, expectedCatalog string) error {
	if expectedSource != "" && expectedSource != SchemaSourceID() {
		return errors.New("no schema migration is registered for this source; existing schema and ledger were not changed")
	}
	cfg, e := parseConfig(databaseURL)
	if e != nil {
		return e
	}
	pool, e := pgxpool.NewWithConfig(ctx, cfg)
	if e != nil {
		return e
	}
	defer pool.Close()
	tx, e := pool.Begin(ctx)
	if e != nil {
		return e
	}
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
