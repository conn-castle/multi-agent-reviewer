package postgres

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/rdsdata"
	"github.com/aws/aws-sdk-go-v2/service/rdsdata/types"
	"github.com/jackc/pgx/v5"
)

// transactionalDataAPI executes the provisioner's statements in real
// PostgreSQL transactions, adapting only the Data API's transaction IDs,
// named parameters and JSON records. It records every statement and
// parameter it receives.
type transactionalDataAPI struct {
	conn       *pgx.Conn
	mu         sync.Mutex
	tx         map[string]pgx.Tx
	statements []string
	parameters []string
}

func (a *transactionalDataAPI) BeginTransaction(ctx context.Context, _ *rdsdata.BeginTransactionInput, _ ...func(*rdsdata.Options)) (*rdsdata.BeginTransactionOutput, error) {
	tx, err := a.conn.Begin(ctx)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	id := strconv.Itoa(len(a.tx) + 1)
	if a.tx == nil {
		a.tx = map[string]pgx.Tx{}
	}
	a.tx[id] = tx
	return &rdsdata.BeginTransactionOutput{TransactionId: aws.String(id)}, nil
}

func (a *transactionalDataAPI) ExecuteStatement(ctx context.Context, in *rdsdata.ExecuteStatementInput, _ ...func(*rdsdata.Options)) (*rdsdata.ExecuteStatementOutput, error) {
	a.mu.Lock()
	tx := a.tx[aws.ToString(in.TransactionId)]
	a.statements = append(a.statements, aws.ToString(in.Sql))
	a.mu.Unlock()
	var query func(context.Context, string, ...any) (pgx.Rows, error)
	switch {
	case in.TransactionId == nil:
		query = a.conn.Query // one autocommit statement, as the Data API runs it
	case tx != nil:
		query = tx.Query
	default:
		return nil, &types.TransactionNotFoundException{}
	}
	args := []any{}
	names := map[string]string{}
	for _, p := range in.Parameters {
		value := p.Value.(*types.FieldMemberStringValue).Value
		a.mu.Lock()
		a.parameters = append(a.parameters, value)
		a.mu.Unlock()
		args = append(args, value)
		names[*p.Name] = "$" + strconv.Itoa(len(args))
	}
	sql := regexp.MustCompile(`:[a-z_]+\b`).ReplaceAllStringFunc(aws.ToString(in.Sql), func(name string) string {
		if value, ok := names[name[1:]]; ok {
			return value
		}
		return name
	})
	rows, err := query(ctx, sql, args...)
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

func (a *transactionalDataAPI) take(id *string) pgx.Tx {
	a.mu.Lock()
	defer a.mu.Unlock()
	tx := a.tx[aws.ToString(id)]
	delete(a.tx, aws.ToString(id))
	return tx
}

func (a *transactionalDataAPI) CommitTransaction(ctx context.Context, in *rdsdata.CommitTransactionInput, _ ...func(*rdsdata.Options)) (*rdsdata.CommitTransactionOutput, error) {
	tx := a.take(in.TransactionId)
	if tx == nil {
		return nil, &types.TransactionNotFoundException{}
	}
	return &rdsdata.CommitTransactionOutput{}, tx.Commit(ctx)
}

func (a *transactionalDataAPI) RollbackTransaction(ctx context.Context, in *rdsdata.RollbackTransactionInput, _ ...func(*rdsdata.Options)) (*rdsdata.RollbackTransactionOutput, error) {
	if tx := a.take(in.TransactionId); tx != nil {
		return &rdsdata.RollbackTransactionOutput{}, tx.Rollback(ctx)
	}
	return &rdsdata.RollbackTransactionOutput{}, nil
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
	role = "mar_history_reader_" + id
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

	// First install: the reader exists before the finalizer creates history.
	password := `p'a"ss\w$$o;--rd ` + "`" + `quote$provision$`
	api := &transactionalDataAPI{conn: owner}
	provisioner := ReaderProvisioner{API: api, Cluster: "cluster", MasterSecret: "master", Database: "unused", Role: role}
	if err := provisioner.Provision(ctx, password); err != nil {
		t.Fatalf("provisioning failed: %v", err)
	}
	db, err := Open(ctx, ownerURL) // applies schema.sql as the owner
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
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
	if err := ownerDB.Record(ctx, rec, nil); err != nil {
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
	// The password is never statement text, and neither it nor its SCRAM
	// verifier reaches logs.
	for _, statement := range api.statements {
		if strings.Contains(statement, password) || strings.Contains(statement, "SCRAM-SHA-256$") {
			t.Fatalf("credential material in statement text: %q", statement)
		}
	}
	for _, parameter := range api.parameters {
		if strings.Contains(parameter, password) {
			t.Fatal("plaintext password was sent to the database")
		}
	}
	if strings.Contains(logs.String(), password) || strings.Contains(logs.String(), "SCRAM-SHA-256$") {
		t.Fatalf("credential material in logs: %s", logs.String())
	}

	// Update: provisioning again converges to a new password.
	rotated := "second-generated-password-1234"
	if err := provisioner.Provision(ctx, rotated); err != nil {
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
	_, owner, role := readerDatabase(t, true)
	ctx := context.Background()
	// A role that already exists, created with INHERIT outside provisioning,
	// converges to NOINHERIT rather than keeping its attribute.
	if _, err := owner.Exec(ctx, "CREATE ROLE "+role+" WITH LOGIN INHERIT"); err != nil {
		t.Fatal(err)
	}
	provisioner := ReaderProvisioner{API: &transactionalDataAPI{conn: owner}, Cluster: "cluster", MasterSecret: "master", Database: "unused", Role: role}
	if err := provisioner.Provision(ctx, "first-generated-password-123"); err != nil {
		t.Fatal(err)
	}
	var inherit bool
	if err := owner.QueryRow(ctx, "SELECT rolinherit FROM pg_roles WHERE rolname = $1", role).Scan(&inherit); err != nil || inherit {
		t.Fatalf("existing role kept INHERIT: %v %v", inherit, err)
	}
	// Drift: an operator grants writes. The next deployment must fail loudly.
	if _, err := owner.Exec(ctx, "CREATE TABLE drift (id int); GRANT INSERT ON drift TO "+role); err != nil {
		t.Fatal(err)
	}
	err := provisioner.Provision(ctx, "first-generated-password-123")
	var failure *ReaderProvisionError
	if !errors.As(err, &failure) || failure.Code != "write_capability_present" {
		t.Fatalf("write-capable reader accepted: %v", err)
	}
	// Drift that restores PUBLIC's schema CREATE is repaired by the next
	// provisioning, which then verifies the result.
	if _, err := owner.Exec(ctx, "REVOKE INSERT ON drift FROM "+role+"; GRANT CREATE ON SCHEMA public TO PUBLIC"); err != nil {
		t.Fatal(err)
	}
	if err := provisioner.Provision(ctx, "first-generated-password-123"); err != nil {
		t.Fatalf("repairable drift was not repaired: %v", err)
	}
	var create bool
	if err := owner.QueryRow(ctx, "SELECT has_schema_privilege($1, 'public', 'CREATE')", role).Scan(&create); err != nil || create {
		t.Fatalf("reader kept schema CREATE: %v %v", create, err)
	}
}

// fakeProvisionAPI scripts Data API failures without a database.
type fakeProvisionAPI struct {
	// begin, when set, replaces the scripted errors for every attempt.
	begin       func(context.Context) error
	beginErrors []error
	begins      int
	rollbacks   int
}

func (f *fakeProvisionAPI) BeginTransaction(ctx context.Context, _ *rdsdata.BeginTransactionInput, _ ...func(*rdsdata.Options)) (*rdsdata.BeginTransactionOutput, error) {
	f.begins++
	if f.begin != nil {
		if err := f.begin(ctx); err != nil {
			return nil, err
		}
	} else if len(f.beginErrors) > 0 {
		err := f.beginErrors[0]
		f.beginErrors = f.beginErrors[1:]
		return nil, err
	}
	return &rdsdata.BeginTransactionOutput{TransactionId: aws.String("tx")}, nil
}
func (f *fakeProvisionAPI) ExecuteStatement(_ context.Context, in *rdsdata.ExecuteStatementInput, _ ...func(*rdsdata.Options)) (*rdsdata.ExecuteStatementOutput, error) {
	if strings.HasPrefix(aws.ToString(in.Sql), "DO $provision$") {
		// A database error message can quote the failing statement.
		return nil, &types.DatabaseErrorException{Message: aws.String(`ERROR: permission denied CONTEXT: SQL statement "CREATE ROLE x PASSWORD 'SCRAM-SHA-256$4096:secret'"`)}
	}
	return &rdsdata.ExecuteStatementOutput{FormattedRecords: aws.String(`[{}]`)}, nil
}
func (f *fakeProvisionAPI) CommitTransaction(context.Context, *rdsdata.CommitTransactionInput, ...func(*rdsdata.Options)) (*rdsdata.CommitTransactionOutput, error) {
	return &rdsdata.CommitTransactionOutput{}, nil
}
func (f *fakeProvisionAPI) RollbackTransaction(context.Context, *rdsdata.RollbackTransactionInput, ...func(*rdsdata.Options)) (*rdsdata.RollbackTransactionOutput, error) {
	f.rollbacks++
	return &rdsdata.RollbackTransactionOutput{}, nil
}

func TestHistoryReaderProvisioningRetriesResumeAndSanitizesFailures(t *testing.T) {
	ctx := context.Background()
	api := &fakeProvisionAPI{beginErrors: []error{&types.DatabaseResumingException{Message: aws.String("resuming")}, &types.DatabaseResumingException{Message: aws.String("resuming")}}}
	provisioner := ReaderProvisioner{API: api, Cluster: "cluster", MasterSecret: "master", Database: "mar", RetryDelay: time.Millisecond}
	err := provisioner.Provision(ctx, "generated-password-with-quote'1")
	var failure *ReaderProvisionError
	if !errors.As(err, &failure) || api.begins != 3 || failure.Step != "provision_reader" || failure.Code != "DatabaseErrorException" || api.rollbacks != 1 {
		t.Fatalf("resume retry or failure step: %v begins=%d rollbacks=%d", err, api.begins, api.rollbacks)
	}
	if strings.Contains(err.Error(), "SCRAM") || strings.Contains(err.Error(), "CREATE ROLE") || strings.Contains(err.Error(), "quote'1") {
		t.Fatalf("database message leaked into the error: %q", err)
	}
	// A cluster that stays paused ends at the deadline with an actionable error.
	paused := &fakeProvisionAPI{}
	for i := 0; i < 1000; i++ {
		paused.beginErrors = append(paused.beginErrors, &types.DatabaseResumingException{})
	}
	deadline, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	err = ReaderProvisioner{API: paused, Cluster: "cluster", MasterSecret: "master", Database: "mar", RetryDelay: 5 * time.Millisecond}.Provision(deadline, "generated-password-0123456789")
	if !errors.As(err, &failure) || !failure.Exhausted || !strings.Contains(err.Error(), "retry the deployment") {
		t.Fatalf("paused cluster did not end at the deadline: %v", err)
	}
	for _, invalid := range []string{"", "short", "non-ascii-password-ü-0123"} {
		if err := (ReaderProvisioner{API: api, Cluster: "c", MasterSecret: "m", Database: "d"}).Provision(ctx, invalid); !errors.As(err, &failure) || failure.Step != "reader_secret" {
			t.Fatalf("invalid password %q accepted: %v", invalid, err)
		}
	}
}

// The context ends while the Data API call itself is returning. Whether the
// call reports the database as resuming or returns the context error, the
// stop is classified by why the context ended, with actionable guidance.
func TestHistoryReaderProvisioningClassifiesStopsInsideTheCall(t *testing.T) {
	resuming := func(ctx context.Context) error {
		<-ctx.Done()
		return &types.DatabaseResumingException{Message: aws.String("resuming")}
	}
	contextError := func(ctx context.Context) error {
		<-ctx.Done()
		return fmt.Errorf("operation error RDS Data: BeginTransaction: %w", ctx.Err())
	}
	for _, tc := range []struct {
		name      string
		begin     func(context.Context) error
		cancel    bool
		exhausted bool
		guidance  string
	}{
		{"deadline while resuming", resuming, false, true, "the deadline was reached while the database was resuming or unavailable, so retry the deployment"},
		{"deadline returned by the call", contextError, false, true, "the deadline was reached while the database was resuming or unavailable, so retry the deployment"},
		{"canceled while resuming", resuming, true, false, "provisioning was canceled while the database was resuming or unavailable, so retry the deployment"},
		{"canceled returned by the call", contextError, true, false, "provisioning was canceled while the database was resuming or unavailable, so retry the deployment"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ctx context.Context
			var cancel context.CancelFunc
			if tc.cancel {
				ctx, cancel = context.WithCancel(context.Background())
			} else {
				// An already-expired deadline: deterministic, no timing race.
				ctx, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			}
			defer cancel()
			api := &fakeProvisionAPI{begin: func(c context.Context) error {
				if tc.cancel {
					cancel()
				}
				return tc.begin(c)
			}}
			err := ReaderProvisioner{API: api, Cluster: "cluster", MasterSecret: "master", Database: "mar", RetryDelay: time.Hour}.Provision(ctx, "generated-password-0123456789")
			var failure *ReaderProvisionError
			if !errors.As(err, &failure) || failure.Exhausted != tc.exhausted || failure.Canceled == tc.exhausted || failure.Attempts != 1 || api.begins != 1 {
				t.Fatalf("stop misclassified: %v %+v begins=%d", err, failure, api.begins)
			}
			if !strings.HasSuffix(err.Error(), "after 1 attempt; "+tc.guidance) {
				t.Fatalf("stop lost its guidance: %q", err)
			}
		})
	}
	// A non-retryable failure while the context is live is reported as is.
	api := &fakeProvisionAPI{begin: func(context.Context) error { return &types.BadRequestException{} }}
	err := ReaderProvisioner{API: api, Cluster: "cluster", MasterSecret: "master", Database: "mar"}.Provision(context.Background(), "generated-password-0123456789")
	var failure *ReaderProvisionError
	if !errors.As(err, &failure) || failure.Exhausted || failure.Canceled || err.Error() != "history reader provisioning failed at begin_transaction (BadRequestException) after 1 attempt" {
		t.Fatalf("non-retryable failure: %v", err)
	}
	// Cancellation during the wait between attempts is a cancellation.
	ctx, cancel := context.WithCancel(context.Background())
	waiting := &fakeProvisionAPI{begin: func(context.Context) error {
		go cancel()
		return &types.DatabaseResumingException{}
	}}
	err = ReaderProvisioner{API: waiting, Cluster: "cluster", MasterSecret: "master", Database: "mar", RetryDelay: time.Hour}.Provision(ctx, "generated-password-0123456789")
	if !errors.As(err, &failure) || !failure.Canceled || failure.Exhausted || waiting.begins != 1 {
		t.Fatalf("cancellation during the wait: %v %+v", err, failure)
	}
}
