package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dt "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecstypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lt "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/rdsdata"
	"github.com/aws/aws-sdk-go-v2/service/rdsdata/types"
	"github.com/aws/smithy-go/middleware"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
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
		Migrate:    a.migrate,
		KickReplay: a.kickReplay,
	}
}

// kickReplay runs Replay after an update reopened reviews.
func (a *AWS) kickReplay(ctx context.Context) error {
	if a.ReplayFunction == "" || a.Lambda == nil {
		return nil
	}
	_, e := a.Lambda.Invoke(ctx, &lambda.InvokeInput{
		FunctionName:   aws.String(a.ReplayFunction),
		InvocationType: lt.InvocationTypeEvent,
		Payload:        []byte(`{"reopened":true}`),
	})
	return e
}

func (a *AWS) migrate(ctx context.Context, b Binding, o *Operation, save func() error) (bool, error) {
	if o.Migrated {
		return true, nil
	}
	var hosted struct {
		LifecycleSQL SQLTask `json:"lifecycleSQL"`
	}
	if e := a.parameter(ctx, "/multi-agent-reviewer/hosted/outputs", &hosted); e != nil {
		return false, e
	}
	task := hosted.LifecycleSQL
	if task.Definition == "" || task.Cluster == "" || len(task.Subnets) == 0 || len(task.SecurityGroups) == 0 {
		return false, errors.New("the application stack does not list its database update task")
	}
	if o.MigrationTask == "" {
		if o.MigrationToken == "" {
			o.MigrationToken = fingerprint(o.ID + ":migrate:" + strconv.Itoa(o.Attempt))
			if e := save(); e != nil {
				return false, e
			}
			receipt := "initialization/migration-" + o.MigrationToken + ".json"
			env := []ecstypes.KeyValuePair{
				{Name: aws.String("MAR_SQL_MODE"), Value: aws.String("migrate")},
				{Name: aws.String("MAR_SQL_RECEIPT"), Value: aws.String(receipt)},
				{Name: aws.String("MAR_LIFECYCLE_OPERATION"), Value: aws.String(o.MigrationToken)},
				{Name: aws.String("MAR_INIT_STACK_ARN"), Value: aws.String(b.AppStack)},
				{Name: aws.String("MAR_LIFECYCLE_KEY"), Value: aws.String(a.Cache.KeyARN)},
			}
			request := &ecs.RunTaskInput{
				Cluster:        aws.String(task.Cluster),
				TaskDefinition: aws.String(task.Definition),
				ClientToken:    aws.String(o.MigrationToken),
				StartedBy:      aws.String(o.MigrationToken[:36]),
				Group:          aws.String(b.AppStack),
				LaunchType:     ecstypes.LaunchTypeFargate,
				NetworkConfiguration: &ecstypes.NetworkConfiguration{
					AwsvpcConfiguration: &ecstypes.AwsVpcConfiguration{
						Subnets:        task.Subnets,
						SecurityGroups: task.SecurityGroups,
						AssignPublicIp: ecstypes.AssignPublicIpEnabled,
					},
				},
				Overrides: &ecstypes.TaskOverride{
					ContainerOverrides: []ecstypes.ContainerOverride{
						{Name: aws.String("host"), Environment: env},
					},
				},
			}
			var metadata middleware.Metadata
			logctx.Phase(logctx.With(ctx, "update_operation_id", o.MigrationToken, "stack_arn", logctx.CloudFormationID(b.AppStack)), "launch_migration_task")
			out, start := a.ECS.RunTask(ctx, request, func(options *ecs.Options) {
				options.APIOptions = append(options.APIOptions, maintenance.CaptureLaunchMetadata(&metadata))
			})
			if code, rejected := maintenance.TaskLaunchRejection(start, out, metadata); rejected {
				o.MigrationToken = ""
				_ = save()
				return false, errors.New("AWS rejected the database update task (" + code + ")")
			}
			if start != nil {
				return false, start
			}
			if out == nil || len(out.Failures) > 0 || len(out.Tasks) != 1 {
				o.MigrationToken = ""
				_ = save()
				return false, errors.New("AWS did not confirm that exactly one database update task started; check the tasks in ECS")
			}
			o.MigrationTask = aws.ToString(out.Tasks[0].TaskArn)
			if e := save(); e != nil {
				return false, e
			}
		} else {
			id, e := a.findSQL(ctx, task, o.MigrationToken)
			if e != nil {
				return false, e
			}
			o.MigrationTask = id
			if e := save(); e != nil {
				return false, e
			}
		}
	}
	native, done, e := a.observeStoppedTask(ctx, task.Cluster, o.MigrationTask)
	if e != nil {
		return false, e
	}
	if !done {
		return false, nil
	}
	if !native.Succeeded {
		failedTask := o.MigrationTask
		o.MigrationToken = ""
		o.MigrationTask = ""
		_ = save()
		return false, fmt.Errorf("the database update failed; check the logs for task %s", failedTask)
	}
	receiptKey := "initialization/migration-" + o.MigrationToken + ".json"
	raw, e := a.Cache.Read(ctx, receiptKey, 16<<20)
	if e != nil {
		return false, e
	}
	var receipt SQLReceipt
	if json.Unmarshal(raw, &receipt) != nil || receipt.Operation != o.MigrationToken || !hashPattern.MatchString(receipt.Baseline.Schema) || !hashPattern.MatchString(receipt.Baseline.Catalog) {
		return false, errors.New("the database update did not report a valid result")
	}
	if receipt.Baseline.Schema == postgres.R1SchemaSourceID {
		return false, errors.New("the database update finished but the database is still at the old version")
	}
	o.Migrated = true
	if e := save(); e != nil {
		return false, e
	}
	return true, nil
}

