package postgres

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestLifecycleReadonlyProbeRejectsConstraintAndPrivilegeDrift(t *testing.T) {
	for _, tc := range []struct{ name, sql string }{
		{"history identity constraint", "ALTER TABLE review_runs DROP CONSTRAINT review_runs_github_commit_matches_head"},
		{"ledger identity constraint", "ALTER TABLE mar_schema_ledger DROP CONSTRAINT mar_schema_ledger_pkey"},
		{"history index", "DROP INDEX review_runs_prepared_at_idx"},
		{"table permission", "GRANT UPDATE ON review_runs TO PUBLIC"},
		{"schema permission", "GRANT CREATE ON SCHEMA public TO PUBLIC"},
		{"default permission", "ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT UPDATE ON TABLES TO PUBLIC"},
		{"row security", "ALTER TABLE review_runs ENABLE ROW LEVEL SECURITY"},
		{"temporary table permission", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url, owner, _ := readerDatabase(t, false)
			ctx := context.Background()
			if err := InitializeLifecycleSchema(ctx, url, "", ""); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadLifecycleSchema(ctx, url); err != nil {
				t.Fatal(err)
			}
			sql := tc.sql
			if sql == "" {
				sql = "REVOKE TEMPORARY ON DATABASE " + pgx.Identifier{mustDatabase(t, url)}.Sanitize() + " FROM PUBLIC"
			}
			if _, err := owner.Exec(ctx, sql); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadLifecycleSchema(ctx, url); err == nil {
				t.Fatal("readonly probe accepted changed schema/privilege contract")
			}
		})
	}
}

func TestLifecycleFreshInitializationRefusesExistingView(t *testing.T) {
	url, owner, _ := readerDatabase(t, false)
	ctx := context.Background()
	if _, err := owner.Exec(ctx, "CREATE VIEW existing_history AS SELECT 7 AS id"); err != nil {
		t.Fatal(err)
	}
	if err := InitializeLifecycleSchema(ctx, url, "", ""); err == nil {
		t.Fatal("existing unversioned database view was adopted")
	}
	var id int
	if err := owner.QueryRow(ctx, "SELECT id FROM existing_history").Scan(&id); err != nil || id != 7 {
		t.Fatalf("existing view changed: id=%d err=%v", id, err)
	}
}

func TestLifecycleUnsupportedMigrationPreservesSchemaLedgerAndHistory(t *testing.T) {
	url, owner, _ := readerDatabase(t, false)
	ctx := context.Background()
	if err := InitializeLifecycleSchema(ctx, url, "", ""); err != nil {
		t.Fatal(err)
	}
	old := strings.Repeat("a", 64)
	if _, err := owner.Exec(ctx, `UPDATE mar_schema_ledger SET source_sha256=$1`, old); err != nil {
		t.Fatal(err)
	}
	var catalog string
	if err := owner.QueryRow(ctx, `SELECT catalog_sha256 FROM mar_schema_ledger WHERE version=1`).Scan(&catalog); err != nil {
		t.Fatal(err)
	}
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	before, err := catalogFingerprint(ctx, tx)
	_ = tx.Rollback(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := InitializeLifecycleSchema(ctx, url, old, catalog); err == nil {
		t.Fatal("unsupported migration was accepted")
	}
	var source, afterCatalog string
	if err := owner.QueryRow(ctx, `SELECT source_sha256,catalog_sha256 FROM mar_schema_ledger WHERE version=1`).Scan(&source, &afterCatalog); err != nil {
		t.Fatal(err)
	}
	tx, err = owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	after, err := catalogFingerprint(ctx, tx)
	_ = tx.Rollback(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if source != old || afterCatalog != catalog || before != after {
		t.Fatal("rejected transition changed source ledger or schema")
	}
}
