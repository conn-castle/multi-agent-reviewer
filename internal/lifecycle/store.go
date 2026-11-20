// Package lifecycle owns safe browser upgrades independently of the application.
package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
)

var ErrStale = errors.New("update state changed; reload the review before continuing")
var ErrMissing = errors.New("lifecycle record is missing")

type Store struct {
	API   maintenance.API
	Table string
}
type Binding struct {
	OwnerLogin       string `json:"owner_login"`
	ControllerDigest string `json:"controller_digest"`
	AppTable         string `json:"app_table"`
	Setup            bool   `json:"setup,omitempty"`
	ReplayFunction   string `json:"replay_function,omitempty"`
	Account          string `json:"account"`
	Region           string `json:"region"`
	OwnerID          int64  `json:"owner_id"`
	AppID            int64  `json:"app_id"`
	InstallationID   int64  `json:"installation_id"`
	AppStack         string `json:"app_stack"`
	AssetsStack      string `json:"assets_stack"`
	AppRevision      string `json:"app_revision"`
	AssetsRevision   string `json:"assets_revision"`
	Origin           string `json:"origin"`
	ManagementOrigin string `json:"management_origin"`
	WebhookOrigin    string `json:"webhook_origin"`
	Installed        string `json:"installed"`
	Version          string `json:"version"`
	Schema           string `json:"schema"`
}
type State struct {
	AdmissionEpoch int64      `json:"admission_epoch"`
	Revision       int64      `json:"revision"`
	Binding        Binding    `json:"binding"`
	AdmissionOpen  bool       `json:"admission_open"`
	WritersOpen    bool       `json:"writers_open"`
	Operation      *Operation `json:"operation,omitempty"`
}

// Operation is one update. Phase is running, checks_failed, complete or failed
// (canceled is a terminal phase of earlier releases). Step is the current or
// failed step: prepare, pause, backup, apply, check or resume. An operation
// without a step was stored by the earlier update system; UnmarshalJSON keeps
// it unchanged in earlier, and its workflow no longer exists, so it is finished.
type Operation struct {
	ID        string    `json:"id"`
	Target    Candidate `json:"target"`
	Created   time.Time `json:"created"`
	Updated   time.Time `json:"updated"`
	Phase     string    `json:"phase"`
	Step      string    `json:"step,omitempty"`
	Attempt   int       `json:"attempt"`
	Execution string    `json:"execution"`
	Reviews   *int64    `json:"reviews,omitempty"`
	// Quiesced: Pause finished (no review running, both gates closed).
	// Prepared: Prepare's image job succeeded. Prepare runs beside Pause.
	Quiesced bool `json:"quiesced,omitempty"`
	Prepared bool `json:"prepared,omitempty"`
	// Cleanup: when failure handling first found one of this attempt's
	// change sets still being created or unreadable; it waits from then on
	// for at most cleanupLimit before finishing anyway.
	Cleanup       time.Time            `json:"cleanup,omitzero"`
	Backups       map[string]BackupJob `json:"backups,omitempty"`
	Changes       []StackChange        `json:"changes,omitempty"`
	SchemaReceipt string               `json:"schema_receipt,omitempty"`
	Checked       bool                 `json:"checked,omitempty"`
	Failure       string               `json:"failure,omitempty"`
	earlier       json.RawMessage
}

func (o *Operation) UnmarshalJSON(raw []byte) error {
	type plain Operation
	if e := json.Unmarshal(raw, (*plain)(o)); e != nil {
		return e
	}
	if o.Step == "" {
		o.earlier = append(json.RawMessage(nil), raw...)
	}
	return nil
}

// StackChange is one stack's change set during apply. State is planning, noop,
// ready, executing or updated.
type StackChange struct {
	Stack     string `json:"stack"`
	ChangeSet string `json:"change_set"`
	State     string `json:"state"`
}

func (o Operation) Terminal() bool {
	return o.Phase == "complete" || o.Phase == "failed" || o.Phase == "canceled" || o.earlier != nil
}
func (s Store) Read(ctx context.Context) (State, error) {
	var st State
	err := s.get(ctx, maintenance.Control, &st)
	return st, err
}
func (s Store) get(ctx context.Context, key string, v any) error {
	if s.API == nil || s.Table == "" {
		return errors.New("retained lifecycle storage is not configured")
	}
	out, e := s.API.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: maintenance.Key(key), ConsistentRead: aws.Bool(true)})
	if e != nil {
		return fmt.Errorf("read lifecycle record: %w", e)
	}
	if out == nil {
		return errors.New("empty lifecycle record response")
	}
	if len(out.Item) == 0 {
		return ErrMissing
	}
	d, ok := out.Item["data"].(*types.AttributeValueMemberS)
	if !ok {
		return errors.New("invalid lifecycle record")
	}
	if json.Unmarshal([]byte(d.Value), v) != nil {
		return errors.New("invalid lifecycle record data")
	}
	return nil
}

