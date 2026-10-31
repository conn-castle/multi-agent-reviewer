package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dt "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sf "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"log/slog"
	"sort"
	"strings"
	"time"
)

type taskOwner struct {
	Execution string `json:"execution"`
	NotBefore int64  `json:"not_before"`
}

func (a *AWS) Tick(ctx context.Context, in Tick, machine string) (TickResult, error) {
	invocation, ok := lambdacontext.FromContext(ctx)
	if !ok {
		return TickResult{}, errors.New("lifecycle worker requires bounded Lambda identity")
	}
	key := "task/" + invocation.AwsRequestID
	owner := taskOwner{Execution: in.Execution, NotBefore: time.Now().Add(16 * time.Minute).Unix()}
	if e := a.Store.Record(ctx, key, owner, nil); e != nil && !errors.Is(e, ErrStale) {
		return TickResult{}, e
	}
	defer func() {
		if e := a.Store.DeleteRecord(context.WithoutCancel(ctx), key); e != nil {
			slog.ErrorContext(ctx, "lifecycle_task_finish_failed", "task", key, "reason", SafeDiagnostic(e))
		}
	}()
	result, e := (Worker{Controller: a.Controller(machine), Tasks: a}).Tick(ctx, in)
	if errors.Is(e, ErrStale) {
		return TickResult{Operation: in.Operation}, nil
	}
	return result, e
}
func (a *AWS) Failure(ctx context.Context, in Tick) error {
	st, e := a.Store.Read(ctx)
	if e != nil {
		return e
	}
	if st.Operation == nil || st.Operation.ID != in.Operation || st.Operation.Execution != in.Execution || st.Operation.Terminal() {
		return ErrStale
	}
	next := st
	o := *st.Operation
	next.Operation = &o
	switch o.Phase {
	case "prepare", "prepare_failed":
		o.Phase = "prepare_failed"
		o.Subphase = ""
	case "apply":
		o.Phase = "apply_failed"
	case "plan":
		o.Phase = "plan_failed"
	case "verify":
		o.Phase = "checks_failed"
	default:
		o.Phase = "backup_failed"
	}
	o.Failure = "AWS could not confirm this phase. Review the saved execution, task and build diagnostics before retrying."
	o.Updated = time.Now().UTC()
	return a.Store.Save(ctx, st, next)
}

// ReconcileControl repairs an unconfirmed initial start and records unexpected
// native terminal failures without clearing maintenance or recovery holds.
func (a *AWS) ReconcileControl(ctx context.Context, machine string) error {
	st, e := a.Store.Read(ctx)
	if e != nil {
		return e
	}
	o := st.Operation
	if o == nil || o.Terminal() {
		return nil
	}
	out, e := a.Controller(machine).describe(ctx, &sfn.DescribeExecutionInput{ExecutionArn: aws.String(o.Execution)})
	var missing *sf.ExecutionDoesNotExist
	if errors.As(e, &missing) {
		return a.Controller(machine).EnsureExecution(ctx, o.ID)
	}
	if e != nil {
		return e
	}
	if out == nil {
		return errors.New("lifecycle execution reconciliation is empty")
	}
	if out.Status == sf.ExecutionStatusRunning || out.Status == sf.ExecutionStatusPendingRedrive {
		return nil
	}
	if !strings.HasSuffix(o.Phase, "_failed") {
		if e = a.Failure(ctx, Tick{Operation: o.ID, Execution: o.Execution}); e != nil {
			return e
		}
		st, e = a.Store.Read(ctx)
		if e != nil {
			return e
		}
		o = st.Operation
	}
	if o.Cancel && !o.ApplyStarted {
		if e = a.Store.taskFree(ctx, o.Execution); errors.Is(e, ErrTaskPending) {
			return nil
		} else if e != nil {
			return fmt.Errorf("reconcile cancellation task ownership: %w", e)
		}
		return a.Controller(machine).Action(ctx, st.Binding.OwnerID, st.Revision, "cancel")
	}
	return nil
}

type ReplayResult struct {
	Skipped      bool   `json:"skipped"`
	RunID        string `json:"run_id"`
	RepositoryID int64  `json:"repository_id"`
	Pull         int    `json:"pull"`
}

