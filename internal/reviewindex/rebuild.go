package reviewindex

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The embedded DDL uses unquoted names. Indexes backing primary keys take
// their constraint's name.
var schemaObject = regexp.MustCompile(`^CREATE (TABLE|VIEW|FUNCTION) mar_index\.([a-z_]+)(\([a-z ,\[\]]+\))?`)
var schemaKey = regexp.MustCompile(`\bCONSTRAINT ([a-z_]+) PRIMARY KEY`)

// dropSchema drops the loader's own schema. It refuses when mar_index holds a
// relation or function the embedded schema does not create, or when something
// outside depends on it, including an outside object PostgreSQL would drop
// automatically with the loader's tables. It does not compare definitions:
// anything attached to the loader's own tables inside mar_index, such as a
// column, constraint, trigger or statistics object, is dropped with them.
func dropSchema(ctx context.Context, tx pgx.Tx) error {
	owned := map[[2]string]bool{}
	names := map[string][]string{}
	for _, line := range strings.Split(schemaSQL, "\n") {
		if match := schemaObject.FindStringSubmatch(line); match != nil {
			kind, name, signature := match[1], match[2], match[3]
			owned[[2]string{kind, name + signature}] = true
			names[kind] = append(names[kind], "mar_index."+name+signature)
		}
		for _, match := range schemaKey.FindAllStringSubmatch(line, -1) {
			owned[[2]string{"index", match[1]}] = true
		}
	}

	// RESTRICT covers external dependencies and objects left in the schema.
	rows, err := tx.Query(ctx, `
		WITH ns AS (SELECT 'mar_index'::regnamespace AS oid)
		SELECT CASE relkind WHEN 'r' THEN 'TABLE' WHEN 'v' THEN 'VIEW' WHEN 'i' THEN 'index' ELSE relkind::text END AS kind,
		       relname::text AS name FROM pg_class, ns WHERE relnamespace=ns.oid
		UNION ALL
		SELECT CASE prokind WHEN 'f' THEN 'FUNCTION' ELSE prokind::text END,
		       proname || '(' || pg_get_function_identity_arguments(pg_proc.oid) || ')' FROM pg_proc, ns WHERE pronamespace=ns.oid
		ORDER BY kind, name`)
	if err != nil {
		return dbError("list index objects", err)
	}
	var unexpected []string
	for rows.Next() {
		var kind, name string
		if err := rows.Scan(&kind, &name); err != nil {
			rows.Close()
			return dbError("read index object", err)
		}
		if !owned[[2]string{kind, name}] {
			unexpected = append(unexpected, fmt.Sprintf("%s %q", kind, "mar_index."+name))
		}
	}
	if err := rows.Err(); err != nil {
		return dbError("read index objects", err)
	}
	if len(unexpected) != 0 {
		return fmt.Errorf("mar_index rebuild refuses unsupported objects %s", strings.Join(unexpected, ", "))
	}

	// PostgreSQL drops a table's automatic and internal dependents with it,
	// even under RESTRICT. Refuse when any of them lives outside mar_index; a
	// table's TOAST storage and schema-less parts such as triggers are its own.
	rows, err = tx.Query(ctx, `
		SELECT DISTINCT o.type || ' ' || o.identity FROM pg_depend d
		JOIN pg_class c ON d.refclassid = 'pg_class'::regclass AND d.refobjid = c.oid AND c.relnamespace = 'mar_index'::regnamespace
		CROSS JOIN LATERAL pg_identify_object(d.classid, d.objid, d.objsubid) o
		WHERE d.deptype IN ('a', 'i') AND o.schema NOT IN ('mar_index', 'pg_toast') ORDER BY 1`)
	if err != nil {
		return dbError("list outside dependents", err)
	}
	outside, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return dbError("read outside dependents", err)
	}
	if len(outside) != 0 {
		return fmt.Errorf("mar_index rebuild refuses to drop outside objects %q with its tables", outside)
	}

	for _, kind := range []string{"VIEW", "TABLE", "FUNCTION"} {
		if len(names[kind]) != 0 {
			if _, err := tx.Exec(ctx, "DROP "+kind+" IF EXISTS "+strings.Join(names[kind], ", ")+" RESTRICT"); err != nil {
				return dbError("rebuild blocked by dependencies while dropping mar_index "+strings.ToLower(kind)+" objects", err)
			}
		}
	}
	if _, err := tx.Exec(ctx, "DROP SCHEMA mar_index RESTRICT"); err != nil {
		var dependency *pgconn.PgError
		if errors.As(err, &dependency) && dependency.Code == "2BP01" && dependency.Detail != "" {
			return fmt.Errorf("mar_index rebuild refuses remaining dependencies %q", dependency.Detail)
		}
		return dbError("drop mar_index schema", err)
	}
	return nil
}
