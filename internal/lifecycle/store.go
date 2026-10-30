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
	RecoveryOrigin   string `json:"recovery_origin"`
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
type Operation struct {
	RecoveryRequired  bool              `json:"recovery_required,omitempty"`
	PersistedRevision int64             `json:"-"`
	ID                string            `json:"id"`
	Target            Candidate         `json:"target"`
	Source            Binding           `json:"source"`
	Readiness         string            `json:"readiness"`
	Created           time.Time         `json:"created"`
	Updated           time.Time         `json:"updated"`
	Phase             string            `json:"phase"`
	Subphase          string            `json:"subphase"`
	PreviousAdmission bool              `json:"previous_admission"`
	PreviousWriters   bool              `json:"previous_writers"`
	Cancel            bool              `json:"cancel"`
	ApplyStarted      bool              `json:"apply_started"`
	Hold              bool              `json:"hold"`
	Attempt           int               `json:"attempt"`
	Execution         string            `json:"execution"`
	Predecessor       string            `json:"predecessor,omitempty"`
	Native            map[string]string `json:"native"`
	FixtureKeys       []string          `json:"fixture_keys,omitempty"`
	PlanHash          string            `json:"plan_hash"`
	Backup            *Backup           `json:"backup,omitempty"`
	BaselineKey       string            `json:"baseline_key"`
	VerificationKey   string            `json:"verification_key"`
	Failure           string            `json:"failure,omitempty"`
}

func (o Operation) Terminal() bool { return o.Phase == "complete" || o.Phase == "canceled" }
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

// Save atomically changes phase, cancellation ownership and both admission
// gates. Cancellation and the first apply compete on the same revision.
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
	if after.Operation != nil && (after.Operation.Phase == "verify" || after.Operation.Phase == "checks_failed") && !after.Operation.Cancel && after.Operation.Hold {
		item["fixture_execution"] = maintenance.S(after.Operation.Native["fixture-execution"])
		item["fixture_definitions"] = maintenance.S(after.Operation.Native["fixture-definitions"])
	}
	p := &types.Put{TableName: aws.String(s.Table), Item: item, ConditionExpression: aws.String("revision = :revision"), ExpressionAttributeValues: map[string]types.AttributeValue{":revision": maintenance.N(before.Revision)}}
	if before.Revision == 0 {
		p.ConditionExpression = aws.String("attribute_not_exists(pk)")
		p.ExpressionAttributeValues = nil
	}
	items := []types.TransactWriteItem{{Put: p}}
	backup := (*Backup)(nil)
	if after.Operation != nil {
		backup = after.Operation.Backup
	}
	if backup != nil {
		backupID := backup.ID
		if backupID == "" {
			backupID = backup.Operation
		}
		row := maintenance.Key("backup/" + backupID)
		row["data"] = maintenance.S(string(mustJSON(backup)))
		items = append(items, types.TransactWriteItem{Put: &types.Put{TableName: aws.String(s.Table), Item: row}})
	}

	if after.Operation != nil && after.Operation.Terminal() && (before.Operation == nil || !before.Operation.Terminal()) {
		history := maintenance.Key("operation/" + after.Operation.ID)
		history["data"] = maintenance.S(string(mustJSON(after.Operation)))
		items = append(items, types.TransactWriteItem{Put: &types.Put{TableName: aws.String(s.Table), Item: history, ConditionExpression: aws.String("attribute_not_exists(pk)")}})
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