// Save atomically changes the operation and both admission gates, conditioned
// on the revision that was read.
func (s Store) Save(ctx context.Context, before, after State) error {
	after.Revision = before.Revision + 1
	raw, e := json.Marshal(after)
	if e != nil {
		return e
	}
	if len(raw) > 350000 {
		return errors.New("lifecycle control exceeds safe DynamoDB record size")
	}
	item := maintenance.Key(maintenance.Control)
	item["data"] = maintenance.S(string(raw))
	item["revision"] = maintenance.N(after.Revision)
	item["admission_epoch"] = maintenance.N(after.AdmissionEpoch)
	item["admission_open"] = &types.AttributeValueMemberBOOL{Value: after.AdmissionOpen}
	item["writers_open"] = &types.AttributeValueMemberBOOL{Value: after.WritersOpen}
	p := &types.Put{TableName: aws.String(s.Table), Item: item, ConditionExpression: aws.String("revision = :revision"), ExpressionAttributeValues: map[string]types.AttributeValue{":revision": maintenance.N(before.Revision)}}
	if before.Revision == 0 {
		p.ConditionExpression = aws.String("attribute_not_exists(pk)")
		p.ExpressionAttributeValues = nil
	}
	items := []types.TransactWriteItem{{Put: p}}
	// Each finished update keeps a permanent record.
	if after.Operation != nil && after.Operation.Terminal() && (before.Operation == nil || !before.Operation.Terminal()) {
		history := maintenance.Key("operation/" + after.Operation.ID)
		history["data"] = maintenance.S(string(mustJSON(after.Operation)))
		items = append(items, types.TransactWriteItem{Put: &types.Put{TableName: aws.String(s.Table), Item: history, ConditionExpression: aws.String("attribute_not_exists(pk)")}})
	}
	// An earlier-system operation is kept unchanged, unconditionally, under a
	// key that system never used, so it cannot overwrite or collide with history.
	if old := before.Operation; old != nil && old.earlier != nil {
		earlier := maintenance.Key("earlier-operation/" + old.ID)
		earlier["data"] = maintenance.S(string(old.earlier))
		items = append(items, types.TransactWriteItem{Put: &types.Put{TableName: aws.String(s.Table), Item: earlier}})
	}
	_, e = s.API.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: items})
	if maintenance.Conflict(e) {
		return ErrStale
	}
	if e != nil {
		return fmt.Errorf("save lifecycle control: %w", e)
	}
	return nil
}
func (s Store) Barrier() maintenance.Store { return maintenance.Store{API: s.API, Table: s.Table} }
func (s Store) Initialize(ctx context.Context, b Binding) error {
	if b.Account == "" || b.Region == "" || b.OwnerID <= 0 || b.AppID <= 0 || b.InstallationID <= 0 || b.AppStack == "" || b.AssetsStack == "" || b.Origin == "" || !hashPattern.MatchString(b.Installed) {
		return errors.New("lifecycle installation binding is incomplete")
	}
	old, e := s.Read(ctx)
	if e == nil {
		if fingerprint(old.Binding) != fingerprint(b) {
			return errors.New("lifecycle binding already belongs to another installation or revision")
		}
		return nil
	}
	if !errors.Is(e, ErrMissing) {
		return e
	}
	return s.Save(ctx, State{}, State{Binding: b, AdmissionOpen: !b.Setup, WritersOpen: true})
}

// Record writes one auxiliary record, conditioned on its previous value.
func (s Store) Record(ctx context.Context, key string, value any, before any) error {
	item := maintenance.Key(key)
	item["data"] = maintenance.S(string(mustJSON(value)))
	p := &types.Put{TableName: aws.String(s.Table), Item: item, ConditionExpression: aws.String("attribute_not_exists(pk)")}
	if before != nil {
		p.ConditionExpression = aws.String("#data=:before")
		p.ExpressionAttributeNames = map[string]string{"#data": "data"}
		p.ExpressionAttributeValues = map[string]types.AttributeValue{":before": maintenance.S(string(mustJSON(before)))}
	}
	_, e := s.API.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{{Put: p}}})
	if maintenance.Conflict(e) {
		return ErrStale
	}
	return e
}
func (s Store) query(ctx context.Context, prefix string) ([]map[string]types.AttributeValue, error) {
	in := &dynamodb.QueryInput{TableName: aws.String(s.Table), ConsistentRead: aws.Bool(true), KeyConditionExpression: aws.String("pk = :pk AND begins_with(sk, :prefix)"), ExpressionAttributeValues: map[string]types.AttributeValue{":pk": maintenance.S(maintenance.PartitionFor(prefix)), ":prefix": maintenance.S(prefix)}}
	var rows []map[string]types.AttributeValue
	for {
		out, e := s.API.Query(ctx, in)
		if e != nil {
			return nil, fmt.Errorf("query lifecycle records: %w", e)
		}
		if out == nil {
			return nil, errors.New("empty lifecycle query response")
		}
		rows = append(rows, out.Items...)
		if len(out.LastEvaluatedKey) == 0 {
			return rows, nil
		}
		in.ExclusiveStartKey = out.LastEvaluatedKey
	}
}
func number(item map[string]types.AttributeValue, key string) int64 {
	if v, ok := item[key].(*types.AttributeValueMemberN); ok {
		n, _ := strconv.ParseInt(v.Value, 10, 64)
		return n
	}
	return 0
}
