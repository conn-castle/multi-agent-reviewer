package postgres

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/rdsdata"
	"github.com/aws/aws-sdk-go-v2/service/rdsdata/types"
	"github.com/jackc/pgx/v5"
)

// transactionalDataAPI runs history queries in PostgreSQL and adapts
// named parameters and JSON results to the Data API contract.
type transactionalDataAPI struct{ conn *pgx.Conn }

func (a *transactionalDataAPI) ExecuteStatement(ctx context.Context, in *rdsdata.ExecuteStatementInput, _ ...func(*rdsdata.Options)) (*rdsdata.ExecuteStatementOutput, error) {
	args := []any{}
	names := map[string]string{}
	for _, p := range in.Parameters {
		value := p.Value.(*types.FieldMemberStringValue).Value
		args = append(args, value)
		names[*p.Name] = "$" + strconv.Itoa(len(args))
	}
	sql := regexp.MustCompile(`:[a-z_]+\b`).ReplaceAllStringFunc(aws.ToString(in.Sql), func(name string) string {
		if value, ok := names[name[1:]]; ok {
			return value
		}
		return name
	})
	rows, err := a.conn.Query(ctx, sql, args...)
	if err != nil {
		return nil, &types.DatabaseErrorException{Message: aws.String(err.Error())}
	}
	defer rows.Close()
	records := []map[string]any{}
	for rows.Next() {
		values, err := rows.Values()
		if err != nil {
			return nil, err
		}
		record := map[string]any{}
		for i, value := range values {
			record[rows.FieldDescriptions()[i].Name] = value
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, &types.DatabaseErrorException{Message: aws.String(err.Error())}
	}
	data, _ := json.Marshal(records)
	return &rdsdata.ExecuteStatementOutput{FormattedRecords: aws.String(string(data))}, nil
}

// readerDatabase creates a disposable database and reader role for this test
// on the qualification server and removes them afterwards. With auroraOwner
// the database belongs to a NOSUPERUSER CREATEROLE CREATEDB role, as Aurora's
// master user does, and every provisioning statement runs as that role, so a
// local superuser cannot mask a privilege the platform would refuse.
func readerDatabase(t *testing.T, auroraOwner bool) (ownerURL string, owner *pgx.Conn, role string) {
	t.Helper()
	base := URLFromEnv()
	if base == "" {
		t.Skip("MAR_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal("qualification database is unavailable")
	}
	suffix := make([]byte, 6)
	_, _ = rand.Read(suffix)
	id := hex.EncodeToString(suffix)
	name := "mar_reader_test_" + id
	role = HistoryReaderRole
	var exists bool
	if err := admin.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname=$1)", role).Scan(&exists); err != nil || exists {
		admin.Close(ctx)
		t.Fatalf("reader privilege tests require an unused role %s on the qualification server: %v", role, err)
	}
	cfg, err := pgx.ParseConfig(base)
	if err != nil {
		t.Fatal(err)
	}
	ownerRole := ""
	if auroraOwner {
		secret := make([]byte, 16)
		_, _ = rand.Read(secret)
		ownerRole = "mar_owner_test_" + id
		cfg.User, cfg.Password = ownerRole, hex.EncodeToString(secret)
		if _, err := admin.Exec(ctx, "CREATE ROLE "+ownerRole+" WITH LOGIN NOSUPERUSER CREATEROLE CREATEDB NOBYPASSRLS NOREPLICATION PASSWORD '"+cfg.Password+"'"); err != nil {
			t.Fatal(err)
		}
	}
	create := "CREATE DATABASE " + name
	if auroraOwner {
		create += " OWNER " + ownerRole
	}
	if _, err := admin.Exec(ctx, create); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		_, _ = admin.Exec(ctx, "DROP ROLE IF EXISTS "+role)
		if ownerRole != "" {
			_, _ = admin.Exec(ctx, "DROP ROLE IF EXISTS "+ownerRole)
		}
		admin.Close(ctx)
	})
	cfg.Database = name
	owner, err = pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { owner.Close(ctx) })
	var super bool
	if err := owner.QueryRow(ctx, "SELECT rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&super); err != nil || super == auroraOwner {
		t.Fatalf("database owner superuser=%v, want %v (%v)", super, !auroraOwner, err)
	}
	ownerURL = (&url.URL{Scheme: "postgres", User: url.UserPassword(cfg.User, cfg.Password), Host: net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port))), Path: "/" + name, RawQuery: "sslmode=disable"}).String()
	return ownerURL, owner, role
}

