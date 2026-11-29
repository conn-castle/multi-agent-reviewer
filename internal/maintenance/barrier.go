// Package maintenance implements the customer-owned transactional writer barrier.
// Control records have no TTL: a controller outage must never reopen admission.
package maintenance

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

var ErrPaused = errors.New("MAR is paused for an update")

// ErrRefused matches a write check's permanent answer that this writer may
// not write: its registration is finished, rejected, missing or incomplete,
// or the write has no registered owner. Other check failures, such as an
// unreadable lifecycle table, do not match it.
var ErrRefused = errors.New("lifecycle registration refused the write")

type refusal string

func (r refusal) Error() string        { return string(r) }
func (r refusal) Is(target error) bool { return target == ErrRefused }

var ErrConflict = errors.New("maintenance state changed; reload and retry")

const Partition = "lifecycle"
const Control = "control"

const (
	finishedWriterTTL    = 90 * 24 * time.Hour
	rejectedWriterTTL    = 7 * 24 * time.Hour
	maxLambdaWriterLease = 14*time.Minute + 58*time.Second
	maxFinishAttempts    = 4
)

const (
	maxTxConflictAttempts = 5
	txConflictBaseDelay   = 25 * time.Millisecond
	txConflictMaxDelay    = 400 * time.Millisecond
)

type API interface {
	GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error)
	Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error)
}
type Store struct {
	API   API
	Table string
}

// PartitionFor separates untrusted application writes from controller authority.
func PartitionFor(sk string) string {
	if strings.HasPrefix(sk, "finished/") {
		return "lifecycle-writer"
	}
	for _, prefix := range []string{"writer/", "intent/", "delivery/", "provision/", "status/"} {
		if strings.HasPrefix(sk, prefix) {
			return "lifecycle-" + strings.TrimSuffix(prefix, "/")
		}
	}
	if sk == "availability" {
		return "lifecycle-availability"
	}
	return Partition
}
func Key(sk string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"pk": S(PartitionFor(sk)), "sk": S(sk)}
}
func S(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }
func N(v int64) types.AttributeValue {
	return &types.AttributeValueMemberN{Value: strconv.FormatInt(v, 10)}
}

// Check is included in the SAME transaction as the review claim or writer
// registration. Missing lifecycle control fails closed on enabled installations.
func Check(table, gate string) types.TransactWriteItem {
	return types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{TableName: aws.String(table), Key: Key(Control), ConditionExpression: aws.String("#gate = :open"), ExpressionAttributeNames: map[string]string{"#gate": gate}, ExpressionAttributeValues: map[string]types.AttributeValue{":open": &types.AttributeValueMemberBOOL{Value: true}}}}
}
func isTransactionConflict(err error) bool {
	var conflict *types.TransactionConflictException
	if errors.As(err, &conflict) {
		return true
	}
	var canceled *types.TransactionCanceledException
	if !errors.As(err, &canceled) {
		return false
	}
	hasConflict := false
	for _, r := range canceled.CancellationReasons {
		code := aws.ToString(r.Code)
		if code == "TransactionConflict" {
			hasConflict = true
			continue
		}
		if code != "" && code != "None" {
			return false
		}
	}
	return hasConflict
}

func isConditionalCheckFailed(err error) bool {
	var canceled *types.TransactionCanceledException
	if !errors.As(err, &canceled) {
		return false
	}
	for _, r := range canceled.CancellationReasons {
		if aws.ToString(r.Code) == "ConditionalCheckFailed" {
			return true
		}
	}
	return false
}

func Conflict(err error) bool {
	return isTransactionConflict(err) || isConditionalCheckFailed(err)
}

func jitterDelay(delay time.Duration) time.Duration {
	half := delay / 2
	if half <= 0 {
		return delay
	}
	return half + time.Duration(rand.Int64N(int64(half)+1))
}