func (a *AWS) Replay(ctx context.Context, machine string) error {
	if e := a.ReconcileControl(ctx, machine); e != nil {
		return e
	}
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

func (a *AWS) Expire(ctx context.Context) error {
	rows, e := a.Store.query(ctx, "backup/")
	if e != nil {
		return e
	}
	var failures []error
	for _, row := range rows {
		if e := a.expireRow(ctx, row); e != nil {
			label := "invalid ownership record"
			if key, ok := row["sk"].(*dt.AttributeValueMemberS); ok && strings.HasPrefix(key.Value, "backup/") && hashPattern.MatchString(strings.TrimPrefix(key.Value, "backup/")) {
				label = key.Value
			}
			failures = append(failures, fmt.Errorf("managed backup expiry (%s): %w", label, e))
		}
	}
	return errors.Join(failures...)
}

func (a *AWS) expireRow(ctx context.Context, row map[string]dt.AttributeValue) error {
	raw, ok := row["data"].(*dt.AttributeValueMemberS)
	if !ok {
		return errors.New("managed backup ownership record is invalid")
	}
	var m Backup
	if json.Unmarshal([]byte(raw.Value), &m) != nil {
		return errors.New("managed backup manifest is invalid")
	}
	if time.Now().Before(m.Expires) {
		return nil
	}
	st, e := a.Store.Read(ctx)
	if e != nil {
		return e
	}
	var operation Operation
	if st.Operation != nil && st.Operation.ID == m.Operation {
		operation = *st.Operation
	} else if e = a.Store.get(ctx, "operation/"+m.Operation, &operation); e != nil {
		return e
	}
	if !operation.Terminal() || operation.Hold {
		return nil
	}
	before := m
	before.Resources = append([]BackupResource(nil), m.Resources...)
	m.Hold = false
	b := a.Backups
	b.BeforeDelete = func(ctx context.Context, current *Backup, index int) error {
		current.Resources[index].DeleteAuthorized = true
		if e := a.Store.Record(ctx, "backup/"+current.ID, *current, before); e != nil {
			return e
		}
		before = *current
		before.Resources = append([]BackupResource(nil), current.Resources...)
		return nil
	}
	expired := b.Expire(ctx, &m, time.Now().UTC(), false)
	if expired == nil && !m.CacheExpired {
		expired = a.expireCache(ctx, m)
		if expired == nil {
			m.CacheExpired = true
		}
	}
	save := a.Store.Record(ctx, "backup/"+m.ID, m, before)
	if expired != nil || save != nil {
		return errors.Join(expired, save)
	}
	return nil
}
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
		summary.Phase = st.Operation.Phase
		if st.Operation.Hold {
			summary.Installed += " (last verified)"
		}
		summary.Available = st.Operation.Target.DisplayVersion()
		summary.Action = "View update progress"
		if strings.HasSuffix(summary.Phase, "_failed") {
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
	if read != nil {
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
		next.Version = target.DisplayVersion()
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

// Versioned recovery objects have no provider TTL. Delete only the exact newly
// managed backup namespace after the same authoritative operation hold check.
func (a *AWS) expireCache(ctx context.Context, m Backup) error {
	if !hashPattern.MatchString(m.ID) || !hashPattern.MatchString(m.Operation) || m.Account != a.Cache.Account {
		return errors.New("recovery object expiry ownership is invalid")
	}
	prefix := "operations/" + m.Operation + "/backups/" + m.ID + "/"
	for {
		out, e := a.S3.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String(a.Cache.Bucket), ExpectedBucketOwner: aws.String(m.Account), Prefix: aws.String(prefix), MaxKeys: aws.Int32(100)})
		if e != nil {
			return e
		}
		if out == nil {
			return errors.New("recovery object expiry returned no inventory")
		}
		if len(out.Versions) == 0 && len(out.DeleteMarkers) == 0 {
			return nil
		}
		for _, v := range out.Versions {
			if !strings.HasPrefix(aws.ToString(v.Key), prefix) || aws.ToString(v.VersionId) == "" {
				return errors.New("recovery object expiry escaped owned namespace")
			}
			if _, e = a.S3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(a.Cache.Bucket), ExpectedBucketOwner: aws.String(m.Account), Key: v.Key, VersionId: v.VersionId}); e != nil {
				return e
			}
		}
		for _, v := range out.DeleteMarkers {
			if !strings.HasPrefix(aws.ToString(v.Key), prefix) || aws.ToString(v.VersionId) == "" {
				return errors.New("recovery marker expiry escaped owned namespace")
			}
			if _, e = a.S3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(a.Cache.Bucket), ExpectedBucketOwner: aws.String(m.Account), Key: v.Key, VersionId: v.VersionId}); e != nil {
				return e
			}
		}
	}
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