func mustDatabase(t *testing.T, url string) string {
	t.Helper()
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Database
}

func connectAs(t *testing.T, ownerURL, role, password string) (*pgx.Conn, error) {
	t.Helper()
	cfg, err := pgx.ParseConfig(ownerURL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.User, cfg.Password = role, password
	return pgx.ConnectConfig(context.Background(), cfg)
}

func TestHistoryReaderCanOnlySelectTablesCreatedBeforeOrAfterProvisioning(t *testing.T) {
	for _, tc := range []struct {
		name        string
		auroraOwner bool
	}{{"aurora-like non-superuser owner", true}, {"local superuser owner", false}} {
		t.Run(tc.name, func(t *testing.T) {
			ownerURL, owner, role := readerDatabase(t, tc.auroraOwner)
			checkReaderBoundary(t, ownerURL, owner, role)
		})
	}
}

func checkReaderBoundary(t *testing.T, ownerURL string, owner *pgx.Conn, role string) {
	ctx := context.Background()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	// The live initializer provisions the role and its default privileges.
	password := `p'a"ss\w$$o;--rd ` + "`" + `quote$provision$`
	if err := ProvisionLifecycleReader(ctx, ownerURL, password, "", "", true); err != nil {
		t.Fatalf("provisioning failed: %v", err)
	}
	if _, err := owner.Exec(ctx, "CREATE TABLE later_history (id int)"); err != nil {
		t.Fatal(err)
	}
	reader, err := connectAs(t, ownerURL, role, password)
	if err != nil {
		t.Fatalf("reader could not log in with its quote-containing password: %v", err)
	}
	defer reader.Close(ctx)
	// The management service's fixed history query works as the reader.
	ownerDB, err := Open(ctx, ownerURL)
	if err != nil {
		t.Fatal(err)
	}
	rec := successfulRecord(uniqueRunID(t), "providerattempt1", "normalizeattemp1", uniqueReviewID(), time.Now().UTC().Truncate(time.Microsecond))
	if _, err := ownerDB.Record(ctx, rec, nil); err != nil {
		t.Fatal(err)
	}
	ownerDB.Close()
	history := &History{API: &transactionalDataAPI{conn: reader}, Cluster: "cluster", Secret: "reader"}
	if records, err := history.List(ctx, HistoryQuery{Repositories: []int64{rec.Run.RepositoryID}}); err != nil || len(records) != 1 || records[0].Run.RunID != rec.Run.RunID {
		t.Fatalf("reader history query: %d %v", len(records), err)
	}
	for _, table := range []string{"review_runs", "stage_attempts", "later_history"} {
		if _, err := reader.Exec(ctx, "SELECT count(*) FROM "+table); err != nil {
			t.Fatalf("reader cannot read %s: %v", table, err)
		}
	}
	// Writes and DDL fail by privilege, even after leaving the read-only default.
	for _, statement := range []string{
		"INSERT INTO later_history VALUES (1)",
		"UPDATE review_runs SET pull_request = 2",
		"DELETE FROM stage_attempts",
		"TRUNCATE later_history",
		"CREATE TABLE forged (id int)",
		"CREATE TEMP TABLE forged_temp (id int)",
		"ALTER TABLE later_history ADD COLUMN forged int",
		"DROP TABLE later_history",
		"COMMENT ON TABLE review_runs IS 'forged'",
		"CREATE SCHEMA forged",
	} {
		for _, mode := range []string{"", "SET TRANSACTION READ WRITE; "} {
			tx, err := reader.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if mode != "" {
				if _, err := tx.Exec(ctx, "SET TRANSACTION READ WRITE"); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := tx.Exec(ctx, statement); err == nil {
				t.Fatalf("reader executed %q (mode %q)", statement, mode)
			}
			_ = tx.Rollback(ctx)
		}
	}
	if _, err := connectAs(t, ownerURL, role, "wrong-password-0000"); err == nil {
		t.Fatal("reader logged in with a wrong password")
	}
	// Neither the password nor the SCRAM verifier reaches logs.
	if strings.Contains(logs.String(), password) || strings.Contains(logs.String(), "SCRAM-SHA-256$") {
		t.Fatalf("credential material in logs: %s", logs.String())
	}

	// Update: provisioning again converges to a new password.
	if _, err := owner.Exec(ctx, "DROP TABLE later_history"); err != nil {
		t.Fatal(err)
	}
	rotated := "second-generated-password-1234"
	if err := ProvisionLifecycleReader(ctx, ownerURL, rotated, "", "", true); err != nil {
		t.Fatalf("re-provisioning failed: %v", err)
	}
	if _, err := connectAs(t, ownerURL, role, password); err == nil {
		t.Fatal("previous password still works after re-provisioning")
	}
	updated, err := connectAs(t, ownerURL, role, rotated)
	if err != nil {
		t.Fatalf("reader could not log in after re-provisioning: %v", err)
	}
	updated.Close(ctx)
}

func TestHistoryReaderProvisioningFailsWhenTheDatabaseGrantsWrites(t *testing.T) {
	ownerURL, owner, role := readerDatabase(t, true)
	ctx := context.Background()
	// A role that already exists, created with INHERIT outside provisioning,
	// converges to NOINHERIT rather than keeping its attribute.
	if _, err := owner.Exec(ctx, "CREATE ROLE "+role+" WITH LOGIN INHERIT"); err != nil {
		t.Fatal(err)
	}
	provision := func() error {
		return ProvisionLifecycleReader(ctx, ownerURL, "first-generated-password-123", "", "", true)
	}
	if err := provision(); err != nil {
		t.Fatal(err)
	}
	var inherit bool
	if err := owner.QueryRow(ctx, "SELECT rolinherit FROM pg_roles WHERE rolname = $1", role).Scan(&inherit); err != nil || inherit {
		t.Fatalf("existing role kept INHERIT: %v %v", inherit, err)
	}
	// The fixture qualifies the changed catalog so the privilege check runs
	// instead of stopping earlier at the ledger's drift check.
	qualifyCatalog := func() {
		t.Helper()
		tx, err := owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		fingerprint, err := catalogFingerprint(ctx, tx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, "UPDATE mar_schema_ledger SET catalog_sha256=$1 WHERE version=1", fingerprint); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// Drift: an operator grants writes. The next deployment must fail loudly.
	if _, err := owner.Exec(ctx, "GRANT INSERT ON review_runs TO "+role); err != nil {
		t.Fatal(err)
	}
	qualifyCatalog()
	err := provision()
	if err == nil || err.Error() != "history reader privilege verification failed: write_capability_present" {
		t.Fatalf("expected write-capability verification failure: %v", err)
	}
	// Further drift restores PUBLIC schema CREATE. Provisioning must revoke it.
	if _, err := owner.Exec(ctx, "REVOKE INSERT ON review_runs FROM "+role+"; GRANT CREATE ON SCHEMA public TO PUBLIC"); err != nil {
		t.Fatal(err)
	}
	qualifyCatalog()
	if err := provision(); err != nil {
		t.Fatalf("provisioning did not recover after restoring privileges: %v", err)
	}
	var create bool
	if err := owner.QueryRow(ctx, "SELECT has_schema_privilege($1, 'public', 'CREATE')", role).Scan(&create); err != nil || create {
		t.Fatalf("reader kept schema CREATE: %v %v", create, err)
	}
}

func TestProvisionLifecycleReaderRefusesInvalidPasswordsBeforeConnecting(t *testing.T) {
	for _, password := range []string{"short", "long enough but nonprintable\n"} {
		if err := ProvisionLifecycleReader(t.Context(), "", password, "", "", true); err == nil || err.Error() != "history reader password is invalid" {
			t.Fatalf("invalid password reached database provisioning: %v", err)
		}
	}
}