// Controller starts update executions of machine.
func (a *AWS) Controller(machine string) Controller {
	return Controller{Store: a.Store, SFN: a.SFN, Stacks: a.CFN, Machine: machine, KickReplay: a.kickReplay}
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

const maxPendingRequeueAttempts = 3

var (
	replayClaimBackoff  = []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, 1 * time.Second, 1500 * time.Millisecond}
	pendingRequeueDelay = func(attempt int) time.Duration {
		return 5 * time.Second << attempt
	}
)

// Replay runs requests that arrived while reviews were paused and retained
// status updates.
func (a *AWS) Replay(ctx context.Context) error {
	return a.replay(ctx, 0, false)
}

// ReplayEvent handles scheduled, kicked, and delayed self-requeue invocations
// of the replay Lambda. After an update reopened reviews, it also starts the
// automatic model catalog refresh, which the application defers while paused.
func (a *AWS) ReplayEvent(ctx context.Context, raw json.RawMessage) error {
	var ev struct {
		Attempt  int  `json:"attempt"`
		Reopened bool `json:"reopened"`
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &ev)
	}
	if ev.Attempt < 0 {
		ev.Attempt = 0
	}
	return a.replay(ctx, ev.Attempt, ev.Reopened)
}

func (a *AWS) replay(ctx context.Context, attempt int, reopened bool) error {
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
	var appOnce sync.Once
	var appErr error
	loadApp := func() error {
		appOnce.Do(func() {
			appErr = a.parameter(ctx, "/multi-agent-reviewer/hosted/outputs", &app)
			if appErr == nil && (app.ReplayFunction == "" || app.Table == "") {
				appErr = errors.New("starting saved review requests is not configured")
			}
		})
		return appErr
	}
	var catalogErr error
	if reopened {
		// Started first and asynchronously, so saved reviews cannot delay it.
		// Repeating it is safe: it joins a running refresh and skips a current
		// catalog.
		if catalogErr = loadApp(); catalogErr == nil {
			_, catalogErr = a.Lambda.Invoke(ctx, &lambda.InvokeInput{FunctionName: aws.String(app.ReplayFunction), InvocationType: lt.InvocationTypeEvent, Payload: []byte(`{"operation":"catalog_refresh"}`)})
		}
	}
	hasPending := false
	replayErr := a.Store.Replay(ctx, func(ctx context.Context, intent Intent) error {
		if e := loadApp(); e != nil {
			return e
		}
		// IAM invokes the installed app's normal authorization/settings/start code.
		// Its HTTP envelope cannot invoke this private operation.
		out, e := a.Lambda.Invoke(ctx, &lambda.InvokeInput{FunctionName: aws.String(app.ReplayFunction), Payload: mustJSON(map[string]any{"operation": "lifecycle_replay", "intent": intent, "epoch": st.AdmissionEpoch})})
		if e != nil {
			return e
		}
		if out == nil || out.FunctionError != nil {
			return errors.New("the waiting review could not start; the request is still saved")
		}
		var result ReplayResult
		if json.Unmarshal(out.Payload, &result) != nil {
			return errors.New("starting the waiting review returned an invalid result")
		}
		if result.Skipped {
			return nil
		}
		if result.RunID == "" || result.RepositoryID != intent.RepositoryID || result.Pull != intent.Pull {
			return errors.New("the review that started does not match the waiting request")
		}
		// A StartExecution receipt is not a review admission. Only the real claim
		// proves the request crossed the same atomic maintenance gate; poll briefly
		// so a freshly launched execution confirms on pass 1, and requeue if still absent.
		claimed, e := a.waitForReplayClaim(ctx, app.Table, intent, result.RunID)
		if e != nil {
			return e
		}
		if !claimed {
			hasPending = true
			return ErrReplayPending
		}
		return nil
	})
	// The catalog refresh, intents and retained status are independent.
	// A permanent failure of one must not starve the others.
	statusErr := a.replayStatus(ctx)
	if hasPending {
		if attempt >= maxPendingRequeueAttempts {
			slog.WarnContext(ctx, "lifecycle_replay_pending_cap_reached", "attempt", attempt)
		} else {
			if delay := pendingRequeueDelay(attempt); delay > 0 {
				select {
				case <-ctx.Done():
					return errors.Join(catalogErr, replayErr, statusErr, ctx.Err())
				case <-time.After(delay):
				}
			}
			if current, readErr := a.Store.Read(ctx); readErr == nil && current.AdmissionOpen && !current.Binding.Setup {
				target := a.ReplayFunction
				if lc, ok := lambdacontext.FromContext(ctx); ok && lc.InvokedFunctionArn != "" {
					target = lc.InvokedFunctionArn
				}
				if target != "" {
					if _, invErr := a.Lambda.Invoke(ctx, &lambda.InvokeInput{
						FunctionName:   aws.String(target),
						InvocationType: lt.InvocationTypeEvent,
						Payload:        mustJSON(map[string]int{"attempt": attempt + 1}),
					}); invErr != nil {
						slog.WarnContext(ctx, "lifecycle_replay_requeue_failed", "attempt", attempt+1, "reason", SafeDiagnostic(invErr))
					}
				}
			}
		}
	}
	return errors.Join(catalogErr, replayErr, statusErr)
}