func transactWithRetry(ctx context.Context, api API, in *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
	var lastErr error
	for attempt := 0; attempt < maxTxConflictAttempts; attempt++ {
		out, err := api.TransactWriteItems(ctx, in)
		if err == nil || !isTransactionConflict(err) {
			return out, err
		}
		lastErr = err
		if attempt+1 == maxTxConflictAttempts {
			break
		}
		delay := txConflictBaseDelay << attempt
		if delay > txConflictMaxDelay {
			delay = txConflictMaxDelay
		}
		timer := time.NewTimer(jitterDelay(delay))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	return nil, lastErr
}

// logRegistrationCancelled records DynamoDB's reason codes, in transaction-item
// order, for a cancelled registration transaction. A failed condition is a
// race the code handles, so it is Info; any other reason is a Warn. It does
// nothing unless err is a cancelled transaction or standalone conflict.
func logRegistrationCancelled(ctx context.Context, operation, kind string, err error) {
	var canceled *types.TransactionCanceledException
	if !errors.As(err, &canceled) {
		var conflict *types.TransactionConflictException
		if !errors.As(err, &conflict) {
			return
		}
		attrs := []slog.Attr{
			slog.String("operation", operation),
			slog.Any("cancellation_reason_codes", []string{"TransactionConflict"}),
		}
		if kind != "" {
			attrs = append(attrs, slog.String("writer_kind", kind))
		}
		slog.LogAttrs(ctx, slog.LevelWarn, "maintenance_registration_cancelled", attrs...)
		return
	}
	level := slog.LevelInfo
	codes := make([]string, len(canceled.CancellationReasons))
	for i, reason := range canceled.CancellationReasons {
		code := aws.ToString(reason.Code)
		if code != "None" && code != "ConditionalCheckFailed" {
			level = slog.LevelWarn
		}
		codes[i] = logctx.Token(code)
	}
	attrs := []slog.Attr{
		slog.String("operation", operation),
		slog.Any("cancellation_reason_codes", codes),
	}
	if kind != "" {
		attrs = append(attrs, slog.String("writer_kind", kind))
	}
	slog.LogAttrs(ctx, level, "maintenance_registration_cancelled", attrs...)
}

func (s Store) Open(ctx context.Context, gate string) (bool, error) {
	if s.Table == "" || s.API == nil {
		return false, errors.New("lifecycle barrier is not configured")
	}
	o, e := s.API.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: Key(Control), ConsistentRead: aws.Bool(true)})
	if e != nil {
		return false, fmt.Errorf("read lifecycle barrier: %w", e)
	}
	if o == nil {
		return false, errors.New("lifecycle barrier response is empty")
	}
	v, ok := o.Item[gate].(*types.AttributeValueMemberBOOL)
	if !ok {
		return false, errors.New("lifecycle barrier is uninitialized")
	}
	return v.Value, nil
}

type Writer struct {
	ID, Kind, Native, Pin             string
	Token, Definition                 string
	TaskARN                           string
	LaunchOwner, LaunchState, Request string
	Started, NotBefore                int64
	// LaunchedAt is when MAR learned that AWS accepted the launch (the
	// launcher received its reply, or the task's ARN was recorded); 0
	// if unknown.
	LaunchedAt int64
}

