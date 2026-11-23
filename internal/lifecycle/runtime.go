package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dt "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/rdsdata"
	"github.com/aws/aws-sdk-go-v2/service/rdsdata/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

// Updater wires the update steps to AWS.
func (a *AWS) Updater() Updater {
	return Updater{
		Store: a.Store, Stacks: a.CFN, Backups: a.Backup, Drain: a.Drain,
		Writers: func(ctx context.Context) (int, error) {
			writers, e := a.Store.Barrier().Writers(ctx)
			return len(writers), e
		},
		Reviews: a.reviews,
		History: func(ctx context.Context) (string, error) {
			h, e := a.history(ctx)
			return h.Cluster, e
		},
		Release: a.Catalog.Bundle,
		Template: func(ctx context.Context, key string, raw []byte) (string, error) {
			return a.Cache.PutTemplate(ctx, a.Config.Region, key, raw)
		},
		Health: health,
		Vault:  a.Vault, BackupRole: a.BackupRole, DeploymentRole: a.DeploymentRole,
		Signals: Signals{API: a.Dynamo, Table: a.Store.Table}, Tasks: a.SFN,
	}
}

// Controller starts update executions of machine.
func (a *AWS) Controller(machine string) Controller {
	return Controller{Store: a.Store, SFN: a.SFN, Stacks: a.CFN, Machine: machine}
}

type historyOutputs struct {
	Cluster string `json:"historyCluster"`
	Secret  string `json:"historyReaderSecret"`
}

func (a *AWS) history(ctx context.Context) (historyOutputs, error) {
	var h historyOutputs
	if e := a.parameter(ctx, "/multi-agent-reviewer/hosted/outputs", &h); e != nil {
		return h, e
	}
	if h.Cluster == "" || h.Secret == "" {
		return h, errors.New("the application stack does not publish its review history database")
	}
	return h, nil
}

// reviews counts saved reviews through the RDS Data API with the read-only
// history login.
func (a *AWS) reviews(ctx context.Context) (int64, error) {
	h, e := a.history(ctx)
	if e != nil {
		return 0, e
	}
	out, e := a.RDSData.ExecuteStatement(ctx, &rdsdata.ExecuteStatementInput{ResourceArn: aws.String(h.Cluster), SecretArn: aws.String(h.Secret), Database: aws.String("mar"), Sql: aws.String("SELECT count(*) FROM review_runs")})
	if e != nil {
		return 0, e
	}
	if out == nil || len(out.Records) != 1 || len(out.Records[0]) != 1 {
		return 0, errors.New("review count query returned no row")
	}
	count, ok := out.Records[0][0].(*types.FieldMemberLongValue)
	if !ok {
		return 0, errors.New("review count query returned a non-integer")
	}
	return count.Value, nil
}

func health(ctx context.Context, url string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	r, e := http.NewRequestWithContext(ctx, "GET", url, nil)
	if e != nil {
		return e
	}
	out, e := http.DefaultClient.Do(r)
	if e != nil {
		return errors.New("no response")
	}
	defer out.Body.Close()
	if out.StatusCode != 200 {
		return fmt.Errorf("HTTP %d", out.StatusCode)
	}
	return nil
}

type ReplayResult struct {
	Skipped      bool   `json:"skipped"`
	RunID        string `json:"run_id"`
	RepositoryID int64  `json:"repository_id"`
	Pull         int    `json:"pull"`
}

