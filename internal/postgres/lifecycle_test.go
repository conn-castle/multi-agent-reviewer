package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestLifecycleSchemaProbeNeverInitializesUnknownDatabase(t *testing.T) {
	url, owner, _ := readerDatabase(t, false)
	ctx := context.Background()
	if _, e := ReadLifecycleSchema(ctx, url); e == nil {
		t.Fatal("unknown schema was accepted")
	}
	var count int
	if e := owner.QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE schemaname='public'`).Scan(&count); e != nil || count != 0 {
		t.Fatalf("readonly probe applied DDL: count=%d err=%v", count, e)
	}
	if e := InitializeLifecycleSchema(ctx, url, "", ""); e != nil {
		t.Fatal(e)
	}
	installed, e := ReadLifecycleSchema(ctx, url)
	if e != nil || installed.Schema != SchemaSourceID() {
		t.Fatalf("initialized schema not recognized: %+v %v", installed, e)
	}
	if _, e = owner.Exec(ctx, `ALTER TABLE review_runs ADD COLUMN unexpected text`); e != nil {
		t.Fatal(e)
	}
	if _, e = ReadLifecycleSchema(ctx, url); e == nil {
		t.Fatal("unknown schema drift was accepted")
	}
}
func TestLifecycleSchemaDoesNotAdoptAnExistingUnversionedDatabase(t *testing.T) {
	url, owner, _ := readerDatabase(t, false)
	ctx := context.Background()
	if _, e := owner.Exec(ctx, `CREATE TABLE existing_history(id integer PRIMARY KEY); INSERT INTO existing_history VALUES(7)`); e != nil {
		t.Fatal(e)
	}
	if e := InitializeLifecycleSchema(ctx, url, "", ""); e == nil {
		t.Fatal("existing unversioned data was adopted")
	}
	var id int
	if e := owner.QueryRow(ctx, `SELECT id FROM existing_history`).Scan(&id); e != nil || id != 7 {
		t.Fatalf("existing history changed: %d %v", id, e)
	}
}

func TestLifecycleProvisionMetadataDoesNotRequireHistoricalRowReadPermissions(t *testing.T) {
	databaseURL, owner, role := readerDatabase(t, false)
	ctx := context.Background()
	if e := InitializeLifecycleSchema(ctx, databaseURL, "", ""); e != nil {
		t.Fatal(e)
	}
	if _, e := owner.Exec(ctx, "CREATE ROLE "+role+" LOGIN PASSWORD 'synthetic-metadata-password'"); e != nil {
		t.Fatal(e)
	}
	if _, e := owner.Exec(ctx, "GRANT USAGE ON SCHEMA public TO "+role+"; GRANT SELECT ON mar_schema_ledger TO "+role); e != nil {
		t.Fatal(e)
	}
	// Record the fixture's intentional privilege baseline; history has no grants.
	tx, e := owner.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	catalog, e := catalogFingerprint(ctx, tx)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(ctx, "UPDATE mar_schema_ledger SET catalog_sha256=$1", catalog); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(ctx); e != nil {
		t.Fatal(e)
	}
	cfg, e := url.Parse(databaseURL)
	if e != nil {
		t.Fatal(e)
	}
	cfg.User = url.UserPassword(role, "synthetic-metadata-password")
	metadata, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	schema, e := ReadLifecycleSchema(metadata, cfg.String())
	if e != nil || schema.Schema == "" {
		t.Fatalf("bounded schema provision required history reads: %+v %v", schema, e)
	}
}

// A database installed with another release's schema is reported as such, so
// the operator knows to install a release with the installed schema.
func TestLifecycleSchemaProbeNamesAnotherReleasesSchema(t *testing.T) {
	url, owner, _ := readerDatabase(t, false)
	ctx := context.Background()
	if e := InitializeLifecycleSchema(ctx, url, "", ""); e != nil {
		t.Fatal(e)
	}
	if _, e := owner.Exec(ctx, `UPDATE mar_schema_ledger SET source_sha256=repeat('f',64) WHERE version=1`); e != nil {
		t.Fatal(e)
	}
	if _, e := ReadLifecycleSchema(ctx, url); e == nil || !strings.Contains(e.Error(), "install a release with the installed schema") {
		t.Fatalf("another release's schema was not named: %v", e)
	}
}

func TestLifecycleToleratesForwardMigratedDatabaseAndRejectsDrift(t *testing.T) {
	databaseURL, owner, _ := readerDatabase(t, false)
	ctx := context.Background()
	if e := InitializeLifecycleSchema(ctx, databaseURL, "", ""); e != nil {
		t.Fatal(e)
	}
	r2Source := strings.Repeat("b", 64)
	if _, e := owner.Exec(ctx, `CREATE TABLE IF NOT EXISTS mar_schema_migrations (source_sha256 text PRIMARY KEY)`); e != nil {
		t.Fatal(e)
	}
	if _, e := owner.Exec(ctx, `INSERT INTO mar_schema_migrations(source_sha256) VALUES($1)`, SchemaSourceID()); e != nil {
		t.Fatal(e)
	}
	if _, e := owner.Exec(ctx, `ALTER TABLE review_runs DROP CONSTRAINT review_runs_github_commit_matches_head`); e != nil {
		t.Fatal(e)
	}
	tx, e := owner.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	migratedCatalog, e := catalogFingerprint(ctx, tx)
	_ = tx.Rollback(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if _, e := owner.Exec(ctx, `UPDATE mar_schema_ledger SET source_sha256=$1, catalog_sha256=$2 WHERE version=1`, r2Source, migratedCatalog); e != nil {
		t.Fatal(e)
	}

	t.Setenv("MAR_LIFECYCLE_TABLE", "lifecycle-table")
	got, e := ReadLifecycleSchema(ctx, databaseURL)
	if e != nil || got.Schema != r2Source || got.Catalog != migratedCatalog {
		t.Fatalf("forward-migrated ReadLifecycleSchema failed: %+v %v", got, e)
	}
	db, e := Open(ctx, databaseURL)
	if e != nil {
		t.Fatalf("forward-migrated Open/checkLifecycleSchema failed: %v", e)
	}
	db.Close()
	if e := InitializeLifecycleSchema(ctx, databaseURL, r2Source, migratedCatalog); e != nil {
		t.Fatalf("forward-migrated InitializeLifecycleSchema failed: %v", e)
	}
	if e := ProvisionLifecycleReader(ctx, databaseURL, "synthetic-reader-password-1234", r2Source, migratedCatalog, false); e != nil {
		t.Fatalf("forward-migrated ProvisionLifecycleReader failed: %v", e)
	}
	afterProvision, e := ReadLifecycleSchema(ctx, databaseURL)
	if e != nil || afterProvision.Schema != r2Source {
		t.Fatalf("forward-migrated ledger overwritten by ProvisionLifecycleReader: %+v %v", afterProvision, e)
	}
	if _, e := owner.Exec(ctx, `ALTER TABLE review_runs ADD COLUMN unexpected text`); e != nil {
		t.Fatal(e)
	}
	if _, e := ReadLifecycleSchema(ctx, databaseURL); e == nil {
		t.Fatal("unrecorded drift on forward-migrated DB was accepted by ReadLifecycleSchema")
	}
	if _, e := Open(ctx, databaseURL); e == nil {
		t.Fatal("unrecorded drift on forward-migrated DB was accepted by Open/checkLifecycleSchema")
	}
}

func r1SchemaSQL(t *testing.T) string {
	t.Helper()
	s := strings.Replace(schemaSQL,
		"    run_manifest_path TEXT NOT NULL,",
		"    run_manifest_path TEXT NOT NULL CHECK (run_manifest_path = 'run-manifest.json'),",
		1,
	)
	s = strings.Replace(s,
		"    CHECK (completed_at >= started_at),\n",
		"    CHECK (completed_at >= started_at),\n"+
			"    CONSTRAINT stage_attempts_provider_scope_check CHECK (\n"+
			"        (\n"+
			"            stage = 'provider'\n"+
			"            AND scope IN ('codex', 'claude', 'antigravity', 'grok', 'muse')\n"+
			"        )\n"+
			"        OR (\n"+
			"            stage = 'normalization'\n"+
			"            AND scope = 'aggregate'\n"+
			"        )\n"+
			"    ),\n",
		1,
	)
	idx := strings.Index(s, "\n\nCREATE TABLE IF NOT EXISTS mar_schema_migrations")
	if idx < 0 {
		t.Fatal("mar_schema_migrations not found in schema.sql")
	}
	s = s[:idx+1]
	sum := sha256.Sum256([]byte(s))
	if got := hex.EncodeToString(sum[:]); got != R1SchemaSourceID {
		t.Fatalf("reconstructed R1 schema hash = %s, want %s", got, R1SchemaSourceID)
	}
	return s
}

func TestLifecycleMigratesR1ToR2WithIdenticalCatalogAndRollbackSafety(t *testing.T) {
	ctx := context.Background()
	r1SQL := r1SchemaSQL(t)
	const readerPass = "synthetic-reader-password-1234"

	var r2Schema InstalledSchema
	t.Run("fresh-r2-baseline", func(t *testing.T) {
		r2URL, _, _ := readerDatabase(t, false)
		if e := ProvisionLifecycleReader(ctx, r2URL, readerPass, "", "", true); e != nil {
			t.Fatalf("fresh R2 provision: %v", e)
		}
		var e error
		r2Schema, e = ReadLifecycleSchema(ctx, r2URL)
		if e != nil || r2Schema.Schema != SchemaSourceID() {
			t.Fatalf("fresh R2 ReadLifecycleSchema: %+v %v", r2Schema, e)
		}
	})

	t.Run("r1-apply-and-migrate", func(t *testing.T) {
		// R1 database initialized with R1 DDL + reader role.
		r1URL, r1Owner, role := readerDatabase(t, false)
		if _, e := r1Owner.Exec(ctx, r1SQL); e != nil {
			t.Fatalf("apply R1 DDL: %v", e)
		}
		tx, e := r1Owner.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		if _, e := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS mar_schema_ledger (version integer PRIMARY KEY CHECK(version=1), source_sha256 text NOT NULL, catalog_sha256 text NOT NULL)`); e != nil {
			t.Fatal(e)
		}
		r1Catalog, e := catalogFingerprint(ctx, tx)
		if e != nil {
			t.Fatal(e)
		}
		if _, e := tx.Exec(ctx, `INSERT INTO mar_schema_ledger(version,source_sha256,catalog_sha256) VALUES(1,$1,$2)`, R1SchemaSourceID, r1Catalog); e != nil {
			t.Fatal(e)
		}
		if e := tx.Commit(ctx); e != nil {
			t.Fatal(e)
		}

		// R1 schema is tolerated before migration (Apply phase) and never overwritten
		// by InitializeLifecycleSchema or ProvisionLifecycleReader.
		before, e := ReadLifecycleSchema(ctx, r1URL)
		if e != nil || before.Schema != R1SchemaSourceID {
			t.Fatalf("R1 ReadLifecycleSchema: %+v %v", before, e)
		}
		if e := ProvisionLifecycleReader(ctx, r1URL, readerPass, before.Schema, before.Catalog, false); e != nil {
			t.Fatalf("R1 ProvisionLifecycleReader during Apply: %v", e)
		}
		duringApply, e := ReadLifecycleSchema(ctx, r1URL)
		if e != nil || duringApply.Schema != R1SchemaSourceID {
			t.Fatalf("Apply overwrote R1 source_sha256 (breaks rollback): %+v %v", duringApply, e)
		}

		// Insert a real review row before migration and verify CheckLifecycleSchema works on R1.
		t.Setenv("MAR_LIFECYCLE_TABLE", "lifecycle-table")
		db, e := Open(ctx, r1URL)
		if e != nil {
			t.Fatalf("Open on R1 DB failed: %v", e)
		}
		rec := successfulRecord(uniqueRunID(t), "codexattempt0001", "aggregatenorm000", uniqueReviewID(), time.Now().UTC().Truncate(time.Microsecond))
		if _, e := db.Record(ctx, rec, nil); e != nil {
			t.Fatalf("Record on R1 DB failed: %v", e)
		}
		db.Close()

		// Check step executes MigrateLifecycleSchema.
		if e := MigrateLifecycleSchema(ctx, r1URL); e != nil {
			t.Fatalf("MigrateLifecycleSchema: %v", e)
		}
		migrated, e := ReadLifecycleSchema(ctx, r1URL)
		if e != nil {
			t.Fatalf("ReadLifecycleSchema after migration: %v", e)
		}
		if migrated.Schema != SchemaSourceID() {
			t.Fatalf("migrated schema = %s, want %s", migrated.Schema, SchemaSourceID())
		}
		if migrated.Catalog != r2Schema.Catalog {
			t.Fatalf("migrated catalog = %s, want identical to fresh R2 %s", migrated.Catalog, r2Schema.Catalog)
		}

		// Idempotent re-run succeeds and keeps the exact same ledger/catalog.
		if e := MigrateLifecycleSchema(ctx, r1URL); e != nil {
			t.Fatalf("second MigrateLifecycleSchema: %v", e)
		}
		afterSecond, e := ReadLifecycleSchema(ctx, r1URL)
		if e != nil || afterSecond != migrated {
			t.Fatalf("non-idempotent migration: %+v vs %+v (%v)", afterSecond, migrated, e)
		}

		// mar_schema_migrations records R1SchemaSourceID and history_reader can SELECT it.
		var recordedR1 bool
		if e := r1Owner.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM mar_schema_migrations WHERE source_sha256=$1)`, R1SchemaSourceID).Scan(&recordedR1); e != nil || !recordedR1 {
			t.Fatalf("R1 source not recorded in mar_schema_migrations: recorded=%v err=%v", recordedR1, e)
		}
		reader, e := connectAs(t, r1URL, role, readerPass)
		if e != nil {
			t.Fatalf("reader connect after migration: %v", e)
		}
		defer reader.Close(ctx)
		if _, e := reader.Exec(ctx, `SELECT count(*) FROM mar_schema_migrations`); e != nil {
			t.Fatalf("reader cannot read mar_schema_migrations: %v", e)
		}
		var runCount int
		if e := reader.QueryRow(ctx, `SELECT count(*) FROM review_runs WHERE run_id=$1`, rec.Run.RunID).Scan(&runCount); e != nil || runCount != 1 {
			t.Fatalf("existing review_runs row missing after migration: count=%d err=%v", runCount, e)
		}
	})

	t.Run("drifted-r1-rejected", func(t *testing.T) {
		driftURL, driftOwner, _ := readerDatabase(t, false)
		if _, e := driftOwner.Exec(ctx, r1SQL); e != nil {
			t.Fatal(e)
		}
		if _, e := driftOwner.Exec(ctx, `CREATE TABLE mar_schema_ledger (version integer PRIMARY KEY CHECK(version=1), source_sha256 text NOT NULL, catalog_sha256 text NOT NULL)`); e != nil {
			t.Fatal(e)
		}
		if _, e := driftOwner.Exec(ctx, `INSERT INTO mar_schema_ledger VALUES(1,$1,$2)`, R1SchemaSourceID, strings.Repeat("0", 64)); e != nil {
			t.Fatal(e)
		}
		if e := MigrateLifecycleSchema(ctx, driftURL); e == nil {
			t.Fatal("MigrateLifecycleSchema accepted drifted R1 schema")
		}
	})
}

func startDropProxy(t *testing.T, targetAddr string, drops *atomic.Int32) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			clientConn, err := listener.Accept()
			if err != nil {
				return
			}
			if drops.Add(-1) >= 0 {
				_ = clientConn.Close()
				continue
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				serverConn, err := net.DialTimeout("tcp", targetAddr, 5*time.Second)
				if err != nil {
					return
				}
				defer serverConn.Close()
				var copyWG sync.WaitGroup
				copyWG.Add(2)
				go func() {
					defer copyWG.Done()
					_, _ = io.Copy(serverConn, c)
					if tc, ok := serverConn.(*net.TCPConn); ok {
						_ = tc.CloseWrite()
					}
				}()
				go func() {
					defer copyWG.Done()
					_, _ = io.Copy(c, serverConn)
					if tc, ok := c.(*net.TCPConn); ok {
						_ = tc.CloseWrite()
					}
				}()
				copyWG.Wait()
			}(clientConn)
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		wg.Wait()
	})
	return listener.Addr().String()
}

func TestLifecycleSchemaOperationsRetryResumingAuroraAndFailOnPermanentErrors(t *testing.T) {
	ctx := context.Background()
	r1SQL := r1SchemaSQL(t)
	r1URL, r1Owner, _ := readerDatabase(t, false)
	if _, e := r1Owner.Exec(ctx, r1SQL); e != nil {
		t.Fatalf("apply R1 DDL: %v", e)
	}
	tx, e := r1Owner.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if _, e := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS mar_schema_ledger (version integer PRIMARY KEY CHECK(version=1), source_sha256 text NOT NULL, catalog_sha256 text NOT NULL)`); e != nil {
		t.Fatal(e)
	}
	r1Catalog, e := catalogFingerprint(ctx, tx)
	if e != nil {
		t.Fatal(e)
	}
	if _, e := tx.Exec(ctx, `INSERT INTO mar_schema_ledger(version,source_sha256,catalog_sha256) VALUES(1,$1,$2)`, R1SchemaSourceID, r1Catalog); e != nil {
		t.Fatal(e)
	}
	if e := tx.Commit(ctx); e != nil {
		t.Fatal(e)
	}

	parsed, e := url.Parse(r1URL)
	if e != nil {
		t.Fatal(e)
	}
	var drops atomic.Int32
	proxyAddr := startDropProxy(t, parsed.Host, &drops)
	proxyParsed := *parsed
	proxyParsed.Host = proxyAddr
	proxyURL := proxyParsed.String()

	t.Run("recovers-from-transient-drops", func(t *testing.T) {
		prev := resumeRetry
		resumeRetry = 20 * time.Millisecond
		defer func() { resumeRetry = prev }()

		drops.Store(2)
		got, e := ReadLifecycleSchema(ctx, proxyURL)
		if e != nil || got.Schema != R1SchemaSourceID {
			t.Fatalf("ReadLifecycleSchema did not recover from transient drops: %+v %v", got, e)
		}
		if drops.Load() > 0 {
			t.Fatalf("expected all transient drops to be hit, remaining=%d", drops.Load())
		}

		drops.Store(2)
		if e := MigrateLifecycleSchema(ctx, proxyURL); e != nil {
			t.Fatalf("MigrateLifecycleSchema did not recover from transient drops: %v", e)
		}
		if drops.Load() > 0 {
			t.Fatalf("expected all transient drops to be hit during migrate, remaining=%d", drops.Load())
		}
		migrated, e := ReadLifecycleSchema(ctx, r1URL)
		if e != nil || migrated.Schema != SchemaSourceID() {
			t.Fatalf("post-retry migrated schema mismatch: %+v %v", migrated, e)
		}
	})

	t.Run("permanent-errors-fail-immediately", func(t *testing.T) {
		prev := resumeRetry
		resumeRetry = 2 * time.Second
		defer func() { resumeRetry = prev }()

		badPass := *parsed
		badPass.User = url.UserPassword(parsed.User.Username(), "wrong-password-for-28p01")
		start := time.Now()
		err := MigrateLifecycleSchema(ctx, badPass.String())
		elapsed := time.Since(start)
		var pgErr *pgconn.PgError
		if err == nil || !errors.As(err, &pgErr) || pgErr.Code != "28P01" {
			t.Fatalf("expected 28P01 auth error, got %v", err)
		}
		if elapsed >= time.Second {
			t.Fatalf("permanent 28P01 error retried unnecessarily (%s)", elapsed)
		}

		missingDB := *parsed
		missingDB.Path = "/nonexistent_mar_db_3d000"
		start = time.Now()
		_, err = ReadLifecycleSchema(ctx, missingDB.String())
		elapsed = time.Since(start)
		if err == nil || !errors.As(err, &pgErr) || pgErr.Code != "3D000" {
			t.Fatalf("expected 3D000 missing DB error, got %v", err)
		}
		if elapsed >= time.Second {
			t.Fatalf("permanent 3D000 error retried unnecessarily (%s)", elapsed)
		}
	})
}
