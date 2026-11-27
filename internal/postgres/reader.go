package postgres

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
)

// HistoryReaderRole is the login role the management service uses for its
// fixed history SELECTs. It can read MAR's tables but cannot insert, update,
// delete or truncate review history, or create or alter tables and schemas.
// Like any ordinary PostgreSQL role it keeps built-in PUBLIC capabilities
// unrelated to MAR's tables (for example session settings and built-in
// functions owned by the platform).
const HistoryReaderRole = "mar_history_reader"

// PUBLIC must not supply object-creation paths the database owner controls
// either: no CREATE in the schema and no temporary tables. Platform-owned
// built-in function ACLs are not changed. The owner's default privileges extend SELECT to tables
// the Publish task creates later. Default read-only transactions are defence in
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