func (a *AWS) waitForReplayClaim(ctx context.Context, table string, intent Intent, runID string) (bool, error) {
	key := map[string]dt.AttributeValue{
		"pk": &dt.AttributeValueMemberS{Value: "review-progress"},
		"sk": &dt.AttributeValueMemberS{Value: fmt.Sprintf("%d/%d/run/%s", intent.RepositoryID, intent.Pull, runID)},
	}
	check := func() (bool, error) {
		claim, e := a.Dynamo.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(table), ConsistentRead: aws.Bool(true), Key: key})
		if e != nil {
			return false, e
		}
		return claim != nil && len(claim.Item) > 0, nil
	}
	if ok, e := check(); e != nil || ok {
		return ok, e
	}
	for _, delay := range replayClaimBackoff {
		if delay > 0 {
			select {
			case <-ctx.Done():
				return false, ctx.Err()
			case <-time.After(delay):
			}
		}
		if ok, e := check(); e != nil || ok {
			return ok, e
		}
	}
	return false, nil
}

var ErrReplayPending = errors.New("the review is still waiting to start; the request is still saved")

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
		slog.WarnContext(ctx, "lifecycle_availability_refresh_failed", "error_type", fmt.Sprintf("%T", read))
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
	rows, e := a.Store.query(ctx, "status/")
	if e != nil {
		return e
	}
	if len(rows) == 0 {
		return nil
	}
	var outputs struct {
		Function string `json:"lifecycleStatusFunction"`
	}
	if e := a.parameter(ctx, "/multi-agent-reviewer/hosted/outputs", &outputs); e != nil {
		return e
	}
	if outputs.Function == "" {
		return errors.New("resending saved review statuses is not configured")
	}
	logctx.Phase(ctx, "replay_saved_status")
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
			return errors.New("the saved review status is damaged")
		}
		cursor.Key = keyOf(row)
		if e = a.Store.Record(ctx, "status-replay-cursor", cursor, previous); errors.Is(e, ErrStale) {
			var current struct{ Key string }
			if read := a.Store.get(ctx, "status-replay-cursor", &current); read == nil {
				previous = current
			} else if errors.Is(read, ErrMissing) {
				previous = nil
			} else {
				failures = append(failures, read)
			}
		} else if e != nil {
			return errors.Join(errors.Join(failures...), e)
		} else {
			previous = cursor
		}
		out, e := a.Lambda.Invoke(ctx, &lambda.InvokeInput{FunctionName: aws.String(outputs.Function), Payload: []byte(raw.Value)})
		if e != nil {
			failures = append(failures, e)
			continue
		}
		if out == nil || out.FunctionError != nil {
			failures = append(failures, errors.New("the saved review status could not be sent; it is still saved"))
			continue
		}
		key := map[string]dt.AttributeValue{"pk": row["pk"], "sk": row["sk"]}
		_, e = a.Dynamo.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []dt.TransactWriteItem{maintenance.Check(a.Store.Table, "writers_open"), {Delete: &dt.Delete{TableName: aws.String(a.Store.Table), Key: key, ConditionExpression: aws.String("#data=:before"), ExpressionAttributeNames: map[string]string{"#data": "data"}, ExpressionAttributeValues: map[string]dt.AttributeValue{":before": raw}}}}})
		if maintenance.Conflict(e) {
			open, openErr := a.Store.Barrier().Open(ctx, "writers_open")
			if openErr != nil {
				return errors.Join(errors.Join(failures...), openErr)
			}
			if !open {
				return errors.Join(errors.Join(failures...), maintenance.ErrPaused)
			}
			continue
		}
		if e != nil {
			return errors.Join(errors.Join(failures...), e)
		}
	}
	return errors.Join(failures...)
}