// Replay runs requests that arrived while reviews were paused, retained
// status updates and installation version reporting.
func (a *AWS) Replay(ctx context.Context) error {
	st, e := a.Store.Read(ctx)
	if e != nil {
		return e
	}
	if !st.AdmissionOpen || st.Binding.Setup {
		return nil
	}
	var app struct {
		ReplayFunction string `json:"lifecycleReplayFunction"`
		Table          string `json:"settingsTable"`
	}
	// Binding failure belongs to the affected stage; retained status has its
	// own binding lookup and must still get an independent attempt.
	replayErr := a.parameter(ctx, "/multi-agent-reviewer/hosted/outputs", &app)
	if replayErr == nil && (app.ReplayFunction == "" || app.Table == "") {
		replayErr = errors.New("automatic replay application binding is missing")
	}
	if replayErr == nil {
		replayErr = a.Store.Replay(ctx, func(ctx context.Context, intent Intent) error {
			// IAM invokes the installed app's normal authorization/settings/start code.
			// Its HTTP envelope cannot invoke this private operation.
			out, e := a.Lambda.Invoke(ctx, &lambda.InvokeInput{FunctionName: aws.String(app.ReplayFunction), Payload: mustJSON(map[string]any{"operation": "lifecycle_replay", "intent": intent, "epoch": st.AdmissionEpoch})})
			if e != nil {
				return e
			}
			if out == nil || out.FunctionError != nil {
				return errors.New("waiting request eligibility/start failed; intent remains saved")
			}
			var result ReplayResult
			if json.Unmarshal(out.Payload, &result) != nil {
				return errors.New("waiting request replay result is invalid")
			}
			if result.Skipped {
				return nil
			}
			if result.RunID == "" || result.RepositoryID != intent.RepositoryID || result.Pull != intent.Pull {
				return errors.New("waiting request native identity differs from intent")
			}
			// A StartExecution receipt is not a review admission. Only the real claim
			// proves the request crossed the same atomic maintenance gate; absent claims
			// remain durable, including a start racing maintenance closure.
			claim, e := a.Dynamo.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(app.Table), ConsistentRead: aws.Bool(true), Key: map[string]dt.AttributeValue{"pk": &dt.AttributeValueMemberS{Value: "review-progress"}, "sk": &dt.AttributeValueMemberS{Value: fmt.Sprintf("%d/%d/run/%s", intent.RepositoryID, intent.Pull, result.RunID)}}})
			if e != nil {
				return e
			}
			if claim == nil || len(claim.Item) == 0 {
				return ErrReplayPending
			}
			return nil
		})
	}
	// Intent, retained status and metadata have independent durable obligations.
	// A permanent per-request failure must not starve the other stages.
	statusErr := a.replayStatus(ctx)
	var metadataErr error
	if app.ReplayFunction == "" {
		metadataErr = errors.New("installation version reporting binding is missing")
	} else {
		out, invokeErr := a.Lambda.Invoke(ctx, &lambda.InvokeInput{FunctionName: aws.String(app.ReplayFunction), Payload: mustJSON(map[string]string{"operation": "lifecycle_metadata"})})
		metadataErr = invokeErr
		if metadataErr == nil && (out == nil || out.FunctionError != nil) {
			metadataErr = errors.New("installation version reporting failed; inspect application logs; waiting requests remain durable")
		}
	}
	return errors.Join(replayErr, statusErr, metadataErr)
}

var ErrReplayPending = errors.New("review admission is pending; waiting request remains durable")

func (a *AWS) Summary(ctx context.Context) (Summary, error) {
	// Bound background observations too, leaving room for the independent
	// five-second catalog phase and its terminal cache write. HTTP callers can
	// impose an earlier deadline without poisoning the shared availability cache.
	ctx, cancelSummary := context.WithTimeout(ctx, 10*time.Second)
	defer cancelSummary()
	st, e := a.Store.Read(ctx)
	if e != nil {
		return Summary{}, e
	}
	summary := Summary{Installed: st.Binding.Version, URL: st.Binding.Origin + "/", Checked: time.Now().UTC().Format(time.RFC3339), Ready: !st.Binding.Setup, AdmissionOpen: st.AdmissionOpen}
	pending, e := a.Store.PendingCount(ctx)
	if e != nil {
		return summary, e
	}
	summary.Pending = pending
	if st.Operation != nil && !st.Operation.Terminal() {
		// Phase is the running step, or checks_failed.
		summary.Phase = st.Operation.Phase
		if summary.Phase == "running" {
			summary.Phase = st.Operation.Step
		}
		summary.Available = st.Operation.Target.Version
		summary.Action = "View update progress"
		if summary.Phase == "checks_failed" {
			summary.Action = "View update status"
		}
		return summary, nil
	}
	summary.Action = "Review update"
	var cached availability
	e = a.Store.get(ctx, "availability", &cached)
	if e != nil && !errors.Is(e, ErrMissing) {
		return summary, e
	}
	if e == nil && time.Now().Unix()-cached.Checked < 300 {
		summary.Available = cached.Version
		summary.Blocker = cached.Blocker
		return summary, nil
	}
	lookup, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	target, read := a.Catalog.Latest(lookup, st.Binding)
	next := availability{Checked: time.Now().Unix()}
	if errors.Is(read, ErrUpToDate) {
		next.Version = ""
	} else if read != nil {
		next.Blocker = SafeDiagnostic(read)
		slog.ErrorContext(ctx, "lifecycle_availability_refresh_failed", "error_type", fmt.Sprintf("%T", read))
		// The HTTP edge can end its observation before a background caller's
		// five-second catalog budget. Preserve known state without writing a
		// pretend cache refresh through an expired request context.
		if ctx.Err() != nil {
			summary.Blocker = next.Blocker
			return summary, nil
		}
	} else {
		next.Version = target.Version
	}
	var old any
	if e == nil {
		old = cached
	}
	if e = a.Store.Record(ctx, "availability", next, old); e != nil && !errors.Is(e, ErrStale) {
		return summary, e
	}
	summary.Available = next.Version
	summary.Blocker = next.Blocker
	return summary, nil
}

