package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
)

type SQLReceipt struct {
	Operation string                   `json:"operation"`
	Baseline  postgres.InstalledSchema `json:"baseline"`
}

// RunSQL initializes or forward-migrates the history schema and the read-only
// history login. A fresh installation runs MAR_SQL_MODE=initialize; updates
// run MAR_SQL_MODE=migrate during Check after Apply succeeds.
func RunSQL(ctx context.Context, a *AWS, getenv func(string) string) error {
	mode := getenv("MAR_SQL_MODE")
	if mode != "initialize" && mode != "migrate" {
		return errors.New("unsupported SQL mode")
	}
	st, e := a.Store.Read(ctx)
	if e != nil {
		return e
	}
	url, e := postgres.URLFromSecret(getenv(postgres.SecretJSONEnv))
	if e != nil {
		return e
	}
	if getenv("MAR_INIT_STACK_ARN") != st.Binding.AppStack {
		return errors.New("the database setup task belongs to a different installation")
	}
	if e = schemaWindow(st); e != nil {
		return e
	}
	logctx.Phase(ctx, "connect_history_database")
	switch mode {
	case "initialize":
		fresh := st.Binding.Setup
		source, catalog := "", ""
		if !fresh {
			current, e := postgres.ReadLifecycleSchema(ctx, url)
			if e != nil {
				return e
			}
			source, catalog = current.Schema, current.Catalog
		}
		var reader struct {
			Password string `json:"password"`
		}
		if json.Unmarshal([]byte(getenv("MAR_HISTORY_READER_SECRET")), &reader) != nil {
			return errors.New("history reader secret is invalid")
		}
		logctx.Phase(ctx, "apply_schema_transaction")
		if e = postgres.ProvisionLifecycleReader(ctx, url, reader.Password, source, catalog, fresh); e != nil {
			return e
		}
	case "migrate":
		if st.Binding.Setup {
			return errors.New("the database can only be updated after installation has finished")
		}
		logctx.Phase(ctx, "apply_schema_migration")
		if e = postgres.MigrateLifecycleSchema(ctx, url); e != nil {
			return e
		}
	}
	baseline, e := postgres.ReadLifecycleSchema(ctx, url)
	if e != nil {
		return e
	}
	logctx.Phase(ctx, "commit_schema_receipt")
	_, e = a.Cache.Write(ctx, getenv("MAR_SQL_RECEIPT"), SQLReceipt{Operation: getenv("MAR_LIFECYCLE_OPERATION"), Baseline: baseline})
	return e
}

// schemaWindow allows schema initialization during first installation, the
// Apply or Check step of an update, or a plain CloudFormation update by the
// operator while no update is running.
func schemaWindow(st State) error {
	if st.Binding.Setup || st.Operation == nil || st.Operation.Phase != "running" || st.Operation.Step == "apply" || st.Operation.Step == "check" {
		return nil
	}
	return errors.New("schema initialization is not allowed while an update is in its " + stepLabel(st.Operation.Step) + " step")
}

func SQLDeadline(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, 12*time.Minute)
}
