package postgres

import (
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/rdsdata"
	"github.com/aws/aws-sdk-go-v2/service/rdsdata/types"
	"github.com/aws/smithy-go"
)

// HistoryReaderRole is the login role the management service uses for its
// fixed history SELECTs. It can read MAR's tables but cannot insert, update,
// delete or truncate review history, or create or alter tables and schemas.
// Like any ordinary PostgreSQL role it keeps built-in PUBLIC capabilities
// unrelated to MAR's tables (for example session settings and built-in
// functions owned by the platform).
const HistoryReaderRole = "mar_history_reader"

// ReaderProvisionAPI is the Data API subset used to provision the reader.
type ReaderProvisionAPI interface {
	BeginTransaction(context.Context, *rdsdata.BeginTransactionInput, ...func(*rdsdata.Options)) (*rdsdata.BeginTransactionOutput, error)
	ExecuteStatement(context.Context, *rdsdata.ExecuteStatementInput, ...func(*rdsdata.Options)) (*rdsdata.ExecuteStatementOutput, error)
	CommitTransaction(context.Context, *rdsdata.CommitTransactionInput, ...func(*rdsdata.Options)) (*rdsdata.CommitTransactionOutput, error)
	RollbackTransaction(context.Context, *rdsdata.RollbackTransactionInput, ...func(*rdsdata.Options)) (*rdsdata.RollbackTransactionOutput, error)
}

// ReaderProvisioner converges the reader role through the Data API as the
// database owner (the master secret). It runs at deployment time, before the
// management service reads history, and is safe to repeat.
type ReaderProvisioner struct {
	API          ReaderProvisionAPI
	Cluster      string
	MasterSecret string
	Database     string
	// Role defaults to HistoryReaderRole; tests use unique roles.
	Role string
	// RetryDelay separates attempts while Aurora resumes (default 5s).
	RetryDelay time.Duration
}

// ReaderProvisionError is MAR-authored. It names the failed step and the AWS
// error code only: database messages can quote statement text, so they never
// reach logs, CloudFormation events or callers.
type ReaderProvisionError struct {
	Step, Code string
	Attempts   int
	// Exhausted reports that provisioning stopped at its deadline while the
	// database was resuming or unavailable; Canceled that its caller ended it.
	Exhausted, Canceled bool
	cause               error
}

func (e *ReaderProvisionError) Error() string {
	message := "history reader provisioning failed at " + e.Step
	if e.Code != "" {
		message += " (" + e.Code + ")"
	}
	if e.Attempts > 0 {
		message += fmt.Sprintf(" after %d %s", e.Attempts, map[bool]string{true: "attempt", false: "attempts"}[e.Attempts == 1])
	}
	if e.Exhausted {
		message += "; the deadline was reached while the database was resuming or unavailable, so retry the deployment"
	}
	if e.Canceled {
		message += "; provisioning was canceled while the database was resuming or unavailable, so retry the deployment"
	}
	return message
}

func (e *ReaderProvisionError) Unwrap() error { return e.cause }

// AuthoredFailure marks the message as MAR-authored (see reviewer.FailureMessage).
func (e *ReaderProvisionError) AuthoredFailure() {}

func provisionFailure(step string, err error) *ReaderProvisionError {
	code := ""
	var api smithy.APIError
	if errors.As(err, &api) {
		code = api.ErrorCode()
	} else if errors.Is(err, context.DeadlineExceeded) {
		code = "deadline_exceeded"
	} else if errors.Is(err, context.Canceled) {
		code = "canceled"
	}
	return &ReaderProvisionError{Step: step, Code: code, cause: err}
}

// The role name and SCRAM verifier reach the server only as bound parameters
// of a transaction-local setting; format() quotes them server-side. Neither
// the password nor its verifier is ever part of statement text.
const readerBindSQL = `SELECT set_config('mar.reader_role', :role, true) AS role, set_config('mar.reader_verifier', :verifier, true) <> '' AS bound`

