package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
)

type SQLReceipt struct {
	Operation string                        `json:"operation"`
	Baseline  postgres.PreservationBaseline `json:"baseline"`
}

func RunSQL(ctx context.Context, a *AWS, getenv func(string) string) error {
	st, e := a.Store.Read(ctx)
	if e != nil {
		return e
	}
	mode, id, key := getenv("MAR_SQL_MODE"), getenv("MAR_LIFECYCLE_OPERATION"), getenv("MAR_SQL_RECEIPT")
	url, e := postgres.URLFromSecret(getenv(postgres.SecretJSONEnv))
	if e != nil {
		return e
	}
	if mode == "initialize" {
		stack := getenv("MAR_INIT_STACK_ARN")
		if stack != st.Binding.AppStack {
			return errors.New("schema helper stack is outside installation binding")
		}
		fresh := st.Binding.Setup
		source, catalog := "", ""
		if !fresh {
			if st.Operation == nil || !st.Operation.ApplyStarted || st.Operation.Phase != "apply" || st.WritersOpen || st.AdmissionOpen || st.Operation.Cancel {
				return errors.New("schema initialization has no committed maintenance operation")
			}
			if !strings.HasSuffix(st.Operation.Target.Images["management"], "@"+getenv("MAR_EXPECTED_MANAGEMENT_DIGEST")) {
				return errors.New("schema custom resource differs from accepted management image")
			}
			raw, e := a.Cache.Read(ctx, st.Operation.BaselineKey, 16<<20)
			if e != nil {
				return e
			}
			var baseline SQLReceipt
			if json.Unmarshal(raw, &baseline) != nil {
				return errors.New("source SQL baseline is invalid")
			}
			source = baseline.Baseline.Schema
			catalog = baseline.Baseline.Catalog
		}
		var reader struct {
			Password string `json:"password"`
		}
		if json.Unmarshal([]byte(getenv("MAR_HISTORY_READER_SECRET")), &reader) != nil {
			return errors.New("history reader secret is invalid")
		}
		if e = postgres.ProvisionLifecycleReader(ctx, url, reader.Password, source, catalog, fresh); e != nil {
			return e
		}
		baseline, e := postgres.ReadLifecycleSchema(ctx, url)
		if e != nil {
			return e
		}
		_, e = a.Cache.Write(ctx, key, SQLReceipt{Operation: id, Baseline: baseline})
		return e
	}
	o := st.Operation
	if o == nil || o.ID != id || !o.Hold || st.WritersOpen || st.AdmissionOpen || o.Cancel {
		return errors.New("SQL probe lacks a held quiesced operation")
	}
	if (mode == "baseline" && o.Phase != "backup") || (mode == "verify" && o.Phase != "verify") {
		return errors.New("SQL probe is outside its operation phase")
	}
	// This public helper always uses direct pgx readonly probes, never Data API
	// or postgres.Open. Opening/reading real history tables is the free fixture.
	var runs []string
	if mode == "verify" {
		runs, e = a.fixtureRuns(ctx, o)
		if e != nil {
			return e
		}
	}
	baseline, e := postgres.ReadPreservationExcludingFixtures(ctx, url, runs)
	if e != nil {
		return e
	}
	if mode == "verify" {
		raw, e := a.Cache.Read(ctx, o.BaselineKey, 16<<20)
		if e != nil {
			return e
		}
		var before SQLReceipt
		if json.Unmarshal(raw, &before) != nil {
			return errors.New("retained SQL baseline is invalid")
		}
		if e = postgres.VerifyPreservation(before.Baseline, baseline); e != nil {
			return e
		}
		if baseline.Schema != o.Target.Compatibility.TargetSchema {
			return errors.New("target schema initialization was not confirmed")
		}
	}
	if mode != "baseline" && mode != "verify" {
		return fmt.Errorf("unsupported SQL mode %s", mode)
	}
	_, e = a.Cache.Write(ctx, key, SQLReceipt{Operation: id, Baseline: baseline})
	return e
}
func SQLDeadline(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, 12*time.Minute)
}