// Register persists ownership BEFORE any ordinary durable side effect. Native
// workflows/tasks have no expiry. Lambda registrations may be reconciled only
// after the platform's maximum invocation duration plus a safety margin.
func (s Store) Register(ctx context.Context, w Writer, admission bool) error {
	if s.API == nil || s.Table == "" {
		return errors.New("retained lifecycle barrier is not configured")
	}
	if w.ID == "" || w.Kind == "" {
		return errors.New("writer identity is required")
	}
	gate := "writers_open"
	if admission {
		gate = "admission_open"
	}
	item := Key("writer/" + w.ID)
	item["kind"] = S(w.Kind)
	item["native"] = S(w.Native)
	item["pin"] = S(w.Pin)
	item["token"] = S(w.Token)
	item["definition"] = S(w.Definition)
	item["task_arn"] = S(w.TaskARN)
	item["launch_owner"] = S(w.LaunchOwner)
	item["launch_state"] = S(w.LaunchState)
	item["launch_request"] = S(w.Request)
	item["started"] = N(w.Started)
	item["not_before"] = N(w.NotBefore)
	if w.LaunchedAt != 0 {
		item["launched_at"] = N(w.LaunchedAt)
	}
	_, err := transactWithRetry(ctx, s.API, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{Check(s.Table, gate), {Put: &types.Put{TableName: aws.String(s.Table), Item: item, ConditionExpression: aws.String("attribute_not_exists(pk)")}}}})
	if Conflict(err) {
		open, e := s.Open(ctx, gate)
		if e == nil && !open {
			return ErrPaused
		}
		logRegistrationCancelled(ctx, "register", w.Kind, err)
		if e != nil {
			return e
		}
		return ErrConflict
	}
	if err != nil {
		logRegistrationCancelled(ctx, "register", w.Kind, err)
		return fmt.Errorf("register maintenance writer: %w", err)
	}
	return nil
}
func (s Store) Finish(ctx context.Context, id string) error {
	// Archive managed launch identities/receipts under finished/<id> with TTL so
	// Writers() scans only active writer/ rows while re-entry stays bounded.
	for attempt := 0; attempt < maxFinishAttempts; attempt++ {
		out, e := s.API.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: Key("writer/" + id), ConsistentRead: aws.Bool(true)})
		if e != nil {
			return e
		}
		if out == nil || len(out.Item) == 0 {
			_, e = transactWithRetry(ctx, s.API, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{{Delete: &types.Delete{TableName: aws.String(s.Table), Key: Key("writer/" + id)}}}})
			if e != nil {
				return fmt.Errorf("finish maintenance writer: %w", e)
			}
			return nil
		}
		request, _ := out.Item["launch_request"].(*types.AttributeValueMemberS)
		if request == nil || request.Value == "" {
			_, e = transactWithRetry(ctx, s.API, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{{Delete: &types.Delete{TableName: aws.String(s.Table), Key: Key("writer/" + id)}}}})
			if e != nil {
				return fmt.Errorf("finish maintenance writer: %w", e)
			}
			return nil
		}
		archived := maps.Clone(out.Item)
		archived["pk"] = S(PartitionFor("finished/" + id))
		archived["sk"] = S("finished/" + id)
		archived["launch_state"] = S("finished")
		archived["expires"] = N(time.Now().Add(finishedWriterTTL).Unix())

		conds := []string{"attribute_exists(pk)", "launch_request=:request"}
		values := map[string]types.AttributeValue{":request": request}
		for _, attr := range []struct {
			name string
			val  string
		}{
			{"launch_state", ":launch_state"},
			{"launch_response", ":launch_response"},
			{"task_arn", ":task_arn"},
			{"launched_at", ":launched_at"},
		} {
			if v, ok := out.Item[attr.name]; ok {
				conds = append(conds, attr.name+"="+attr.val)
				values[attr.val] = v
			} else {
				conds = append(conds, "attribute_not_exists("+attr.name+")")
			}
		}

		_, e = transactWithRetry(ctx, s.API, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
			{Delete: &types.Delete{
				TableName:                 aws.String(s.Table),
				Key:                       Key("writer/" + id),
				ConditionExpression:       aws.String(strings.Join(conds, " AND ")),
				ExpressionAttributeValues: values,
			}},
			{Put: &types.Put{
				TableName:           aws.String(s.Table),
				Item:                archived,
				ConditionExpression: aws.String("attribute_not_exists(pk)"),
			}},
		}})
		if e == nil {
			return nil
		}
		if !isConditionalCheckFailed(e) {
			return e
		}
		wOut, wErr := s.API.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: Key("writer/" + id), ConsistentRead: aws.Bool(true)})
		if wErr != nil {
			return wErr
		}
		if wOut != nil && len(wOut.Item) > 0 {
			// Another writer updated writer/<id> in-flight; retry with the fresh snapshot.
			continue
		}
		fOut, fErr := s.API.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: Key("finished/" + id), ConsistentRead: aws.Bool(true)})
		if fErr != nil {
			return fErr
		}
		if fOut != nil {
			if finReq, ok := fOut.Item["launch_request"].(*types.AttributeValueMemberS); ok && finReq.Value == request.Value {
				return nil
			}
		}
		return e
	}
	return fmt.Errorf("finish maintenance writer conflicted repeatedly (%s): %w", id, ErrConflict)
}

func (s Store) getWriterOrFinished(ctx context.Context, id string) (string, map[string]types.AttributeValue, error) {
	out, e := s.API.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: Key("writer/" + id), ConsistentRead: aws.Bool(true)})
	if e != nil {
		return "", nil, e
	}
	if out != nil && len(out.Item) > 0 {
		return "writer/" + id, out.Item, nil
	}
	fin, e := s.API.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: Key("finished/" + id), ConsistentRead: aws.Bool(true)})
	if e != nil {
		return "", nil, e
	}
	if fin != nil && len(fin.Item) > 0 {
		return "finished/" + id, fin.Item, nil
	}
	return "", nil, nil
}
func (s Store) Writers(ctx context.Context) ([]Writer, error) {
	return s.writers(ctx, "writer/")
}

// TaskWriters returns the open registrations of directly launched tasks.
func (s Store) TaskWriters(ctx context.Context) ([]Writer, error) {
	return s.writers(ctx, "writer/ecs-")
}

