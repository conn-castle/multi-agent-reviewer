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
	if _, e := ReadPreservationBaseline(ctx, url); e == nil {
		t.Fatal("unknown schema was accepted")
	}
	var count int
	if e := owner.QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE schemaname='public'`).Scan(&count); e != nil || count != 0 {
		t.Fatalf("readonly probe applied DDL: count=%d err=%v", count, e)
	}
	if e := InitializeLifecycleSchema(ctx, url, "", ""); e != nil {
		t.Fatal(e)
	}
	_, e := owner.Exec(ctx, `INSERT INTO review_runs(run_id,repository_owner,repository_name,repository_id,pull_request,base_commit,head_commit,merge_base_commit,selected_reviewers,prepared_at,run_manifest_path,run_manifest_size_bytes,run_manifest_sha256) VALUES('aaaaaaaaaaaaaaaa','owner','repo',1,1,$1,$2,$1,ARRAY['codex'],now(),'run-manifest.json',1,$3)`, strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 64))
	if e != nil {
		t.Fatal(e)
	}
	before, e := ReadPreservationBaseline(ctx, url)
	if e != nil {
		t.Fatal(e)
	}
	after, e := ReadPreservationBaseline(ctx, url)
	if e != nil {
		t.Fatal(e)
	}
	if e = VerifyPreservation(before, after); e != nil {
		t.Fatal(e)
	}
	if before.Tables["review_runs"].Rows != 1 {
		t.Fatal("fixture history was not read")
	}
	if _, e = owner.Exec(ctx, `UPDATE review_runs SET run_manifest_sha256=$1`, strings.Repeat("d", 64)); e != nil {
		t.Fatal(e)
	}
	after, e = ReadPreservationBaseline(ctx, url)
	if e != nil {
		t.Fatal(e)
	}
	if VerifyPreservation(before, after) == nil {
		t.Fatal("changed artifact provenance was accepted")
	}
	if _, e = owner.Exec(ctx, `ALTER TABLE review_runs ADD COLUMN unexpected text`); e != nil {
		t.Fatal(e)
	}
	if _, e = ReadPreservationBaseline(ctx, url); e == nil {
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
	if e != nil || schema.Schema == "" || len(schema.Tables) != 0 {
		t.Fatalf("bounded schema provision required history reads: %+v %v", schema, e)
	}
	if _, e = ReadPreservationBaseline(ctx, cfg.String()); e == nil {
		t.Fatal("full preservation verification stopped reading historical content")
	}
}