type availability struct {
	Version string
	Blocker string
	Checked int64
}
type Summary struct {
	AdmissionOpen bool   `json:"-"`
	Installed     string `json:"installed"`
	Available     string `json:"available"`
	URL           string `json:"url"`
	Phase         string `json:"phase"`
	Pending       int    `json:"pending"`
	Action        string `json:"action"`
	Blocker       string `json:"blocker"`
	Checked       string `json:"checked"`
	Ready         bool   `json:"ready"`
}

func (a *AWS) replayStatus(ctx context.Context) error {
	var outputs struct {
		Function string `json:"lifecycleStatusFunction"`
	}
	if e := a.parameter(ctx, "/multi-agent-reviewer/hosted/outputs", &outputs); e != nil {
		return e
	}
	if outputs.Function == "" {
		return errors.New("durable status replay function binding is missing")
	}
	rows, e := a.Store.query(ctx, "status/")
	if e != nil {
		return e
	}
	if len(rows) > 0 {
		logctx.Phase(ctx, "replay_saved_status")
	}
	var cursor struct{ Key string }
	var previous any
	if read := a.Store.get(ctx, "status-replay-cursor", &cursor); read == nil {
		previous = cursor
	} else if !errors.Is(read, ErrMissing) {
		return read
	}
	keyOf := func(row map[string]dt.AttributeValue) string {
		value, _ := row["sk"].(*dt.AttributeValueMemberS)
		if value == nil {
			return ""
		}
		return value.Value
	}
	sort.SliceStable(rows, func(i, j int) bool {
		x, y := keyOf(rows[i]), keyOf(rows[j])
		if (x > cursor.Key) != (y > cursor.Key) {
			return x > cursor.Key
		}
		return x < y
	})
	var failures []error
	for _, row := range rows {
		raw, ok := row["data"].(*dt.AttributeValueMemberS)
		if !ok {
			return errors.New("durable status envelope is invalid")
		}
		cursor.Key = keyOf(row)
		if e = a.Store.Record(ctx, "status-replay-cursor", cursor, previous); e != nil {
			return errors.Join(errors.Join(failures...), e)
		}
		previous = cursor
		out, e := a.Lambda.Invoke(ctx, &lambda.InvokeInput{FunctionName: aws.String(outputs.Function), Payload: []byte(raw.Value)})
		if e != nil {
			failures = append(failures, e)
			continue
		}
		if out == nil || out.FunctionError != nil {
			failures = append(failures, errors.New("saved status replay failed; its durable envelope remains retained"))
			continue
		}
		key := map[string]dt.AttributeValue{"pk": row["pk"], "sk": row["sk"]}
		_, e = a.Dynamo.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []dt.TransactWriteItem{maintenance.Check(a.Store.Table, "writers_open"), {Delete: &dt.Delete{TableName: aws.String(a.Store.Table), Key: key, ConditionExpression: aws.String("#data=:before"), ExpressionAttributeNames: map[string]string{"#data": "data"}, ExpressionAttributeValues: map[string]dt.AttributeValue{":before": raw}}}}})
		if e != nil {
			return e
		}
	}
	return errors.Join(failures...)
}