// PUBLIC must not supply object-creation paths the database owner controls
// either: no CREATE in the schema and no temporary tables. Platform-owned
// built-in function ACLs are not changed. The owner's default privileges extend SELECT to tables
// the finalizer creates later. Default read-only transactions are defence in
// depth; the privileges are the boundary.
const readerProvisionSQL = `DO $provision$
DECLARE
  reader text := current_setting('mar.reader_role');
  verifier text := current_setting('mar.reader_verifier');
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = reader) THEN
    EXECUTE format('ALTER ROLE %I WITH LOGIN NOINHERIT PASSWORD %L', reader, verifier);
  ELSE
    EXECUTE format('CREATE ROLE %I WITH LOGIN NOINHERIT PASSWORD %L', reader, verifier);
  END IF;
  EXECUTE format('ALTER ROLE %I SET default_transaction_read_only = on', reader);
  EXECUTE format('REVOKE CREATE ON SCHEMA public FROM PUBLIC');
  EXECUTE format('REVOKE TEMPORARY ON DATABASE %I FROM PUBLIC', current_database());
  EXECUTE format('GRANT CONNECT ON DATABASE %I TO %I', current_database(), reader);
  EXECUTE format('GRANT USAGE ON SCHEMA public TO %I', reader);
  EXECUTE format('GRANT SELECT ON ALL TABLES IN SCHEMA public TO %I', reader);
  EXECUTE format('ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT ON TABLES TO %I', reader);
END
$provision$`

// The verification fails provisioning unless the database itself confirms
// that the role can log in and read every table, but cannot modify any table,
// create schema objects or temporary tables, hold an elevated attribute, or inherit
// another role's privileges.
const readerVerifySQL = `SELECT r.rolcanlogin AS login,
  r.rolsuper OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication OR r.rolbypassrls OR r.rolinherit AS elevated,
  (SELECT count(*) FROM pg_auth_members m WHERE m.member = r.oid) AS memberships,
  has_database_privilege(r.oid, current_database(), 'CREATE,TEMPORARY') AS database_write,
  has_schema_privilege(r.oid, 'public', 'CREATE') AS schema_create,
  has_schema_privilege(r.oid, 'public', 'USAGE') AS schema_usage,
  (SELECT count(*) FROM pg_tables t WHERE t.schemaname = 'public'
    AND has_table_privilege(r.oid, format('%I.%I', t.schemaname, t.tablename), 'INSERT,UPDATE,DELETE,TRUNCATE,REFERENCES,TRIGGER')) AS writable_tables,
  (SELECT count(*) FROM pg_tables t WHERE t.schemaname = 'public'
    AND NOT has_table_privilege(r.oid, format('%I.%I', t.schemaname, t.tablename), 'SELECT')) AS unreadable_tables
FROM pg_roles r WHERE r.rolname = current_setting('mar.reader_role')`

type readerState struct {
	Login            bool `json:"login"`
	Elevated         bool `json:"elevated"`
	Memberships      int  `json:"memberships"`
	DatabaseWrite    bool `json:"database_write"`
	SchemaCreate     bool `json:"schema_create"`
	SchemaUsage      bool `json:"schema_usage"`
	WritableTables   int  `json:"writable_tables"`
	UnreadableTables int  `json:"unreadable_tables"`
}

// Provision creates or updates the reader with password, retrying while
// Aurora resumes until ctx ends. password must be printable ASCII, which
// SCRAM's SASLprep leaves unchanged.
func (p ReaderProvisioner) Provision(ctx context.Context, password string) error {
	role := p.Role
	if role == "" {
		role = HistoryReaderRole
	}
	if p.API == nil || p.Cluster == "" || p.MasterSecret == "" || p.Database == "" {
		return &ReaderProvisionError{Step: "configuration"}
	}
	if !printableASCII(password) || len(password) < 16 {
		return &ReaderProvisionError{Step: "reader_secret", Code: "invalid_password"}
	}
	verifier, err := scramVerifier(password)
	if err != nil {
		return &ReaderProvisionError{Step: "verifier", cause: err}
	}
	delay := p.RetryDelay
	if delay <= 0 {
		delay = 5 * time.Second
	}
	for attempt := 1; ; attempt++ {
		err := p.attempt(ctx, role, verifier)
		if err == nil {
			slog.InfoContext(ctx, "history_reader_provisioned", "attempt", attempt)
			return nil
		}
		err.Attempts = attempt
		// The context can end while the call itself returns a retryable
		// error; that is the same stop as ending during the wait below.
		retryable := retryableProvision(err) || ctx.Err() != nil && errors.Is(err, ctx.Err())
		retry := retryable && ctx.Err() == nil
		slog.WarnContext(ctx, "history_reader_provision_attempt_failed", "attempt", attempt, "step", err.Step, "code", err.Code, "retry", retry)
		if !retryable {
			return err
		}
		if !retry {
			return stopped(ctx, err)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return stopped(ctx, err)
		case <-timer.C:
		}
	}
}

// stopped records why retrying ended: the deadline or the caller's
// cancellation, never one presented as the other.
func stopped(ctx context.Context, err *ReaderProvisionError) *ReaderProvisionError {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		err.Exhausted = true
	case errors.Is(ctx.Err(), context.Canceled):
		err.Canceled = true
	}
	return err
}

