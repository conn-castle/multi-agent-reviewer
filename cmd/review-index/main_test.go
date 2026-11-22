package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewindex"
	"github.com/jackc/pgx/v5"
)

func TestLoadCommandExitStatusAndReports(t *testing.T) {
	databaseURL := postgres.URLFromEnv()
	if databaseURL == "" {
		t.Skip("MAR_DATABASE_URL is not set")
	}
	target, err := url.Parse(databaseURL)
	if err != nil || (target.Scheme != "postgres" && target.Scheme != "postgresql") {
		t.Fatal("invalid MAR_DATABASE_URL")
	}
	connect, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c, err := pgx.Connect(connect, databaseURL)
	if err != nil {
		t.Fatal("qualification database unavailable")
	}
	name := make([]byte, 8)
	_, _ = rand.Read(name)
	db := "mar_index_command_test_" + hex.EncodeToString(name)
	ident := pgx.Identifier{db}.Sanitize()
	t.Logf("disposable database %s", db)
	if _, err = c.Exec(t.Context(), "CREATE DATABASE "+ident); err != nil {
		_ = c.Close(t.Context())
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if _, err := c.Exec(ctx, "DROP DATABASE "+ident); err != nil {
			t.Error(err)
		}
		if err := c.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	target.Path = "/" + db
	q := target.Query()
	q.Del("database")
	q.Del("dbname")
	target.RawQuery = q.Encode()
	t.Setenv(postgres.DatabaseURLEnv, target.String())
	dir := t.TempDir()
	reportPath := filepath.Join(t.TempDir(), "coverage.json")
	var stdout, stderr bytes.Buffer
	invoke := func(want int, args ...string) {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		if code := run(t.Context(), args, &stdout, &stderr); code != want {
			t.Fatalf("exit %d, want %d, stderr %s", code, want, stderr.String())
		}
	}
	invoke(1, "load", "--source-dir", dir)
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), "source directory has no runs/ directory") {
		t.Fatalf("a source without runs/ must stop the sweep: %s", stderr.String())
	}
	if err = os.Mkdir(filepath.Join(dir, "runs"), 0700); err != nil {
		t.Fatal(err)
	}
	invoke(0, "load", "--source-dir", dir)
	inside := filepath.Join(dir, "runs", "coverage.json")
	invoke(1, "load", "--source-dir", dir, "--report-json", inside)
	if _, err = os.Stat(inside); stdout.Len() != 0 || !os.IsNotExist(err) || !strings.Contains(stderr.String(), "--report-json must name a file outside --source-dir") {
		t.Fatalf("a report inside the source was not refused: %s %v", stderr.String(), err)
	}
	// A symlink into the mirror followed by a parent component still lands
	// inside it, as the kernel resolves the path.
	outside := t.TempDir()
	if err = os.Symlink(filepath.Join(dir, "runs"), filepath.Join(outside, "jump")); err != nil {
		t.Fatal(err)
	}
	invoke(1, "load", "--source-dir", dir, "--report-json", outside+"/jump/../redirected.json")
	if _, err = os.Stat(filepath.Join(dir, "redirected.json")); stdout.Len() != 0 || !os.IsNotExist(err) ||
		!strings.Contains(stderr.String(), "--report-json must name a file outside --source-dir") {
		t.Fatalf("a report reaching the source through a symlink was not refused: %s %v", stderr.String(), err)
	}
	if err = os.MkdirAll(filepath.Join(dir, "runs", "abc123abc123abc1"), 0700); err != nil {
		t.Fatal(err)
	}
	invoke(2, "load", "--source-dir", dir, "--report-json", reportPath)
	if !strings.Contains(stdout.String(), "| Unclassified | 1 | 1 | 0 | 0 | 1 |") || !strings.Contains(stdout.String(), "execution-end/0-0.json") {
		t.Fatal("Markdown coverage is missing the open run")
	}
	b, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	var got reviewindex.Report
	if err = json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Runs["all"].Open != 1 || len(got.Open) != 1 || got.Open[0].RunID != "abc123abc123abc1" {
		t.Fatalf("JSON coverage is missing the open run: %+v", got.Open)
	}
	invoke(1, "load", "--source-dir", dir, "--report-json", filepath.Dir(reportPath))
	if !strings.Contains(stderr.String(), "could not write JSON coverage report") {
		t.Fatal(stderr.String())
	}

	// A run whose transaction fails is reported and the sweep continues, but
	// the command cannot claim a complete sweep.
	index, err := pgx.Connect(t.Context(), target.String())
	if err != nil {
		t.Fatal("disposable database unavailable")
	}
	t.Cleanup(func() { _ = index.Close(context.Background()) })
	if _, err = index.Exec(t.Context(), `CREATE FUNCTION mar_index.refuse() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.run_id='def456def456def4' THEN RAISE EXCEPTION 'refused' USING ERRCODE='23514', TABLE='load_state', CONSTRAINT='refusal_check'; END IF; RETURN NEW; END $$;
		CREATE TRIGGER refuse BEFORE INSERT ON mar_index.load_state FOR EACH ROW EXECUTE FUNCTION mar_index.refuse()`); err != nil {
		t.Fatal(err)
	}
	for _, run := range []string{"def456def456def4", "fff000fff000fff0"} {
		if err = os.MkdirAll(filepath.Join(dir, "runs", run), 0700); err != nil {
			t.Fatal(err)
		}
	}
	invoke(1, "load", "--source-dir", dir, "--report-json", reportPath)
	if !strings.Contains(stderr.String(), "incomplete") || !strings.Contains(stdout.String(), `"runs/def456def456def4/" "load_failed" write load state (PostgreSQL SQLSTATE 23514, table "load_state", constraint "refusal_check")`+"\n") ||
		!strings.Contains(stdout.String(), "| All | 3 | 1 | 1 | 1 | 3 |") {
		t.Fatalf("incomplete sweep report: %s %s", stdout.String(), stderr.String())
	}
	if b, err = os.ReadFile(reportPath); err != nil {
		t.Fatal(err)
	}
	got = reviewindex.Report{}
	if err = json.Unmarshal(b, &got); err != nil || got.Runs["all"].Failed != 1 || got.Runs["all"].Loaded != 1 || !got.Incomplete() {
		t.Fatalf("JSON report of the incomplete sweep: %+v %v", got.Runs, err)
	}

	// A system failure after an earlier run committed stops the sweep with no
	// report, keeping the save error; the later run is never visited.
	if _, err = index.Exec(t.Context(), `CREATE FUNCTION mar_index.full_disk() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.run_id='bbb222bbb222bbb2' THEN RAISE EXCEPTION 'disk full' USING ERRCODE='53100'; END IF; RETURN NEW; END $$;
		CREATE TRIGGER full_disk BEFORE INSERT ON mar_index.load_state FOR EACH ROW EXECUTE FUNCTION mar_index.full_disk()`); err != nil {
		t.Fatal(err)
	}
	for _, run := range []string{"aaa111aaa111aaa1", "bbb222bbb222bbb2", "ccc333ccc333ccc3"} {
		if err = os.MkdirAll(filepath.Join(dir, "runs", run), 0700); err != nil {
			t.Fatal(err)
		}
	}
	stopped := filepath.Join(t.TempDir(), "stopped.json")
	invoke(1, "load", "--source-dir", dir, "--report-json", stopped)
	if stdout.Len() != 0 || !strings.Contains(stderr.String(),
		"load run bbb222bbb222bbb2: sweep stopped, PostgreSQL SQLSTATE 53100 is not a run failure: write load state (PostgreSQL SQLSTATE 53100") {
		t.Fatalf("system failure: stdout %q stderr %q", stdout.String(), stderr.String())
	}
	if _, err = os.Stat(stopped); !os.IsNotExist(err) {
		t.Fatalf("a stopped sweep wrote its JSON report: %v", err)
	}
	var indexed string
	if err = index.QueryRow(t.Context(), `SELECT string_agg(run_id, ',' ORDER BY run_id) FROM mar_index.reviews
		WHERE run_id IN ('aaa111aaa111aaa1', 'bbb222bbb222bbb2', 'ccc333ccc333ccc3')`).Scan(&indexed); err != nil || indexed != "aaa111aaa111aaa1" {
		t.Fatalf("only the earlier run may be indexed: %q %v", indexed, err)
	}
	invoke(1, "load")
	invoke(1, "query")
}

func TestLoadCommandUnreachableDatabase(t *testing.T) {
	const password = "synthetic-unreachable-password"
	t.Setenv(postgres.DatabaseURLEnv, "postgres://index-test:"+password+"@127.0.0.1:1/index-test?sslmode=disable")
	var stdout, stderr bytes.Buffer
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "runs"), 0700); err != nil {
		t.Fatal(err)
	}
	code := run(t.Context(), []string{"load", "--source-dir", dir}, &stdout, &stderr)
	if code != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "could not connect to PostgreSQL using MAR_DATABASE_URL") {
		t.Fatalf("expected a database connection error, got exit %d", code)
	}
	if strings.Contains(stderr.String(), password) {
		t.Fatal("database password appeared in stderr")
	}
}
