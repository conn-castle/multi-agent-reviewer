package postgres

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"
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