func (s Store) writers(ctx context.Context, prefix string) ([]Writer, error) {
	var result []Writer
	in := &dynamodb.QueryInput{TableName: aws.String(s.Table), ConsistentRead: aws.Bool(true), KeyConditionExpression: aws.String("pk = :pk AND begins_with(sk, :prefix)"), ExpressionAttributeValues: map[string]types.AttributeValue{":pk": S(PartitionFor(prefix)), ":prefix": S(prefix)}}
	for {
		out, err := s.API.Query(ctx, in)
		if err != nil {
			return nil, fmt.Errorf("list maintenance writers: %w", err)
		}
		if out == nil {
			return nil, errors.New("maintenance writer response is empty")
		}
		for _, item := range out.Items {
			w, open, e := writerFrom(item)
			if e != nil {
				return nil, e
			}
			if open {
				result = append(result, w)
			}
		}
		if len(out.LastEvaluatedKey) == 0 {
			return result, nil
		}
		in.ExclusiveStartKey = out.LastEvaluatedKey
	}
}

// Writer strongly reads one registration. open is false when it is missing,
// finished or rejected.
func (s Store) Writer(ctx context.Context, id string) (w Writer, open bool, err error) {
	out, e := s.API.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: Key("writer/" + id), ConsistentRead: aws.Bool(true)})
	if e != nil {
		return Writer{}, false, fmt.Errorf("read maintenance writer: %w", e)
	}
	if out == nil {
		return Writer{}, false, errors.New("maintenance writer response is empty")
	}
	if len(out.Item) == 0 {
		return Writer{}, false, nil
	}
	return writerFrom(out.Item)
}

// ExecutionWriterID is the registration ID of a workflow execution.
func ExecutionWriterID(execution string) string { return "sfn-" + digestString(execution) }

func writerFrom(item map[string]types.AttributeValue) (Writer, bool, error) {
	read := func(k string) string {
		if v, ok := item[k].(*types.AttributeValueMemberS); ok {
			return v.Value
		}
		return ""
	}
	num := func(k string) int64 {
		if v, ok := item[k].(*types.AttributeValueMemberN); ok {
			n, _ := strconv.ParseInt(v.Value, 10, 64)
			return n
		}
		return 0
	}
	if read("launch_state") == "rejected" || read("launch_state") == "finished" {
		return Writer{}, false, nil
	}
	id := read("sk")
	if len(id) <= 7 {
		return Writer{}, false, errors.New("invalid maintenance writer")
	}
	return Writer{ID: id[7:], Kind: read("kind"), Native: read("native"), Pin: read("pin"), Token: read("token"), Definition: read("definition"), TaskARN: read("task_arn"), LaunchOwner: read("launch_owner"), LaunchState: read("launch_state"), Request: read("launch_request"), Started: num("started"), NotBefore: num("not_before"), LaunchedAt: num("launched_at")}, true, nil
}
func LambdaWriter(id string, now time.Time) Writer {
	return Writer{ID: id, Kind: "lambda", Started: now.Unix(), NotBefore: now.Add(maxLambdaWriterLease).Unix()}
}

// CheckEpoch prevents a delayed, unadmitted execution prepared before maintenance
// from admitting with obsolete settings after reopening. Existing claims are
// idempotently returned before this check so running reviews can finish.
// Zero is the initialized epoch, not an exemption for enabled installations.
func CheckEpoch(table string, epoch int64) types.TransactWriteItem {
	check := Check(table, "admission_open")
	check.ConditionCheck.ConditionExpression = aws.String("#gate=:open AND admission_epoch=:epoch")
	check.ConditionCheck.ExpressionAttributeValues[":epoch"] = N(epoch)
	return check
}
func (s Store) Epoch(ctx context.Context) (int64, error) {
	out, e := s.API.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: Key(Control), ConsistentRead: aws.Bool(true)})
	if e != nil {
		return 0, e
	}
	if out == nil {
		return 0, errors.New("retained admission epoch response is empty")
	}
	value, ok := out.Item["admission_epoch"].(*types.AttributeValueMemberN)
	if !ok {
		return 0, errors.New("retained admission epoch is uninitialized")
	}
	epoch, e := strconv.ParseInt(value.Value, 10, 64)
	if e != nil || epoch < 0 {
		return 0, errors.New("retained admission epoch is invalid")
	}
	return epoch, nil
}