func (p ReaderProvisioner) attempt(ctx context.Context, role, verifier string) *ReaderProvisionError {
	begun, err := p.API.BeginTransaction(ctx, &rdsdata.BeginTransactionInput{ResourceArn: aws.String(p.Cluster), SecretArn: aws.String(p.MasterSecret), Database: aws.String(p.Database)})
	if err != nil {
		return provisionFailure("begin_transaction", err)
	}
	if begun == nil || aws.ToString(begun.TransactionId) == "" {
		return &ReaderProvisionError{Step: "begin_transaction", Code: "missing_transaction"}
	}
	tx := begun.TransactionId
	committed := false
	defer func() {
		if !committed {
			// Bounded best effort; an abandoned Data API transaction expires.
			rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			_, _ = p.API.RollbackTransaction(rollback, &rdsdata.RollbackTransactionInput{ResourceArn: aws.String(p.Cluster), SecretArn: aws.String(p.MasterSecret), TransactionId: tx})
		}
	}()
	execute := func(step, sql string, parameters []types.SqlParameter) (*rdsdata.ExecuteStatementOutput, *ReaderProvisionError) {
		out, err := p.API.ExecuteStatement(ctx, &rdsdata.ExecuteStatementInput{ResourceArn: aws.String(p.Cluster), SecretArn: aws.String(p.MasterSecret), Database: aws.String(p.Database), TransactionId: tx, Sql: aws.String(sql), Parameters: parameters, FormatRecordsAs: types.RecordsFormatTypeJson})
		if err != nil {
			return nil, provisionFailure(step, err)
		}
		return out, nil
	}
	if _, err := execute("bind_reader", readerBindSQL, []types.SqlParameter{
		{Name: aws.String("role"), Value: &types.FieldMemberStringValue{Value: role}},
		{Name: aws.String("verifier"), Value: &types.FieldMemberStringValue{Value: verifier}},
	}); err != nil {
		return err
	}
	if _, err := execute("provision_reader", readerProvisionSQL, nil); err != nil {
		return err
	}
	out, failed := execute("verify_reader", readerVerifySQL, nil)
	if failed != nil {
		return failed
	}
	var states []readerState
	if out == nil || out.FormattedRecords == nil || json.Unmarshal([]byte(*out.FormattedRecords), &states) != nil || len(states) != 1 {
		return &ReaderProvisionError{Step: "verify_reader", Code: "invalid_result"}
	}
	s := states[0]
	if !s.Login || !s.SchemaUsage || s.UnreadableTables != 0 {
		return &ReaderProvisionError{Step: "verify_reader", Code: "read_access_missing"}
	}
	if s.Elevated || s.Memberships != 0 || s.DatabaseWrite || s.SchemaCreate || s.WritableTables != 0 {
		return &ReaderProvisionError{Step: "verify_reader", Code: "write_capability_present"}
	}
	if _, err := p.API.CommitTransaction(ctx, &rdsdata.CommitTransactionInput{ResourceArn: aws.String(p.Cluster), SecretArn: aws.String(p.MasterSecret), TransactionId: tx}); err != nil {
		return provisionFailure("commit_transaction", err)
	}
	committed = true
	return nil
}

// Aurora Serverless v2 reports a paused or scaling cluster with these typed
// Data API errors; each attempt restarts the whole transaction.
func retryableProvision(err *ReaderProvisionError) bool {
	var resuming *types.DatabaseResumingException
	var unavailable *types.DatabaseUnavailableException
	var timeout *types.StatementTimeoutException
	var internal *types.InternalServerErrorException
	return errors.As(err, &resuming) || errors.As(err, &unavailable) || errors.As(err, &timeout) || errors.As(err, &internal)
}

func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return s != ""
}

// scramVerifier builds PostgreSQL's SCRAM-SHA-256 stored verifier (RFC 5802,
// RFC 7677) client-side, as psql's \password does, so the server never sees
// or logs the plaintext password.
func scramVerifier(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	const iterations = 4096
	salted, err := pbkdf2.Key(sha256.New, password, salt, iterations, sha256.Size)
	if err != nil {
		return "", err
	}
	mac := func(key []byte, message string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(message))
		return h.Sum(nil)
	}
	stored := sha256.Sum256(mac(salted, "Client Key"))
	encode := base64.StdEncoding.EncodeToString
	return fmt.Sprintf("SCRAM-SHA-256$%d:%s$%s:%s", iterations, encode(salt), encode(stored[:]), encode(mac(salted, "Server Key"))), nil
}
