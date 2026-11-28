package postgres

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ProvisionLifecycleReader runs schema/privilege initialization inside the
// explicit fresh-install or held-update boundary. No review calls this method.
func ProvisionLifecycleReader(ctx context.Context, url, password, source, catalog string, fresh bool) error {
	if !printableASCII(password) || len(password) < 16 {
		return errors.New("history reader password is invalid")
	}
	if fresh {
		if _, e := ReadLifecycleSchema(ctx, url); e != nil {
			if e = InitializeLifecycleSchema(ctx, url, "", ""); e != nil {
				return e
			}
		}
	} else {
		if e := InitializeLifecycleSchema(ctx, url, source, catalog); e != nil {
			return e
		}
	}
	cfg, e := parseConfig(url)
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
	verifier, e := scramVerifier(password)
	if e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `SELECT set_config('mar.reader_role',$1,true),set_config('mar.reader_verifier',$2,true)`, HistoryReaderRole, verifier); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, readerProvisionSQL); e != nil {
		return e
	}
	var s readerState
	if e = tx.QueryRow(ctx, readerVerifySQL).Scan(&s.Login, &s.Elevated, &s.Memberships, &s.DatabaseWrite, &s.SchemaCreate, &s.SchemaUsage, &s.WritableTables, &s.UnreadableTables); e != nil {
		return e
	}
	if s.Elevated || s.Memberships != 0 || s.DatabaseWrite || s.SchemaCreate || s.WritableTables != 0 {
		return errors.New("history reader privilege verification failed: write_capability_present")
	}
	if !s.Login || !s.SchemaUsage || s.UnreadableTables != 0 {
		return errors.New("history reader privilege verification failed")
	}
	fingerprint, e := catalogFingerprint(ctx, tx)
	if e != nil {
		return e
	}
	tag, e := tx.Exec(ctx, `UPDATE mar_schema_ledger SET catalog_sha256=$1 WHERE version=1`, fingerprint)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return errors.New("known schema ledger is missing; cannot record catalog fingerprint")
	}
	return tx.Commit(ctx)
}

// checkLifecycleSchema's own failures. They are plain errors with fixed text;
// the database connection warning recognizes them to keep that text as its detail.
var (
	errSchemaNotInitialized = errors.New("known lifecycle schema is not initialized; no review migration was attempted")
	errSchemaIncompatible   = errors.New("schema compatibility check failed; no review migration was attempted")
)

// CheckLifecycleSchema is used by enabled review runtimes instead of DDL. It
// verifies only the known ledger/catalog; history content is checked by upgrades.
func (db *DB) checkLifecycleSchema(ctx context.Context) error {
	tx, e := db.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if e != nil {
		return e
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var source, expected string
	if e = tx.QueryRow(ctx, `SELECT source_sha256,catalog_sha256 FROM mar_schema_ledger WHERE version=1`).Scan(&source, &expected); e != nil {
		return errSchemaNotInitialized
	}
	actual, e := catalogFingerprint(ctx, tx)
	if e != nil {
		return e
	}
	if expected != actual {
		return errSchemaIncompatible
	}
	if source != SchemaSourceID() {
		migrated, me := forwardMigratedFrom(ctx, tx, SchemaSourceID())
		if me != nil || !migrated {
			return errSchemaIncompatible
		}
	}
	return tx.Commit(ctx)
}
