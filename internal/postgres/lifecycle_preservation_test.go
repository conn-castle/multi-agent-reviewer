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
			if _, err := ReadPreservationBaseline(ctx, url); err != nil {
				t.Fatal(err)
			}
			sql := tc.sql
			if sql == "" {
				sql = "REVOKE TEMPORARY ON DATABASE " + pgx.Identifier{mustDatabase(t, url)}.Sanitize() + " FROM PUBLIC"
			}
			if _, err := owner.Exec(ctx, sql); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadPreservationBaseline(ctx, url); err == nil {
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

func TestPreservationRechecksOriginalHistoryWithMultipleFixtureAdditions(t *testing.T) {
	databaseURL, owner, _ := readerDatabase(t, false)
	ctx := context.Background()
	if e := InitializeLifecycleSchema(ctx, databaseURL, "", ""); e != nil {
		t.Fatal(e)
	}
	insert := func(run string) {
		t.Helper()
		_, e := owner.Exec(ctx, `INSERT INTO review_runs(run_id,repository_owner,repository_name,repository_id,pull_request,base_commit,head_commit,merge_base_commit,selected_reviewers,prepared_at,run_manifest_path,run_manifest_size_bytes,run_manifest_sha256) VALUES($1,'owner','repo',1,1,$2,$2,$2,ARRAY['codex'],now(),'run-manifest.json',1,$3)`, run, strings.Repeat("a", 40), strings.Repeat("b", 64))
		if e != nil {
			t.Fatal(e)
		}
		_, e = owner.Exec(ctx, `INSERT INTO stage_attempts(run_id,scope,reviewer_id,stage,attempt_id,outcome,classification,model,reasoning,started_at,completed_at,elapsed_ms,manifest_path,manifest_size_bytes,manifest_sha256) VALUES($1,'codex','codex','provider','attempt000000001','failed','native_failed','fixture','high',now(),now(),0,'manifest.json',1,$2)`, run, strings.Repeat("c", 64))
		if e != nil {
			t.Fatal(e)
		}
	}
	insert("original00000001")
	before, e := ReadPreservationBaseline(ctx, databaseURL)
	if e != nil {
		t.Fatal(e)
	}
	var runs []string
	for _, run := range []string{"fixture000000001", "fixture000000002", "fixture000000003"} {
		insert(run)
		runs = append(runs, run)
		after, e := ReadPreservationExcludingFixtures(ctx, databaseURL, runs)
		if e != nil {
			t.Fatal(e)
		}
		if e = VerifyPreservation(before, after); e != nil {
			t.Fatal(e)
		}
	}
	// An original identity cannot be exempted, even when supplied as a fixture.
	after, e := ReadPreservationExcludingFixtures(ctx, databaseURL, append(runs, "original00000001"))
	if e != nil {
		t.Fatal(e)
	}
	if VerifyPreservation(before, after) == nil {
		t.Fatal("original row was exemptible")
	}
}

func TestFixtureExclusionsStillRejectEachIndependentOriginalMutation(t *testing.T) {
	for _, sql := range []string{
		`UPDATE review_runs SET run_manifest_sha256=repeat('d',64) WHERE run_id='original00000001'`,
		`UPDATE stage_attempts SET manifest_sha256=repeat('e',64) WHERE run_id='original00000001'`,
		`DELETE FROM stage_attempts WHERE run_id='original00000001'`,
		`DELETE FROM stage_attempts WHERE run_id='original00000001'; DELETE FROM review_runs WHERE run_id='original00000001'`,
	} {
		t.Run(sql, func(t *testing.T) {
			databaseURL, owner, _ := readerDatabase(t, false)
			ctx := context.Background()
			if e := InitializeLifecycleSchema(ctx, databaseURL, "", ""); e != nil {
				t.Fatal(e)
			}
			_, e := owner.Exec(ctx, `INSERT INTO review_runs(run_id,repository_owner,repository_name,repository_id,pull_request,base_commit,head_commit,merge_base_commit,selected_reviewers,prepared_at,run_manifest_path,run_manifest_size_bytes,run_manifest_sha256) VALUES('original00000001','owner','repo',1,1,repeat('a',40),repeat('a',40),repeat('a',40),ARRAY['codex'],now(),'run-manifest.json',1,repeat('b',64)); INSERT INTO stage_attempts(run_id,scope,reviewer_id,stage,attempt_id,outcome,classification,model,reasoning,started_at,completed_at,elapsed_ms,manifest_path,manifest_size_bytes,manifest_sha256) VALUES('original00000001','codex','codex','provider','attempt000000001','failed','native_failed','fixture','high',now(),now(),0,'manifest.json',1,repeat('c',64))`)
			if e != nil {
				t.Fatal(e)
			}
			before, e := ReadPreservationBaseline(ctx, databaseURL)
			if e != nil {
				t.Fatal(e)
			}
			if _, e = owner.Exec(ctx, `INSERT INTO review_runs(run_id,repository_owner,repository_name,repository_id,pull_request,base_commit,head_commit,merge_base_commit,selected_reviewers,prepared_at,run_manifest_path,run_manifest_size_bytes,run_manifest_sha256) VALUES('fixture000000001','owner','repo',1,1,repeat('a',40),repeat('a',40),repeat('a',40),ARRAY['codex'],now(),'run-manifest.json',1,repeat('b',64))`); e != nil {
				t.Fatal(e)
			}
			unchanged, e := ReadPreservationExcludingFixtures(ctx, databaseURL, []string{"fixture000000001"})
			if e != nil {
				t.Fatal(e)
			}
			if e = VerifyPreservation(before, unchanged); e != nil {
				t.Fatal(e)
			}
			if _, e = owner.Exec(ctx, sql); e != nil {
				t.Fatal(e)
			}
			after, e := ReadPreservationExcludingFixtures(ctx, databaseURL, []string{"fixture000000001"})
			if e != nil {
				t.Fatal(e)
			}
			if VerifyPreservation(before, after) == nil {
				t.Fatal("original mutation escaped fixture-aware preservation")
			}
		})
	}
}
